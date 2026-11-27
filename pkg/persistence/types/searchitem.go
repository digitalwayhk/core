package types

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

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
	SkipCount     bool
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
func (own *SearchItem) getcol(col string) string {
	if own.db == nil {
		return col
	}
	var namer schema.Namer
	if own.db.NamingStrategy != nil {
		namer = own.db.NamingStrategy
	} else {
		namer = &schema.NamingStrategy{}
	}
	column := namer.ColumnName("", col)
	stmt := &gorm.Statement{DB: own.db}
	if own.Model != nil && stmt.Parse(own.Model) == nil && stmt.Schema != nil {
		if field := stmt.Schema.LookUpField(col); field != nil && field.DBName != "" {
			column = field.DBName
		}
	}
	return stmt.Quote(column)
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
	rel := strings.ToUpper(strings.TrimSpace(own.Relation))
	if rel != "" && rel != "AND" && rel != "OR" {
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
	w := ""
	own.db = db
	values := make([]interface{}, 0)

	if err := own.ValidateWhere(); err != nil {
		return "1 = 0", values
	}

	for i, item := range own.WhereList {
		if item == nil {
			continue
		}

		item.Column = strings.TrimSpace(item.Column)
		col := own.getcol(item.Column)

		// 🔧 标准化符号
		if strings.TrimSpace(item.Symbol) == "" {
			item.Symbol = "="
		}
		symbolLower := strings.ToLower(strings.TrimSpace(item.Symbol))

		// 🔧 处理关系符号
		if strings.TrimSpace(item.Relation) != "" {
			item.Relation = strings.ToUpper(strings.TrimSpace(item.Relation))
		} else {
			if i > 0 {
				item.Relation = "AND"
			}
		}

		// 🔧 处理特殊符号
		if mappedSymbol, ok := symbolMap[symbolLower]; ok {
			switch symbolLower {
			case SymbolIsNull, SymbolIsNotNull:
				// IS NULL / IS NOT NULL 不需要值
				w = own.buildWhereClause(w, col, item, mappedSymbol, false)

			case SymbolLike, SymbolNotLike:
				// LIKE 查询,值不变
				w = own.buildWhereClause(w, col, item, mappedSymbol, true)
				values = append(values, item.Value)

			case SymbolLeft:
				// 左模糊: value%
				w = own.buildWhereClause(w, col, item, " LIKE", true)
				values = append(values, fmt.Sprintf("%s%%", item.Value))

			case SymbolRight:
				// 右模糊: %value
				w = own.buildWhereClause(w, col, item, " LIKE", true)
				values = append(values, fmt.Sprintf("%%%s", item.Value))

			case SymbolIn, SymbolNotIn:
				// IN / NOT IN 查询
				w = own.buildWhereClause(w, col, item, mappedSymbol, true)
				values = append(values, item.Value)

			case SymbolBetween:
				// BETWEEN 查询（兼容任意元素的 2 长切片/数组）
				w = own.buildBetweenClause(w, col, item)
				rv := reflect.ValueOf(item.Value)
				if rv.IsValid() && (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && rv.Len() == 2 {
					values = append(values, rv.Index(0).Interface(), rv.Index(1).Interface())
				}

			default:
				w = own.buildWhereClause(w, col, item, mappedSymbol, true)
				values = append(values, item.Value)
			}
		} else {
			// 🔧 白名单普通比较符号: =, !=, <>, >, <, >=, <=
			w = own.buildWhereClause(w, col, item, " "+strings.ToUpper(symbolLower), true)
			values = append(values, item.Value)
		}
	}

	return w, values
}

// 🔧 新增：构建 WHERE 子句
func (own *SearchItem) buildWhereClause(w, col string, item *WhereItem, symbol string, needPlaceholder bool) string {
	prefix := strings.TrimSpace(item.Prefix)
	suffix := strings.TrimSpace(item.Suffix)
	if w == "" {
		w = prefix + col + symbol
	} else {
		w += " " + item.Relation + " " + prefix + col + symbol
	}

	if needPlaceholder {
		w += " ?"
	}

	w += suffix
	return w
}

// 🔧 新增：构建 BETWEEN 子句
func (own *SearchItem) buildBetweenClause(w, col string, item *WhereItem) string {
	prefix := strings.TrimSpace(item.Prefix)
	suffix := strings.TrimSpace(item.Suffix)
	if w == "" {
		w = prefix + col + " BETWEEN ? AND ?"
	} else {
		w += " " + item.Relation + " " + prefix + col + " BETWEEN ? AND ?"
	}
	w += suffix
	return w
}

func (own *SearchItem) Order() string {
	var order string
	for _, item := range own.SortList {
		if item == nil {
			continue
		}
		trimmed := strings.TrimSpace(item.Column)
		if !isValidColumnIdentifier(trimmed) {
			continue
		}
		col := own.getcol(trimmed)
		if order == "" {
			order = col
		} else {
			order += "," + col
		}
		if item.IsDesc {
			order += " DESC"
		}
	}
	if order == "" {
		order = "id DESC"
	}
	return order
}

func (own *SearchItem) Group() string {
	var group string
	for _, item := range own.groupFields {
		trimmed := strings.TrimSpace(item)
		if !isValidColumnIdentifier(trimmed) {
			continue
		}
		col := own.getcol(trimmed)
		if group == "" {
			group = col
		} else {
			group += "," + col
		}
	}
	return group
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
