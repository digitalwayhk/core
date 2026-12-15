package types

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// DefaultMaxPageSize 是 OLTP 单次分页查询的默认上限（防单次大查询 OOM）；
// 同时作为跨分片聚合分页窗口与截断检测的统一契约上限。
const DefaultMaxPageSize = 5000

// Symbol constants for WhereItem query operators.
const (
	SymbolIsNull    = "isnull"
	SymbolIsNotNull = "isnotnull"
	SymbolLike      = "like"
	SymbolNotLike   = "notlike"
	SymbolLeft      = "left"
	SymbolRight     = "right"
	SymbolIn        = "in"
	SymbolNotIn     = "notin"
	SymbolBetween   = "between"
)

var symbolMap map[string]string = make(map[string]string)

func init() {
	symbolMap[SymbolIsNull] = " IS NULL"
	symbolMap[SymbolIsNotNull] = " IS NOT NULL"
	symbolMap[SymbolLike] = " LIKE"
	symbolMap[SymbolNotLike] = " NOT LIKE"
	symbolMap[SymbolLeft] = " LIKE"
	symbolMap[SymbolRight] = " LIKE"
	symbolMap[SymbolIn] = " IN"
	symbolMap[SymbolNotIn] = " NOT IN"
	symbolMap[SymbolBetween] = " BETWEEN"
}

type SearchItem struct {
	// Context 可选MySQL/SQLite查询执行上下文；nil保持旧行为，不参与JSON绑定或序列化。
	Context context.Context `json:"-"`
	Page    int
	Size    int
	Total   int64
	// SkipCount 供无需完整总数的业务热路径跳过 COUNT 往返；Total 保持为零。
	SkipCount bool
	// Truncated 表示本次查询因触发单次分页上限（DefaultMaxPageSize）或适配器窗口限制而发生结果截断。
	Truncated bool
	// TruncatedMessage 为可选的安全截断提示文案，供 Manage 透传至 TableData 或调用方记录。
	TruncatedMessage string
	WhereList     []*WhereItem
	SortList      []*SortItem
	Model         interface{}
	IsPreload     bool
	IsStatistical bool
	Statistical   string
	StatField     string
	groupFields   []string
	db            *gorm.DB
}

func (own *SearchItem) SetDB(db *gorm.DB) *SearchItem {
	own.db = db
	return own
}
func (own *SearchItem) GetColumnName(name string) string {
	if own.db == nil {
		return name
	}
	return own.getcol(name)
}
type searchNilModelMarker struct{}

var searchNilModelType = reflect.TypeOf((*searchNilModelMarker)(nil))

type searchStrategyCols struct {
	dialect  string
	prefix   string
	singular bool
	noLower  bool
	maxLen   int
	cols     atomic.Pointer[map[string]string]
}

type searchModelColEntry struct {
	mu         sync.Mutex
	strategies atomic.Pointer[[]*searchStrategyCols]
}

var searchModelColCache sync.Map // reflect.Type -> *searchModelColEntry

func extractSearchNamingKey(db *gorm.DB, namer schema.Namer) (dialect, prefix string, singular, noLower bool, maxLen int, ok bool) {
	if db == nil || db.Dialector == nil {
		return "", "", false, false, 0, false
	}
	dialect = db.Dialector.Name()
	switch dialect {
	case "mysql", "sqlite", "postgres":
	default:
		return "", "", false, false, 0, false
	}
	switch ns := namer.(type) {
	case schema.NamingStrategy:
		if ns.NameReplacer != nil {
			return "", "", false, false, 0, false
		}
		return dialect, ns.TablePrefix, ns.SingularTable, ns.NoLowerCase, ns.IdentifierMaxLength, true
	case *schema.NamingStrategy:
		if ns == nil {
			return dialect, "", false, false, 0, true
		}
		if ns.NameReplacer != nil {
			return "", "", false, false, 0, false
		}
		return dialect, ns.TablePrefix, ns.SingularTable, ns.NoLowerCase, ns.IdentifierMaxLength, true
	default:
		return "", "", false, false, 0, false
	}
}

func findSearchStrategy(entry *searchModelColEntry, dialect, prefix string, singular, noLower bool, maxLen int) *searchStrategyCols {
	if strats := entry.strategies.Load(); strats != nil {
		for _, s := range *strats {
			if s.dialect == dialect && s.prefix == prefix && s.singular == singular && s.noLower == noLower && s.maxLen == maxLen {
				return s
			}
		}
	}
	return nil
}

func (own *SearchItem) resolveColumn(col string, parsed *bool, parsedStmt **gorm.Statement) string {
	if own.db == nil {
		return col
	}
	namer := own.db.NamingStrategy
	if namer == nil {
		namer = &schema.NamingStrategy{}
	}
	modelType := searchNilModelType
	if own.Model != nil {
		modelType = reflect.TypeOf(own.Model)
	}
	dialect, prefix, singular, noLower, maxLen, cacheable := extractSearchNamingKey(own.db, namer)
	var entry *searchModelColEntry
	if cacheable {
		if cached, ok := searchModelColCache.Load(modelType); ok {
			entry = cached.(*searchModelColEntry)
		} else {
			created := &searchModelColEntry{}
			actual, _ := searchModelColCache.LoadOrStore(modelType, created)
			entry = actual.(*searchModelColEntry)
		}
		if strat := findSearchStrategy(entry, dialect, prefix, singular, noLower, maxLen); strat != nil {
			if cols := strat.cols.Load(); cols != nil {
				if quoted, hit := (*cols)[col]; hit {
					return quoted
				}
			}
		}
	}
	if !*parsed {
		*parsed = true
		stmt := &gorm.Statement{DB: own.db}
		if own.Model != nil && stmt.Parse(own.Model) != nil {
			stmt.Schema = nil
		}
		*parsedStmt = stmt
	}
	stmt := *parsedStmt
	column := namer.ColumnName("", col)
	if stmt.Schema != nil {
		if field := stmt.Schema.LookUpField(col); field != nil && field.DBName != "" {
			column = field.DBName
		}
	}
	quoted := stmt.Quote(column)
	if cacheable {
		entry.mu.Lock()
		strat := findSearchStrategy(entry, dialect, prefix, singular, noLower, maxLen)
		if strat == nil {
			strat = &searchStrategyCols{
				dialect: dialect, prefix: prefix, singular: singular, noLower: noLower, maxLen: maxLen,
			}
			var next []*searchStrategyCols
			if cur := entry.strategies.Load(); cur != nil {
				next = make([]*searchStrategyCols, len(*cur), len(*cur)+1)
				copy(next, *cur)
			}
			next = append(next, strat)
			entry.strategies.Store(&next)
		}
		var nextCols map[string]string
		if curCols := strat.cols.Load(); curCols != nil {
			nextCols = make(map[string]string, len(*curCols)+1)
			for k, v := range *curCols {
				nextCols[k] = v
			}
		} else {
			nextCols = make(map[string]string, 4)
		}
		nextCols[col] = quoted
		strat.cols.Store(&nextCols)
		entry.mu.Unlock()
	}
	return quoted
}

func (own *SearchItem) getcol(col string) string {
	var parsed bool
	var parsedStmt *gorm.Statement
	return own.resolveColumn(col, &parsed, &parsedStmt)
}

func isValidColumnIdentifier(col string) bool {
	if col == "" || strings.HasPrefix(col, ".") || strings.HasSuffix(col, ".") || strings.Contains(col, "..") {
		return false
	}
	for i := 0; i < len(col); i++ {
		c := col[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Validate 校验单个 WhereItem 是否仅使用白名单运算符与安全标识符，防止 SQL 注入。
func (own *WhereItem) Validate() error {
	if own == nil {
		return nil
	}
	col := strings.TrimSpace(own.Column)
	if !isValidColumnIdentifier(col) {
		return fmt.Errorf("invalid where column: %q", own.Column)
	}
	rel := strings.TrimSpace(own.Relation)
	if rel != "" && !strings.EqualFold(rel, "AND") && !strings.EqualFold(rel, "OR") {
		return fmt.Errorf("invalid where relation: %q", own.Relation)
	}
	prefix := strings.TrimSpace(own.Prefix)
	for i := 0; i < len(prefix); i++ {
		if prefix[i] != '(' {
			return fmt.Errorf("invalid where prefix: %q", own.Prefix)
		}
	}
	suffix := strings.TrimSpace(own.Suffix)
	for i := 0; i < len(suffix); i++ {
		if suffix[i] != ')' {
			return fmt.Errorf("invalid where suffix: %q", own.Suffix)
		}
	}
	sym := strings.ToLower(strings.TrimSpace(own.Symbol))
	if sym == "" {
		sym = "="
	}
	switch sym {
	case "=", "!=", "<>", ">", "<", ">=", "<=",
		SymbolIsNull, SymbolIsNotNull, SymbolLike, SymbolNotLike,
		SymbolLeft, SymbolRight, SymbolIn, SymbolNotIn:
		return nil
	case SymbolBetween:
		if betweenValues, ok := own.Value.([]interface{}); ok {
			if len(betweenValues) != 2 {
				return fmt.Errorf("between condition requires a 2-element slice")
			}
			return nil
		}
		v := reflect.ValueOf(own.Value)
		if !v.IsValid() || (v.Kind() != reflect.Slice && v.Kind() != reflect.Array) || v.Len() != 2 {
			return fmt.Errorf("between condition requires a 2-element slice")
		}
		return nil
	default:
		return fmt.Errorf("unsupported where symbol: %q", own.Symbol)
	}
}

// ValidateWhere 校验 SearchItem 中全部查询条件及分组括号配对。
func (own *SearchItem) ValidateWhere() error {
	if own == nil {
		return nil
	}
	depth := 0
	for _, item := range own.WhereList {
		if item == nil {
			continue
		}
		if err := item.Validate(); err != nil {
			return err
		}
		depth += len(strings.TrimSpace(item.Prefix))
		depth -= len(strings.TrimSpace(item.Suffix))
		if depth < 0 {
			return fmt.Errorf("unbalanced where parentheses")
		}
	}
	if depth != 0 {
		return fmt.Errorf("unbalanced where parentheses")
	}
	return nil
}

// ValidateSort 校验 SearchItem 排序字段名安全性。
func (own *SearchItem) ValidateSort() error {
	if own == nil {
		return nil
	}
	for _, item := range own.SortList {
		if item == nil {
			continue
		}
		if !isValidColumnIdentifier(strings.TrimSpace(item.Column)) {
			return fmt.Errorf("invalid sort column: %q", item.Column)
		}
	}
	return nil
}

func (own *SearchItem) Where(db *gorm.DB) (string, []interface{}) {
	var b strings.Builder
	own.db = db
	var parsed bool
	var parsedStmt *gorm.Statement
	values := make([]interface{}, 0, len(own.WhereList))

	if err := own.ValidateWhere(); err != nil {
		return "1 = 0", values
	}

	for i, item := range own.WhereList {
		if item == nil {
			continue
		}

		trimmedCol := strings.TrimSpace(item.Column)
		item.Column = trimmedCol
		col := own.resolveColumn(trimmedCol, &parsed, &parsedStmt)

		// 🔧 标准化符号
		if strings.TrimSpace(item.Symbol) == "" {
			item.Symbol = "="
		}
		symbolLower := strings.ToLower(strings.TrimSpace(item.Symbol))

		// 🔧 处理关系符号（避免 strings.ToUpper 堆分配）
		if rel := strings.TrimSpace(item.Relation); rel != "" {
			if strings.EqualFold(rel, "AND") {
				item.Relation = "AND"
			} else if strings.EqualFold(rel, "OR") {
				item.Relation = "OR"
			} else {
				item.Relation = strings.ToUpper(rel)
			}
		} else if i > 0 {
			item.Relation = "AND"
		}

		// 🔧 处理特殊符号
		if mappedSymbol, ok := symbolMap[symbolLower]; ok {
			switch symbolLower {
			case SymbolIsNull, SymbolIsNotNull:
				// IS NULL / IS NOT NULL 不需要值
				writeWhereClause(&b, col, item, mappedSymbol, false)

			case SymbolLike, SymbolNotLike:
				// LIKE 查询,值不变
				writeWhereClause(&b, col, item, mappedSymbol, true)
				values = append(values, item.Value)

			case SymbolLeft:
				// 左模糊: value%
				writeWhereClause(&b, col, item, " LIKE", true)
				values = append(values, fmt.Sprintf("%s%%", item.Value))

			case SymbolRight:
				// 右模糊: %value
				writeWhereClause(&b, col, item, " LIKE", true)
				values = append(values, fmt.Sprintf("%%%s", item.Value))

			case SymbolIn, SymbolNotIn:
				// IN / NOT IN 查询
				writeWhereClause(&b, col, item, mappedSymbol, true)
				values = append(values, item.Value)

			case SymbolBetween:
				// BETWEEN 查询（优先 []interface{} 类型断言快路径，再回退反射）
				writeBetweenClause(&b, col, item)
				if betweenValues, ok := item.Value.([]interface{}); ok {
					if len(betweenValues) == 2 {
						values = append(values, betweenValues[0], betweenValues[1])
					}
				} else {
					rv := reflect.ValueOf(item.Value)
					if rv.IsValid() && (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && rv.Len() == 2 {
						values = append(values, rv.Index(0).Interface(), rv.Index(1).Interface())
					}
				}

			default:
				writeWhereClause(&b, col, item, mappedSymbol, true)
				values = append(values, item.Value)
			}
		} else {
			// 🔧 白名单普通比较符号: =, !=, <>, >, <, >=, <=
			writeWhereClause(&b, col, item, " "+symbolLower, true)
			values = append(values, item.Value)
		}
	}

	return b.String(), values
}

func writeWhereClause(b *strings.Builder, col string, item *WhereItem, symbol string, needPlaceholder bool) {
	if b.Len() > 0 {
		b.WriteByte(' ')
		b.WriteString(item.Relation)
		b.WriteByte(' ')
	}
	b.WriteString(strings.TrimSpace(item.Prefix))
	b.WriteString(col)
	b.WriteString(symbol)
	if needPlaceholder {
		b.WriteString(" ?")
	}
	b.WriteString(strings.TrimSpace(item.Suffix))
}

func writeBetweenClause(b *strings.Builder, col string, item *WhereItem) {
	if b.Len() > 0 {
		b.WriteByte(' ')
		b.WriteString(item.Relation)
		b.WriteByte(' ')
	}
	b.WriteString(strings.TrimSpace(item.Prefix))
	b.WriteString(col)
	b.WriteString(" BETWEEN ? AND ?")
	b.WriteString(strings.TrimSpace(item.Suffix))
}

func (own *SearchItem) Order() string {
	var b strings.Builder
	var parsed bool
	var parsedStmt *gorm.Statement
	for _, item := range own.SortList {
		if item == nil {
			continue
		}
		trimmed := strings.TrimSpace(item.Column)
		if !isValidColumnIdentifier(trimmed) {
			continue
		}
		col := own.resolveColumn(trimmed, &parsed, &parsedStmt)
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(col)
		if item.IsDesc {
			b.WriteString(" DESC")
		}
	}
	if b.Len() == 0 {
		return "id DESC"
	}
	return b.String()
}

func (own *SearchItem) Group() string {
	var b strings.Builder
	var parsed bool
	var parsedStmt *gorm.Statement
	for _, item := range own.groupFields {
		trimmed := strings.TrimSpace(item)
		if !isValidColumnIdentifier(trimmed) {
			continue
		}
		col := own.resolveColumn(trimmed, &parsed, &parsedStmt)
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(col)
	}
	return b.String()
}

func (own *SearchItem) AddGroup(name ...string) *SearchItem {
	if own.groupFields == nil {
		own.groupFields = make([]string, 0, len(name))
	}
	own.groupFields = append(own.groupFields, name...)
	return own
}

func (own *SearchItem) AddWhereN(name string, value interface{}) *WhereItem {
	rel := ""
	if len(own.WhereList) > 0 {
		rel = "AND"
	}
	w := &WhereItem{
		Column:   name,
		Value:    value,
		Relation: rel,
	}
	own.AddWhere(w)
	return w
}

func (own *SearchItem) AddWhereNS(name string, symbol string, value interface{}) *WhereItem {
	rel := ""
	if len(own.WhereList) > 0 {
		rel = "AND"
	}
	w := &WhereItem{
		Column:   name,
		Value:    value,
		Symbol:   symbol,
		Relation: rel,
	}
	own.AddWhere(w)
	return w
}

func (own *SearchItem) OrWhereN(name string, value interface{}) *WhereItem {
	rel := ""
	if len(own.WhereList) > 0 {
		rel = "OR"
	}
	w := &WhereItem{
		Column:   name,
		Value:    value,
		Relation: rel,
	}
	if w.Column != "" {
		own.WhereList = append(own.WhereList, w)
	}
	return w
}

func (own *SearchItem) AddWhere(w ...*WhereItem) *SearchItem {
	if own.WhereList == nil {
		own.WhereList = make([]*WhereItem, 0)
	}
	own.WhereList = append(own.WhereList, w...)
	return own
}

func (own *SearchItem) AddSort(s ...*SortItem) *SearchItem {
	if own.SortList == nil {
		own.SortList = make([]*SortItem, 0)
	}
	for _, item := range s {
		if item == nil {
			continue
		}
		// 检查重复
		isDuplicate := false
		for _, v := range own.SortList {
			if v == nil {
				continue
			}
			if strings.EqualFold(item.Column, v.Column) {
				isDuplicate = true
				break
			}
		}
		if !isDuplicate {
			own.SortList = append(own.SortList, item)
		}
	}
	return own
}

func (own *SearchItem) AddSortN(name string, isDesc bool) *SearchItem {
	s := &SortItem{
		Column: name,
		IsDesc: isDesc,
	}
	own.AddSort(s)
	return own
}

type WhereItem struct {
	Column   string
	Value    interface{}
	Symbol   string
	Relation string
	Prefix   string
	Suffix   string
}

func (own *WhereItem) Start() *WhereItem {
	own.Prefix = "("
	return own
}

func (own *WhereItem) And() *WhereItem {
	own.Relation = "AND"
	return own
}

func (own *WhereItem) Or() *WhereItem {
	own.Relation = "OR"
	return own
}

func (own *WhereItem) End() *WhereItem {
	own.Suffix = ")"
	return own
}

func (own *WhereItem) Like() *WhereItem {
	own.Symbol = SymbolLike
	return own
}

func (own *WhereItem) NotLike() *WhereItem {
	own.Symbol = SymbolNotLike
	return own
}

func (own *WhereItem) Not() *WhereItem {
	own.Symbol = "!="
	return own
}

func (own *WhereItem) IsNull() *WhereItem {
	own.Symbol = SymbolIsNull
	return own
}

func (own *WhereItem) IsNotNull() *WhereItem {
	own.Symbol = SymbolIsNotNull
	return own
}

func (own *WhereItem) In() *WhereItem {
	own.Symbol = SymbolIn
	return own
}

func (own *WhereItem) NotIn() *WhereItem {
	own.Symbol = SymbolNotIn
	return own
}

func (own *WhereItem) Between() *WhereItem {
	own.Symbol = SymbolBetween
	return own
}

func (own *WhereItem) SetColumn(name string) *WhereItem {
	own.Column = name
	return own
}

func (own *WhereItem) SetValue(value interface{}) *WhereItem {
	own.Value = value
	return own
}

func (own *WhereItem) SetSymbol(symbol string) *WhereItem {
	own.Symbol = symbol
	return own
}

type SortItem struct {
	Column string
	IsDesc bool
}
