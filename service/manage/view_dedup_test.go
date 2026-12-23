// 本文件验证 Manage View 在多层嵌入结构体与外层显式声明字段重名时的去重、覆盖优先级与顺序保持。
package manage_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/stretchr/testify/require"
)

type DedupServiceModel struct {
	*entity.Model
	TraceID string `json:"traceID"`
}

type DedupBusinessModel struct {
	*DedupServiceModel
}

type dedupChildIntent struct {
	*DedupBusinessModel
	IntentID  string    `json:"intentID"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

func (m *dedupChildIntent) NewModel() {
	if m.DedupBusinessModel == nil {
		m.DedupBusinessModel = &DedupBusinessModel{
			DedupServiceModel: &DedupServiceModel{
				Model: entity.NewModel(),
			},
		}
	} else if m.DedupServiceModel == nil {
		m.DedupServiceModel = &DedupServiceModel{Model: entity.NewModel()}
	} else if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupTask struct {
	FirstField string `json:"firstField"`
	*DedupBusinessModel
	TaskID       string              `json:"taskID"`
	CreatedAt    time.Time           `json:"createdAt"`
	UpdatedAt    time.Time           `json:"updatedAt"`
	OrderIntents []*dedupChildIntent `json:"orderIntents" gorm:"-;foreignkey:TaskID;references:TaskID"`
}

func (m *dedupTask) NewModel() {
	if m.DedupBusinessModel == nil {
		m.DedupBusinessModel = &DedupBusinessModel{
			DedupServiceModel: &DedupServiceModel{
				Model: entity.NewModel(),
			},
		}
	} else if m.DedupServiceModel == nil {
		m.DedupServiceModel = &DedupServiceModel{Model: entity.NewModel()}
	} else if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupTaskManage struct {
	*manage.ManageService[dedupTask]
	parentCallbacks map[string]int
	childCallbacks  map[string]int
	seenViewFields  []*view.FieldModel
}

func newDedupTaskManage() *dedupTaskManage {
	own := &dedupTaskManage{
		parentCallbacks: make(map[string]int),
		childCallbacks:  make(map[string]int),
	}
	own.ManageService = manage.NewManageService[dedupTask](own)
	return own
}

func (m *dedupTaskManage) ViewFieldModel(model interface{}, item *view.FieldModel) {
	if item == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(item.Field))
	if key == "" || key == "-" {
		key = strings.ToLower(item.PropField)
	}
	switch model.(type) {
	case *dedupTask:
		m.parentCallbacks[key]++
	case *dedupChildIntent:
		m.childCallbacks[key]++
	}
}

func (m *dedupTaskManage) ViewModel(vm *view.ViewModel) {
	if vm != nil {
		m.seenViewFields = append([]*view.FieldModel(nil), vm.Fields...)
	}
}

func (m *dedupTaskManage) SearchBefore(sender interface{}, _ st.IRequest) (interface{}, error, bool) {
	return nil, nil, true
}

func dedupCanonicalKey(f *view.FieldModel) string {
	field := strings.TrimSpace(f.Field)
	if field == "-" {
		return ""
	}
	if idx := strings.Index(field, ","); idx >= 0 {
		field = strings.TrimSpace(field[:idx])
	}
	if field != "" {
		return strings.ToLower(field)
	}
	return strings.ToLower(strings.TrimSpace(f.PropField))
}

func assertNoDuplicateViewFields(t *testing.T, fields []*view.FieldModel) {
	t.Helper()
	seenJSON := make(map[string]string, len(fields))
	seenProp := make(map[string]bool, len(fields))
	for _, f := range fields {
		require.NotNil(t, f)
		if f.PropField != "" {
			require.Falsef(t, seenProp[f.PropField], "发现重复 Go 字段名 %s", f.PropField)
			seenProp[f.PropField] = true
		}
		if key := dedupCanonicalKey(f); key != "" {
			prev, exists := seenJSON[key]
			require.Falsef(t, exists, "发现重复规范字段名 %s（之前 PropField=%s，当前 PropField=%s）", key, prev, f.PropField)
			seenJSON[key] = f.PropField
		}
	}
}

func findFieldByProp(fields []*view.FieldModel, prop string) *view.FieldModel {
	for _, f := range fields {
		if f.PropField == prop {
			return f
		}
	}
	return nil
}

func indexOfProp(fields []*view.FieldModel, prop string) int {
	for i, f := range fields {
		if f.PropField == prop {
			return i
		}
	}
	return -1
}

func doDedupView[T pt.IModel](t *testing.T, mgr interface{}) *view.ViewModel {
	t.Helper()
	res, err := manage.NewView[T](mgr).Do(&crudRequest{})
	require.NoError(t, err)
	vm, ok := res.(*view.ViewModel)
	require.True(t, ok)
	return vm
}

// TestViewDeduplicatesEmbeddedTimestampsAndChildModels 覆盖主场景：多层嵌入 *entity.Model
// 且外层主模型和子模型同时重声明 CreatedAt/UpdatedAt 时，fields 无重复、外层字段胜出、
// ViewFieldModel 每字段仅回调一次、ViewModel 收到的字段列表已去重且顺序稳定。
func TestViewDeduplicatesEmbeddedTimestampsAndChildModels(t *testing.T) {
	mgr := newDedupTaskManage()
	vm := doDedupView[dedupTask](t, mgr)

	assertNoDuplicateViewFields(t, vm.Fields)
	assertNoDuplicateViewFields(t, mgr.seenViewFields)

	createdField := findFieldByProp(vm.Fields, "CreatedAt")
	updatedField := findFieldByProp(vm.Fields, "UpdatedAt")
	require.NotNil(t, createdField)
	require.NotNil(t, updatedField)
	require.Equal(t, reflect.TypeOf(time.Time{}), createdField.FieldType)
	require.Equal(t, reflect.TypeOf(time.Time{}), updatedField.FieldType)

	require.Less(t, indexOfProp(vm.Fields, "FirstField"), indexOfProp(vm.Fields, "TraceID"))
	require.Less(t, indexOfProp(vm.Fields, "TraceID"), indexOfProp(vm.Fields, "TaskID"))
	require.Less(t, indexOfProp(vm.Fields, "CreatedAt"), indexOfProp(vm.Fields, "UpdatedAt"))

	require.Equal(t, 1, mgr.parentCallbacks["createdat"])
	require.Equal(t, 1, mgr.parentCallbacks["updatedat"])

	require.Len(t, vm.ChildModels, 1)
	childFields := vm.ChildModels[0].Fields
	assertNoDuplicateViewFields(t, childFields)
	childCreated := findFieldByProp(childFields, "CreatedAt")
	childUpdated := findFieldByProp(childFields, "UpdatedAt")
	require.NotNil(t, childCreated)
	require.NotNil(t, childUpdated)
	require.Equal(t, reflect.TypeOf(time.Time{}), childCreated.FieldType)
	require.Equal(t, reflect.TypeOf(time.Time{}), childUpdated.FieldType)
	require.Equal(t, 1, mgr.childCallbacks["createdat"])
	require.Equal(t, 1, mgr.childCallbacks["updatedat"])
}

type dedupOuterBeforeEmbeddedModel struct {
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	*entity.Model
	TaskID string `json:"taskID"`
}

func (m *dedupOuterBeforeEmbeddedModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupOuterBeforeEmbeddedManage struct {
	*manage.ManageService[dedupOuterBeforeEmbeddedModel]
}

type dedupOnlyCreatedAtModel struct {
	*entity.Model
	TaskID    string    `json:"taskID"`
	CreatedAt time.Time `json:"createdAt"`
}

func (m *dedupOnlyCreatedAtModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupOnlyCreatedAtManage struct {
	*manage.ManageService[dedupOnlyCreatedAtModel]
}

// TestViewDeduplicatesOuterDeclaredBeforeEmbeddedAndOnlyCreatedAtOverridden 验证外层字段声明在
// 嵌入指针之前仍能胜出，且仅覆盖 CreatedAt 时原位替换不会把 UpdatedAt 排到 CreatedAt 之前。
func TestViewDeduplicatesOuterDeclaredBeforeEmbeddedAndOnlyCreatedAtOverridden(t *testing.T) {
	t.Run("outer declared before embedded", func(t *testing.T) {
		mgr := &dedupOuterBeforeEmbeddedManage{}
		mgr.ManageService = manage.NewManageService[dedupOuterBeforeEmbeddedModel](mgr)
		vm := doDedupView[dedupOuterBeforeEmbeddedModel](t, mgr)

		assertNoDuplicateViewFields(t, vm.Fields)
		require.Equal(t, reflect.TypeOf(time.Time{}), findFieldByProp(vm.Fields, "CreatedAt").FieldType)
		require.Equal(t, reflect.TypeOf(time.Time{}), findFieldByProp(vm.Fields, "UpdatedAt").FieldType)
	})

	t.Run("only CreatedAt overridden preserves order", func(t *testing.T) {
		mgr := &dedupOnlyCreatedAtManage{}
		mgr.ManageService = manage.NewManageService[dedupOnlyCreatedAtModel](mgr)
		vm := doDedupView[dedupOnlyCreatedAtModel](t, mgr)

		assertNoDuplicateViewFields(t, vm.Fields)
		require.Equal(t, reflect.TypeOf(time.Time{}), findFieldByProp(vm.Fields, "CreatedAt").FieldType)
		require.Equal(t, reflect.TypeOf((*time.Time)(nil)), findFieldByProp(vm.Fields, "UpdatedAt").FieldType)
		require.Less(t, indexOfProp(vm.Fields, "CreatedAt"), indexOfProp(vm.Fields, "UpdatedAt"))
	})
}

type dedupCaseAndUntaggedModel struct {
	*entity.Model
	CreatedAt time.Time
	UpdatedAt time.Time `json:"UpdatedAt"`
	Foo       string
	Bar       string
}

func (m *dedupCaseAndUntaggedModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupCaseAndUntaggedManage struct {
	*manage.ManageService[dedupCaseAndUntaggedModel]
}

// TestViewDeduplicatesCaseInsensitiveAndUntaggedFields 验证大小写不同的 JSON tag 与无 tag
// 同名字段均能正确覆盖嵌入字段，且互不重名的无 tag 字段不会被误合并。
func TestViewDeduplicatesCaseInsensitiveAndUntaggedFields(t *testing.T) {
	mgr := &dedupCaseAndUntaggedManage{}
	mgr.ManageService = manage.NewManageService[dedupCaseAndUntaggedModel](mgr)
	vm := doDedupView[dedupCaseAndUntaggedModel](t, mgr)

	assertNoDuplicateViewFields(t, vm.Fields)
	require.Equal(t, reflect.TypeOf(time.Time{}), findFieldByProp(vm.Fields, "CreatedAt").FieldType)
	require.Equal(t, reflect.TypeOf(time.Time{}), findFieldByProp(vm.Fields, "UpdatedAt").FieldType)
	require.NotNil(t, findFieldByProp(vm.Fields, "Foo"))
	require.NotNil(t, findFieldByProp(vm.Fields, "Bar"))
}

type DedupDepthInner struct {
	FieldA string `json:"fieldA"`
	FieldB string `json:"fieldB"`
	FieldC string `json:"fieldC"`
}

type DedupDepthMiddle struct {
	*DedupDepthInner
	FieldA int `json:"fieldA"`
	FieldB int `json:"fieldB"`
}

type dedupDepthOuter struct {
	*DedupDepthMiddle
	*entity.Model
	FieldA bool `json:"fieldA"`
}

func (m *dedupDepthOuter) NewModel() {
	if m.DedupDepthMiddle == nil {
		m.DedupDepthMiddle = &DedupDepthMiddle{DedupDepthInner: &DedupDepthInner{}}
	} else if m.DedupDepthInner == nil {
		m.DedupDepthInner = &DedupDepthInner{}
	}
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupDepthManage struct {
	*manage.ManageService[dedupDepthOuter]
}

// TestViewDeduplicatesMultiLevelEmbeddingDepthPrecedence 验证三层嵌入按深度优先覆盖：
// outer(0) 覆盖 middle(1) 与 inner(2)，middle(1) 覆盖 inner(2)。
func TestViewDeduplicatesMultiLevelEmbeddingDepthPrecedence(t *testing.T) {
	mgr := &dedupDepthManage{}
	mgr.ManageService = manage.NewManageService[dedupDepthOuter](mgr)
	vm := doDedupView[dedupDepthOuter](t, mgr)

	assertNoDuplicateViewFields(t, vm.Fields)
	fieldA := findFieldByProp(vm.Fields, "FieldA")
	fieldB := findFieldByProp(vm.Fields, "FieldB")
	fieldC := findFieldByProp(vm.Fields, "FieldC")
	require.NotNil(t, fieldA)
	require.NotNil(t, fieldB)
	require.NotNil(t, fieldC)
	require.Equal(t, reflect.TypeOf(false), fieldA.FieldType)
	require.Equal(t, reflect.TypeOf(0), fieldB.FieldType)
	require.Equal(t, reflect.TypeOf(""), fieldC.FieldType)
}

type dedupHiddenShadowModel struct {
	*entity.Model
	OpenSlot     *string    `json:"-"`
	HaltedReason string     `json:"-"`
	HaltedAt     *time.Time `json:"-"`
	Status       int        `json:"-"`
	StatusText   string     `json:"status"`
	UpdatedAt    time.Time  `json:"-"`
}

func (m *dedupHiddenShadowModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type dedupHiddenShadowManage struct {
	*manage.ManageService[dedupHiddenShadowModel]
}

// TestViewDeduplicatesPreservesDistinctHiddenFieldsAndSupportsHiddenShadowing 验证多个
// json:"-" 字段不会互相误合并，且外层 json:"-" 可遮蔽嵌入层同 Go 字段名的导出字段。
func TestViewDeduplicatesPreservesDistinctHiddenFieldsAndSupportsHiddenShadowing(t *testing.T) {
	mgr := &dedupHiddenShadowManage{}
	mgr.ManageService = manage.NewManageService[dedupHiddenShadowModel](mgr)
	vm := doDedupView[dedupHiddenShadowModel](t, mgr)

	assertNoDuplicateViewFields(t, vm.Fields)
	require.NotNil(t, findFieldByProp(vm.Fields, "OpenSlot"))
	require.NotNil(t, findFieldByProp(vm.Fields, "HaltedReason"))
	require.NotNil(t, findFieldByProp(vm.Fields, "HaltedAt"))
	require.NotNil(t, findFieldByProp(vm.Fields, "Status"))
	require.NotNil(t, findFieldByProp(vm.Fields, "StatusText"))

	updatedField := findFieldByProp(vm.Fields, "UpdatedAt")
	require.NotNil(t, updatedField)
	require.Equal(t, "-", updatedField.Field)
	require.Equal(t, reflect.TypeOf(time.Time{}), updatedField.FieldType)
	for _, f := range vm.Fields {
		require.NotEqual(t, "updatedat", strings.ToLower(strings.TrimSpace(f.Field)))
	}
}

// TestViewDeduplicatesSearchSchemaUsesDeduplicatedOuterFieldType 验证 Manage Search
// 构建的内部 schema 同样复用去重逻辑，updatedAt 唯一且为外层 time.Time 类型。
func TestViewDeduplicatesSearchSchemaUsesDeduplicatedOuterFieldType(t *testing.T) {
	mgr := newDedupTaskManage()
	searchOp := manage.NewSearch[dedupTask](mgr)
	searchOp.SearchItem = &view.SearchItem{Page: 1, Size: 10}
	_, err := searchOp.Do(&crudRequest{})
	require.NoError(t, err)
	require.NotNil(t, searchOp.View)

	assertNoDuplicateViewFields(t, searchOp.View.Fields)
	updatedField := findFieldByProp(searchOp.View.Fields, "UpdatedAt")
	require.NotNil(t, updatedField)
	require.Equal(t, reflect.TypeOf(time.Time{}), updatedField.FieldType)
}
