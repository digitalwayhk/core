package manage

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/trans/rest"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/logx"
)

type testNamedServiceOrder struct {
	*entity.Model
	Name string `json:"name"`
}

func newTestNamedServiceOrder() *testNamedServiceOrder {
	return &testNamedServiceOrder{Model: entity.NewModel()}
}

func (o *testNamedServiceOrder) NewModel() {
	if o.Model == nil {
		o.Model = entity.NewModel()
	}
}

type explicitInterfaceBase[T types.IModel] struct {
	*HookedManageService[T]
}

func (explicitInterfaceBase[T]) ManageServiceName() string {
	return "  Positions  "
}

type orderManageViaInterface struct {
	*explicitInterfaceBase[testNamedServiceOrder]
}

func newOrderManageViaInterface() *orderManageViaInterface {
	own := &orderManageViaInterface{}
	own.explicitInterfaceBase = &explicitInterfaceBase[testNamedServiceOrder]{
		HookedManageService: NewHookedManageService[testNamedServiceOrder](own),
	}
	return own
}

type customManageAction[T types.IModel] struct {
	Operation[T]
}

func (own *customManageAction[T]) RouterInfo() *st.RouterInfo {
	return RouterInfo(own)
}

func (own *customManageAction[T]) New(instance interface{}) st.IRouter {
	owner := own.GetInstance()
	if owner == nil {
		owner = instance
	}
	return &customManageAction[T]{Operation: NewOperation[T](owner)}
}

type orderManageViaSetter struct {
	*ManageService[testNamedServiceOrder]
	custom *customManageAction[testNamedServiceOrder]
}

func newOrderManageViaSetter() *orderManageViaSetter {
	own := &orderManageViaSetter{}
	own.ManageService = WithManageServiceName(NewManageService[testNamedServiceOrder](own), "ledger-core")
	own.custom = &customManageAction[testNamedServiceOrder]{
		Operation: NewOperation[testNamedServiceOrder](own),
	}
	return own
}

func (own *orderManageViaSetter) Routers() []st.IRouter {
	return append(own.ManageService.Routers(), own.custom)
}

func TestManageServiceExplicitServiceName(t *testing.T) {
	ifaceMgr := newOrderManageViaInterface()
	for _, r := range ifaceMgr.Routers() {
		info := r.RouterInfo()
		require.Equal(t, "positions", info.GetServiceName())
		require.Contains(t, info.GetPath(), "/api/manage/positions/ordermanageviainterface/")
	}

	req := rest.NewRequest(httptest.NewRequest(http.MethodPost, "/api/manage/positions/ordermanageviainterface/view", nil))
	res, err := ifaceMgr.View.New(ifaceMgr).(*View[testNamedServiceOrder]).Do(req)
	require.NoError(t, err)
	vm, ok := res.(*view.ViewModel)
	require.True(t, ok)
	require.Equal(t, "positions", vm.ServiceName)

	setterMgr := newOrderManageViaSetter()
	for _, r := range setterMgr.Routers() {
		info := r.RouterInfo()
		require.Equal(t, "ledger-core", info.GetServiceName())
		require.Contains(t, info.GetPath(), "/api/manage/ledger-core/ordermanageviasetter/")
	}
	customInfo := setterMgr.custom.RouterInfo()
	require.Equal(t, "/api/manage/ledger-core/ordermanageviasetter/custommanageaction", customInfo.GetPath())

	setterReq := rest.NewRequest(httptest.NewRequest(http.MethodPost, "/api/manage/ledger-core/ordermanageviasetter/view", nil))
	setterRes, err := setterMgr.View.New(setterMgr).(*View[testNamedServiceOrder]).Do(setterReq)
	require.NoError(t, err)
	setterVM := setterRes.(*view.ViewModel)
	require.Equal(t, "ledger-core", setterVM.ServiceName)
	var customCmd *view.CommandModel
	for _, cmd := range setterVM.Commands {
		if cmd.Command == "custommanageaction" {
			customCmd = cmd
			break
		}
	}
	require.NotNil(t, customCmd)
	require.Equal(t, "/api/manage/ledger-core/ordermanageviasetter/custommanageaction", customCmd.Url)
}

type foreignTargetCategory struct {
	*entity.Model
	Name string `json:"name"`
}

type runtimeOnlyPayload struct {
	Raw string `json:"raw"`
}

type foreignInferenceModel struct {
	*entity.Model
	Title             string                 `json:"title"`
	NotePtr           *string                `json:"notePtr"`
	CountPtr          *int                   `json:"countPtr"`
	Price             decimal.Decimal        `json:"price"`
	ExpiresAt         *time.Time             `json:"expiresAt"`
	Meta              runtimeOnlyPayload     `json:"-"`
	RuntimePtr        *runtimeOnlyPayload    `json:"runtimePtr"`
	CategoryID        uint                   `json:"categoryID"`
	Category          *foreignTargetCategory `json:"category,omitempty" gorm:"-"`
	PrimaryCatID      uint                   `json:"primaryCatID"`
	PrimaryCat        *foreignTargetCategory `json:"primaryCat,omitempty" gorm:"foreignKey:ID;references:PrimaryCatID"`
	unexportedRuntime *runtimeOnlyPayload
}

func (m *foreignInferenceModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type foreignInferenceManage struct {
	*ManageService[foreignInferenceModel]
}

func newForeignInferenceManage() *foreignInferenceManage {
	own := &foreignInferenceManage{}
	own.ManageService = NewManageService[foreignInferenceModel](own)
	return own
}

func TestViewForeignInferenceSuppressesScalarPtrAndNonFKStructs(t *testing.T) {
	var errBuf bytes.Buffer
	previous := logx.Reset()
	logx.SetWriter(logx.NewWriter(&errBuf))
	t.Cleanup(func() {
		logx.Reset()
		if previous != nil {
			logx.SetWriter(previous)
		}
	})

	mgr := newForeignInferenceManage()
	req := rest.NewRequest(httptest.NewRequest(http.MethodPost, "/api/manage/test/foreigninferencemanage/view", nil))
	res, err := mgr.View.New(mgr).(*View[foreignInferenceModel]).Do(req)
	require.NoError(t, err)

	vm, ok := res.(*view.ViewModel)
	require.True(t, ok)
	require.NotContains(t, errBuf.String(), "生成外键属性时异常")

	noteField := vm.ViewField("notePtr")
	require.NotNil(t, noteField)
	require.Equal(t, "string", noteField.Type)
	require.Nil(t, noteField.Foreign)

	countField := vm.ViewField("countPtr")
	require.NotNil(t, countField)
	require.Equal(t, "int", countField.Type)
	require.Nil(t, countField.Foreign)

	expiresField := vm.ViewField("expiresAt")
	require.NotNil(t, expiresField)
	require.Equal(t, "datetime", expiresField.Type)
	require.Nil(t, expiresField.Foreign)

	catIDField := vm.ViewField("categoryID")
	require.NotNil(t, catIDField)
	require.NotNil(t, catIDField.Foreign)
	require.True(t, catIDField.Foreign.IsFkey)
	require.Equal(t, "foreignTargetCategory", catIDField.Foreign.OneObjectTypeName)

	primaryCatIDField := vm.ViewField("primaryCatID")
	require.NotNil(t, primaryCatIDField)
	require.NotNil(t, primaryCatIDField.Foreign)
	require.True(t, primaryCatIDField.Foreign.IsFkey)
	require.Equal(t, "foreignTargetCategory", primaryCatIDField.Foreign.OneObjectTypeName)

	rawJSON, err := json.Marshal(vm)
	require.NoError(t, err)
	require.NotEmpty(t, rawJSON)
}

type brokenExplicitFKModel struct {
	*entity.Model
	Broken *foreignTargetCategory `json:"broken,omitempty" gorm:"foreignKey:ID;references:MissingID"`
}

func (m *brokenExplicitFKModel) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type brokenExplicitFKManage struct {
	*ManageService[brokenExplicitFKModel]
}

func TestViewExplicitBrokenForeignKeyLogsErrorWithoutHalfBakedForeign(t *testing.T) {
	var errBuf bytes.Buffer
	previous := logx.Reset()
	logx.SetWriter(logx.NewWriter(&errBuf))
	t.Cleanup(func() {
		logx.Reset()
		if previous != nil {
			logx.SetWriter(previous)
		}
	})

	mgr := &brokenExplicitFKManage{}
	mgr.ManageService = NewManageService[brokenExplicitFKModel](mgr)
	req := rest.NewRequest(httptest.NewRequest(http.MethodPost, "/api/manage/test/brokenexplicitfkmanage/view", nil))
	res, err := mgr.View.New(mgr).(*View[brokenExplicitFKModel]).Do(req)
	require.NoError(t, err)
	vm := res.(*view.ViewModel)
	require.Contains(t, errBuf.String(), "MissingID")
	for _, f := range vm.Fields {
		require.Nil(t, f.Foreign)
	}
}
