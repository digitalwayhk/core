package entity

import (
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"

	"github.com/digitalwayhk/core/pkg/persistence/database/oltp"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	servertypes "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"gorm.io/gorm"

	"github.com/shopspring/decimal"
	"github.com/zeromicro/go-zero/core/logx"
)

// ErrExplicitAdapterRequired 表示启用显式适配器模式后，ModelList 缺少 IDataAction 且禁止静默回落本地 SQLite。
var ErrExplicitAdapterRequired = errors.New("explicit IDataAction adapter is required")

var requireExplicitAdapter atomic.Bool

// SetRequireExplicitAdapter 开启或关闭 ModelList 显式适配器检查。
// 开启后，当 ModelList 的 IDataAction 为 nil 时，不再静默创建或回落到进程全局本地 SQLite 实例，
// 而是返回一个 fail-closed 适配器，在任意读写入口直接返回 wrapped ErrExplicitAdapterRequired 错误。
func SetRequireExplicitAdapter(enabled bool) {
	requireExplicitAdapter.Store(enabled)
}

// RequireExplicitAdapterEnabled 返回当前是否禁止 ModelList 在缺少适配器时静默回落到本地 SQLite。
func RequireExplicitAdapterEnabled() bool {
	return requireExplicitAdapter.Load()
}

func GetGlobalSqliteInstance(name string) *oltp.Sqlite {
	return oltp.GetSharedSqliteInstance(name)
}

type ModelList[T types.IModel] struct {
	entityType  reflect.Type
	entityValue reflect.Value
	hideEntity  *T
	addList     []*T
	updateList  []*T
	deleteList  []*T
	searchList  []*T
	searchItem  *types.SearchItem
	ada         types.IDataAction
	onLoad      func(item *types.SearchItem, own interface{}) error
	onInsert    func(item *T) error
	onUpdate    func(item *T) error
	onDelete    func(item *T) error
}

func NewModelList[T types.IModel](action types.IDataAction) *ModelList[T] {
	model := new(T)
	newmodel(model)
	t, v := utils.GetTypeAndValue(*model)

	list := newlist(t, v, model, action)
	list.searchItem = &types.SearchItem{
		Page:  1,
		Size:  10,
		Model: list.NewItem(),
	}
	return list
}

func newmodel(model interface{}) {
	defer func() {
		if err := recover(); err != nil {
			msg := errors.New(utils.GetTypeName(model) + "未实现IModelNewHook接口")
			logx.Error(msg)
		}
	}()
	if mo, ok := model.(types.IModelNewHook); ok {
		mo.NewModel()
	}
}
func getdbname(model interface{}) string {
	if dbn, ok := model.(types.IDBName); ok {
		return dbn.GetLocalDBName()
	}
	return ""
}

const (
	searchCap    = 20 // 搜索结果通常较多
	operationCap = 5  // 增删改操作通常较少
)

func newlist[T types.IModel](t reflect.Type, v reflect.Value, model *T, action types.IDataAction) *ModelList[T] {
	return &ModelList[T]{
		entityType:  t,
		entityValue: v,
		hideEntity:  model,
		addList:     make([]*T, 0, operationCap),
		updateList:  make([]*T, 0, operationCap),
		deleteList:  make([]*T, 0, operationCap),
		searchList:  make([]*T, 0, searchCap),
		searchItem: &types.SearchItem{
			Page: 1,
			Size: 10,
		},
		ada: action,
	}
}
func (own *ModelList[T]) SetOnLoad(fn func(item *types.SearchItem, own interface{}) error) {
	own.onLoad = fn
}
func (own *ModelList[T]) SetOnInsert(fn func(item *T) error) {
	own.onInsert = fn
}
func (own *ModelList[T]) SetOnUpdate(fn func(item *T) error) {
	own.onUpdate = fn
}
func (own *ModelList[T]) SetOnDelete(fn func(item *T) error) {
	own.onDelete = fn
}
func (own *ModelList[T]) GetSearchItem() *types.SearchItem {
	if own.searchItem == nil {
		own.searchItem = &types.SearchItem{
			Page: 1,
			Size: 10,
		}
	}
	return &types.SearchItem{
		Total:     0,
		Page:      1,
		Size:      own.searchItem.Size,
		Model:     own.searchItem.Model,
		WhereList: make([]*types.WhereItem, 0),
		SortList:  make([]*types.SortItem, 0),
	}
}
func (own *ModelList[T]) NewItem() *T {
	item := new(T)
	modelNewHook(item)
	return item
}
func modelNewHook(item interface{}) {
	if imn, ok := item.(types.IModelNewHook); ok {
		imn.NewModel()
	}
}
func modelAddValid[T types.IModel](list *ModelList[T], item interface{}) error {
	if im, ok := item.(types.IModel); ok {
		searchItem := list.GetSearchItem()
		searchItem.Model = im
		id := getId(item)
		hash := getHash(item)
		if id > 0 {
			searchItem.AddWhereN("Id", id)
		}
		if hash != "" && !(id == 0 && (hash == "" || utils.HashCodes("0") == hash)) {
			if id == 0 {
				searchItem.AddWhereN("Hashcode", hash)
			} else {
				searchItem.OrWhereN("Hashcode", hash)
			}
			setHash(item, hash)
		}
		err := list.load(searchItem)
		if err != nil {
			return err
		}
		var old *T
		if len(list.searchList) > 0 {
			old = list.searchList[0]
		}
		if old != nil {
			return servertypes.NewPublicError(
				servertypes.ErrorKindConflict,
				servertypes.PublicCodeConflict,
				"record already exists",
				errors.New("model id or hash already exists"),
			)
		}
		if imv, ok := item.(types.IModelValidHook); ok {
			return imv.AddValid()
		}
	}
	return nil
}
func getId(item interface{}) uint {
	if im, ok := item.(types.IModel); ok {
		return im.GetID()
	}
	return 0
}
func getHash(item interface{}) string {
	if im, ok := item.(types.IRowCode); ok {
		return im.GetHash()
	}
	return ""
}
func setHash(item interface{}, hash string) {
	if im, ok := item.(types.IRowCode); ok {
		im.SetHashcode(hash)
	}
}
func modelUpdateValid[T types.IModel](list *ModelList[T], item interface{}) error {
	if im, ok := item.(types.IModel); ok {
		// 通过 fn callback 传递 model，避免直接修改共享字段 list.searchItem.Model
		old, err := list.SearchId(im.GetID(), func(si *types.SearchItem) {
			si.Model = item
		})
		if err != nil {
			return err
		}
		if old == nil {
			return servertypes.NewPublicError(
				servertypes.ErrorKindNotFound,
				servertypes.PublicCodeNotFound,
				"record not found",
				errors.New("model update target not found"),
			)
		}
		if rc, ok := item.(types.IRowCode); ok {
			hash := rc.GetHash()
			if hash != "" && getHash(old) != hash {
				values, err := list.SearchWhere("Hashcode", hash, func(si *types.SearchItem) {
					si.Model = item
				})
				if err != nil {
					return err
				}
				if len(values) > 0 {
					return servertypes.NewPublicError(
						servertypes.ErrorKindConflict,
						servertypes.PublicCodeConflict,
						"record already exists",
						errors.New("model hash already exists"),
					)
				}
			}
			rc.SetHashcode(hash)
		}
		if imv, ok := item.(types.IModelValidHook); ok {
			return imv.UpdateValid(old)
		}
	}
	return nil
}
func modelRemoveValid(item interface{}) error {
	if imv, ok := item.(types.IModelValidHook); ok {
		return imv.RemoveValid()
	}
	return nil
}
func (own *ModelList[T]) Add(items ...*T) error {
	for _, item := range items {
		if err := modelAddValid(own, item); err != nil {
			return err
		}
		own.addList = append(own.addList, item)
	}
	return nil
}
func (own *ModelList[T]) Update(items ...*T) error {
	for _, item := range items {
		if err := modelUpdateValid(own, item); err != nil {
			return err
		}
		own.updateList = append(own.updateList, item)
	}
	return nil
}
func (own *ModelList[T]) Remove(items ...*T) error {
	for _, item := range items {
		if err := modelRemoveValid(item); err != nil {
			return err
		}
		own.deleteList = append(own.deleteList, item)
	}
	return nil
}

func (own *ModelList[T]) RemoveAll(fn func(o *T) bool) {
	for i := 0; i < len(own.searchList); i++ {
		if fn(own.searchList[i]) {
			own.searchList = append(own.searchList[:i], own.searchList[i+1:]...)
			i--
		}
	}
}
func (own *ModelList[T]) ForEach(issearch bool, fn func(o *T)) {
	if issearch {
		for _, item := range own.searchList {
			fn(item)
		}
	} else {
		for _, item := range own.addList {
			fn(item)
		}
		for _, item := range own.updateList {
			fn(item)
		}
	}
}
func (own *ModelList[T]) FindAll(fn func(o *T) bool) []*T {
	items := make([]*T, 0)
	for _, item := range own.searchList {
		if fn(item) {
			items = append(items, item)
		}
	}
	for _, item := range own.addList {
		if fn(item) {
			items = append(items, item)
		}
	}
	for _, item := range own.updateList {
		if fn(item) {
			items = append(items, item)
		}
	}
	return items
}
func (own *ModelList[T]) FindOne(fn func(o *T) bool) (int, *T) {
	for index, item := range own.searchList {
		if fn(item) {
			return index, item
		}
	}
	for index, item := range own.addList {
		if fn(item) {
			return index, item
		}
	}
	for index, item := range own.updateList {
		if fn(item) {
			return index, item
		}
	}
	return -1, nil
}
func (own *ModelList[T]) Get(index int) *T {
	if len(own.searchList)-1 < index {
		return nil
	}
	return own.searchList[index]
}
func (own *ModelList[T]) searchIdAndHash(id uint, hash string) (*T, error) {
	item := own.GetSearchItem()
	item.SkipCount = true
	item.Size = 1
	item.AddWhere(&types.WhereItem{Column: "Id", Value: id})
	item.AddWhere(&types.WhereItem{Column: "Hashcode", Value: hash, Relation: "Or"})
	err := own.load(item)
	if err != nil {
		return nil, err
	}
	if len(own.searchList) > 0 {
		return own.searchList[0], nil
	}
	return nil, nil
}
func (own *ModelList[T]) SearchId(id uint, fn ...func(item *types.SearchItem)) (*T, error) {
	list, err := own.searchWhere("Id", id, true, fn...)
	if err != nil {
		return nil, err
	}
	if len(list) > 0 {
		return list[0], nil
	}
	return nil, nil
}
func (own *ModelList[T]) SearchCode(code string, fn ...func(item *types.SearchItem)) (*T, error) {
	list, err := own.searchWhere("code", code, true, fn...)
	if err != nil {
		return nil, err
	}
	if len(list) > 0 {
		return list[0], nil
	}
	return nil, nil
}
func (own *ModelList[T]) SearchHash(hash string, fn ...func(item *types.SearchItem)) (*T, error) {
	list, err := own.searchWhere("Hashcode", hash, true, fn...)
	if err != nil {
		return nil, err
	}
	if len(list) > 0 {
		return list[0], nil
	}
	return nil, nil
}

// Contains 是否包含该数据，如果包含，返回true，并返回ID
func (own *ModelList[T]) Contains(item interface{}) (bool, uint) {
	searchItem := own.GetSearchItem()
	searchItem.SkipCount = true
	searchItem.Size = 1
	searchItem.Model = item
	id := getId(item)
	if id > 0 {
		searchItem.AddWhereN("Id", id)
	} else {
		hash := getHash(item)
		if hash != "" && !(id == 0 && (hash == "" || utils.HashCodes("0") == hash)) {
			searchItem.AddWhereN("Hashcode", hash)
		}
	}
	err := own.load(searchItem)
	if err != nil {
		return false, 0
	}
	resBool := len(own.searchList) > 0
	if resBool {
		id = getId(own.searchList[0])
	} else {
		id = 0
	}
	if id > 0 {
		if model, ok := item.(types.IModel); ok {
			model.SetID(id)
		}
	}
	return resBool, id
}

func (own *ModelList[T]) SearchName(name string, fn ...func(item *types.SearchItem)) ([]*T, error) {
	list, err := own.SearchWhere("Name", name, fn...)
	if err != nil {
		return nil, err
	}
	return list, nil
}
func (own *ModelList[T]) SearchWhere(name string, value interface{}, fn ...func(item *types.SearchItem)) ([]*T, error) {
	return own.searchWhere(name, value, false, fn...)
}

func (own *ModelList[T]) searchWhere(name string, value interface{}, singleRow bool, fn ...func(item *types.SearchItem)) ([]*T, error) {
	item := own.GetSearchItem()
	item.AddWhereN(name, value)
	var defaultSize int
	if singleRow {
		item.SkipCount = true
		item.Size = 1
	} else {
		// 先记录默认 size，再执行 fn，以便判断调用方是否有意设置了 size
		defaultSize = item.Size
	}
	for _, f := range fn {
		if f != nil {
			f(item)
		}
	}
	// 只有非单行查询且调用方未主动修改 size（仍为默认值）时才应用 500 上限
	if !singleRow && item.Size == defaultSize {
		item.Size = 500
	}
	var err error
	if item.IsPreload {
		err = own.PreLoadList(item)
	} else {
		err = own.LoadList(item)
	}
	if err != nil {
		return nil, err
	}
	if item.Total > 0 && item.Total > 500 {
		logx.Sloww("model_search_result_capped",
			logx.Field("model", utils.GetTypeName(own.hideEntity)),
			logx.Field("total", item.Total),
			logx.Field("limit", item.Size),
		)
	}
	return own.searchList, nil

}
func (own *ModelList[T]) SearchTraceId(traceid string, fn ...func(item *types.SearchItem)) (*T, error) {
	items, err := own.searchWhere("TraceId", traceid, true, fn...)
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		return items[0], nil
	}
	return nil, nil
}
func (own *ModelList[T]) SearchAll(page, size int, fn ...func(item *types.SearchItem)) ([]*T, int64, error) {
	item := own.GetSearchItem()
	if page > 0 {
		item.Page = page
	}
	if size > 0 {
		item.Size = size
	}
	for _, f := range fn {
		f(item)
	}
	err := own.LoadList(item)
	return own.searchList, item.Total, err
}
func (own *ModelList[T]) SearchOne(fn ...func(item *types.SearchItem)) (*T, error) {
	item := own.GetSearchItem()
	item.Page = 1
	item.Size = 1
	item.SkipCount = true
	for _, f := range fn {
		if f != nil {
			f(item)
		}
	}
	err := own.LoadList(item)
	if len(own.searchList) == 0 {
		return nil, err
	}
	return own.searchList[0], err
}

// 统计查询，默认sum(field),当需要使用max,min,avg等统计时，需要在fn中修改item.Statistical=max
func (own *ModelList[T]) SearchSum(field string, fn ...func(item *types.SearchItem)) (decimal.Decimal, error) {
	item := own.GetSearchItem()
	item.IsStatistical = true
	item.StatField = field
	if len(fn) > 0 {
		for _, f := range fn {
			f(item)
		}
	}
	data := decimal.Zero
	if err := own.searchHook(item); err != nil {
		return data, err
	}
	ada := own.GetDBAdapter(item)
	err := ada.Load(item, &data)
	return data, err
}
func (own *ModelList[T]) LoadList(item *types.SearchItem) error {
	err := own.load(item)
	return err
}
func (own *ModelList[T]) PreLoadList(item *types.SearchItem) error {
	if own == nil {
		return errors.New("model list is nil")
	}
	if item == nil {
		return errors.New("search item is nil")
	}
	item.IsPreload = true
	err := own.load(item)
	return err
}
func (own *ModelList[T]) ReLoadList() error {
	if own == nil {
		return errors.New("model list is nil")
	}
	return own.load(own.searchItem)
}
func (own *ModelList[T]) ToArray() []*T {
	return own.searchList
}
func (own *ModelList[T]) AddArray() []*T {
	return own.addList
}
func (own *ModelList[T]) UpdateArray() []*T {
	return own.updateList
}
func (own *ModelList[T]) RemoveArray() []*T {
	return own.deleteList
}
func (own *ModelList[T]) Count() int {
	count := len(own.searchList)
	return count
}
func (own *ModelList[T]) AddCount() int {
	return len(own.addList)
}
func (own *ModelList[T]) Clear() {
	own.searchList = make([]*T, 0, searchCap)
	own.addList = make([]*T, 0, operationCap)
	own.updateList = make([]*T, 0, operationCap)
	own.deleteList = make([]*T, 0, operationCap)
}
func (own *ModelList[T]) OnLoad(ada types.IDataAction, item *types.SearchItem) error {
	err := ada.Load(item, &own.searchList)
	if err == nil && own.onLoad != nil {
		err = own.onLoad(item, own)
	}
	return err
}
func (own *ModelList[T]) load(item *types.SearchItem) (retErr error) {
	if own == nil {
		return errors.New("model list is nil")
	}
	if item == nil {
		return errors.New("search item is nil")
	}
	defer func() {
		if err := recover(); err != nil {
			entityName := utils.GetTypeName(new(T))
			if own.hideEntity != nil {
				entityName = utils.GetTypeName(own.hideEntity)
			}
			msg := errors.New(entityName + " 基础类型未初始化,缺失 NewModel 方法 或 error:" + fmt.Sprint(err) + "/r/n 查询信息:" + utils.PrintObj(item))
			logx.Error(msg)
			if retErr == nil {
				retErr = msg
			}
		}
	}()
	if err := own.searchHook(item); err != nil {
		return err
	}
	if len(item.SortList) == 0 {
		item.AddSort(&types.SortItem{Column: "ID", IsDesc: true})
	}
	ada := own.GetDBAdapter(item)
	return own.OnLoad(ada, item)
}
func (own *ModelList[T]) searchHook(item *types.SearchItem) error {
	if own == nil {
		return errors.New("model list is nil")
	}
	if item == nil {
		return errors.New("search item is nil")
	}
	// 根据预期大小智能分配容量
	expectedSize := item.Size
	if expectedSize <= 0 {
		expectedSize = 10
	}

	capacity := getOptimalCapacity(expectedSize)

	// 重用现有切片的底层数组（如果容量足够）
	if cap(own.searchList) >= capacity {
		own.searchList = own.searchList[:0] // 重置长度但保持容量
	} else {
		own.searchList = make([]*T, 0, capacity)
	}

	if item.Model == nil {
		item.Model = own.hideEntity
	}
	if ish, ok := item.Model.(types.IModelSearchHook); ok {
		ws, err := ish.SearchWhere(item.WhereList)
		if err != nil {
			return err
		}
		for _, w := range ws {
			utils.SetPropertyValue(item.Model, w.Column, w.Value)
		}
		item.WhereList = ws
	}
	return nil
}
func (own *ModelList[T]) OnInsert(ada types.IDataAction, item *T) error {
	var err error
	if own.onInsert != nil {
		err = own.onInsert(item)
		if err != nil {
			return err
		}
	}
	err = ada.Insert(item)
	return err
}
func (own *ModelList[T]) OnUpdate(ada types.IDataAction, item *T) error {
	// utils.ForEach(item, func(name string, value interface{}) {
	// 	if utils.IsArray(value) {
	// 		utils.ArrayEach(value, func(v interface{}) {
	// 			ms := utils.GetPropertyValue(v, "ModelState")
	// 			if ms == 1 {
	// 				utils.SetPropertyValue(v, "ID", 0)
	// 			}
	// 			if ms == 3 {
	// 				ada.Delete(v)
	// 			}
	// 		})
	// 	}
	// })
	if own.onUpdate != nil {
		if err := own.onUpdate(item); err != nil {
			return err
		}
	}
	return ada.Update(item)

}
func (own *ModelList[T]) OnDelete(ada types.IDataAction, item *T) error {
	return ada.Delete(item)
}
func (own *ModelList[T]) Save() error {
	searchItem := own.GetSearchItem()
	for _, item := range own.addList {
		searchItem.Model = item
		ada := own.GetDBAdapter(searchItem)
		err := own.OnInsert(ada, item)
		if err != nil {
			return err
		}
	}
	for _, item := range own.updateList {
		searchItem.Model = item
		ada := own.GetDBAdapter(searchItem)
		err := own.OnUpdate(ada, item)
		if err != nil {
			return err
		}
	}
	for _, item := range own.deleteList {
		searchItem.Model = item
		ada := own.GetDBAdapter(searchItem)
		err := own.OnDelete(ada, item)
		if err != nil {
			return err
		}
	}
	own.addList = make([]*T, 0, operationCap)
	own.updateList = make([]*T, 0, operationCap)
	own.deleteList = make([]*T, 0, operationCap)
	return nil
}
func (own *ModelList[T]) GetDBAdapter(item *types.SearchItem) types.IDataAction {
	if own.ada == nil {
		if RequireExplicitAdapterEnabled() {
			return newStrictUnboundDataAction(own.entityType, item)
		}
		if item != nil && item.Model != nil {
			if name := getdbname(item.Model); name != "" {
				own.ada = GetGlobalSqliteInstance(name)
			}
		}
	}
	return own.ada
}

type strictUnboundDataAction struct {
	modelName string
}

func newStrictUnboundDataAction(entityType reflect.Type, item *types.SearchItem) strictUnboundDataAction {
	name := ""
	if item != nil && item.Model != nil {
		name = utils.GetTypeName(item.Model)
	}
	if name == "" && entityType != nil {
		name = entityType.Name()
	}
	if name == "" {
		name = "unknown"
	}
	return strictUnboundDataAction{modelName: name}
}

func (a strictUnboundDataAction) err() error {
	return fmt.Errorf("%w: model %s ModelList has nil IDataAction (implicit local SQLite fallback is disabled)", ErrExplicitAdapterRequired, a.modelName)
}

func (a strictUnboundDataAction) Transaction() error { return a.err() }
func (a strictUnboundDataAction) Load(*types.SearchItem, interface{}) error {
	return a.err()
}
func (a strictUnboundDataAction) Insert(interface{}) error { return a.err() }
func (a strictUnboundDataAction) Update(interface{}) error { return a.err() }
func (a strictUnboundDataAction) Delete(interface{}) error { return a.err() }
func (a strictUnboundDataAction) Raw(string, interface{}) error {
	return a.err()
}
func (a strictUnboundDataAction) Exec(string, interface{}) error { return a.err() }
func (a strictUnboundDataAction) GetModelDB(interface{}) (interface{}, error) {
	return nil, a.err()
}
func (a strictUnboundDataAction) Commit() error         { return a.err() }
func (a strictUnboundDataAction) GetRunDB() interface{} { return nil }
func (a strictUnboundDataAction) Rollback() error       { return a.err() }
func (a strictUnboundDataAction) EnsureModelSchema(interface{}) error {
	return a.err()
}
func (a strictUnboundDataAction) HasTable(interface{}) error  { return a.err() }
func (a strictUnboundDataAction) GetDBName(interface{}) error { return a.err() }
func (own *ModelList[T]) SetDBAdapter(ada types.IDataAction) {
	own.ada = ada
}

// GetAction 返回底层数据操作适配器，供需要内省查询的组延方使用
func (own *ModelList[T]) GetAction() types.IDataAction {
	return own.ada
}

func (own *ModelList[T]) GetDB() (*gorm.DB, error) {
	item := own.GetSearchItem()
	if item.Model == nil {
		item.Model = own.hideEntity
	}
	_adadb, err := own.GetDBAdapter(item).GetModelDB(own.hideEntity)
	if err != nil {
		return nil, err
	}
	if db, ok := _adadb.(*gorm.DB); ok {
		return db, nil
	}
	if items, ok := _adadb.([]types.IDataBase); ok {
		if len(items) > 0 {
			db, _ := items[0].GetModelDB(own.hideEntity)
			if db1, ok := db.(*gorm.DB); ok {
				return db1, nil
			}
		}
	}
	return nil, nil
}

func getOptimalCapacity(expectedSize int) int {
	if expectedSize <= 0 {
		return 5
	}
	if expectedSize <= 10 {
		return 10
	}
	if expectedSize <= 50 {
		return 50
	}
	if expectedSize <= 100 {
		return 100
	}
	// 最大预分配500，而不是1000
	if expectedSize <= 500 {
		return expectedSize
	}
	return 500
}

func (own *ModelList[T]) GetMemoryStats() map[string]int {
	return map[string]int{
		"searchList_cap": cap(own.searchList),
		"searchList_len": len(own.searchList),
		"addList_cap":    cap(own.addList),
		"addList_len":    len(own.addList),
		"updateList_cap": cap(own.updateList),
		"updateList_len": len(own.updateList),
		"deleteList_cap": cap(own.deleteList),
		"deleteList_len": len(own.deleteList),
	}
}
