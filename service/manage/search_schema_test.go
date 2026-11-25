package manage_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/stretchr/testify/require"
)

type schemaLedger struct {
	*entity.Model
	TransactionID uint           `json:"publicTxn,string"`
	Fingerprint   string         `json:"-"`
	Entries       []*schemaEntry `json:"entries" gorm:"-;foreignkey:TransactionID;references:TransactionID"`
}

func (m *schemaLedger) NewModel() { m.Model = entity.NewModel() }

type schemaEntry struct {
	*entity.Model
	TransactionID uint   `json:"transactionID,string"`
	AccountID     string `json:"accountRef"`
	ArchivedBy    string `json:"-"`
}

func (m *schemaEntry) NewModel() { m.Model = entity.NewModel() }

type schemaRoute struct {
	st.IRouter
	info *st.RouterInfo
}

func (r schemaRoute) RouterInfo() *st.RouterInfo { return r.info }

type schemaOwner struct {
	*manage.ManageService[schemaLedger]
	routes                                                           []st.IRouter
	action                                                           pt.IDataAction
	catalogLookups, viewModelCalls, viewChildCalls, viewCommandCalls int
}

func (o *schemaOwner) Routers() []st.IRouter { return o.routes }

func (o *schemaOwner) GetList() any { return entity.NewModelList[schemaLedger](o.action) }

func (o *schemaOwner) ViewModel(*view.ViewModel)           { o.viewModelCalls++ }
func (o *schemaOwner) ViewChildModel(*view.ViewChildModel) { o.viewChildCalls++ }
func (o *schemaOwner) ViewCommandModel(*view.CommandModel) { o.viewCommandCalls++ }

func (o *schemaOwner) ViewFieldModel(_ any, f *view.FieldModel) {
	if f.PropField == "TransactionID" {
		o.catalogLookups++
		f.ComBoxValue(1, "市场目录选项")
	}
}

func (*schemaOwner) SearchBefore(sender any, _ st.IRequest) (any, error, bool) {
	op := sender.(*manage.Search[schemaLedger])
	return validateSchemaFilter(op.SearchItem)
}

func (*schemaOwner) ChildSearchBefore(sender any, _ st.IRequest) (any, error, bool) {
	op := sender.(*manage.Search[schemaLedger])
	for _, child := range op.View.ChildModels {
		if child.Name == op.SearchItem.ChildModel.Name {
			op.SearchItem.ChildModel = child
			op.SearchItem.View = &child.ViewModel
			return validateSchemaFilter(op.SearchItem)
		}
	}
	return nil, errors.New("历史账本明细关系不可用"), true
}

func validateSchemaFilter(item *view.SearchItem) (any, error, bool) {
	for _, term := range item.WhereList {
		field := item.View.ViewField(term.Name)
		if field == nil || !field.Visible || !field.IsSearch {
			return nil, errors.New("冷账查询字段不可筛选"), true
		}
	}
	return nil, nil, false
}

func TestRegisteredManageSearchUsesStableModelSchema(t *testing.T) {
	const service = "manage-schema-fixture"
	const id = uint(9007199254740993)
	owner := &schemaOwner{action: &extendedMockDataAction{loadFn: func(item *pt.SearchItem, _ any) error {
		switch item.Model.(type) {
		case *schemaLedger:
			require.Len(t, item.WhereList, 1)
			require.Equal(t, "TransactionID", item.WhereList[0].Column)
			require.Equal(t, id, item.WhereList[0].Value)
		case *schemaEntry:
			require.Len(t, item.WhereList, 2)
			require.Equal(t, "AccountID", item.WhereList[0].Column)
			require.Equal(t, "active", item.WhereList[0].Value)
			require.Equal(t, "TransactionID", item.WhereList[1].Column)
			require.Equal(t, id, item.WhereList[1].Value)
		default:
			t.Fatalf("未知查询模型 %T", item.Model)
		}
		item.Total = 1
		return nil
	}}}
	owner.ManageService = manage.NewManageService[schemaLedger](owner)
	for _, route := range []struct {
		operation st.IRouter
		command   string
	}{{owner.View, "view"}, {owner.Search, "search"}, {owner.Add, "add"}} {
		info := &st.RouterInfo{
			Path:        "/api/manage/" + service + "/ledger/" + route.command,
			ServiceName: service, PathType: st.ManageType, Method: http.MethodPost,
			InstanceName: route.command, StructName: strings.ToUpper(route.command[:1]) + route.command[1:],
		}
		info.SetInstance(route.operation)
		owner.routes = append(owner.routes, schemaRoute{IRouter: route.operation, info: info})
	}
	ctx := &router.ServiceContext{Config: &config.ServerConfig{}, Service: &st.Service{Name: service, Routers: owner.routes}}
	registered := router.NewServiceRouter(ctx, nil)
	request := func(command, body string) st.IResponse {
		path := "/api/manage/" + service + "/ledger/" + command
		return registered.GetRouter(path).Exec(router.NewRequest(registered, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))))
	}
	calls := func() [4]int {
		return [4]int{owner.catalogLookups, owner.viewModelCalls, owner.viewChildCalls, owner.viewCommandCalls}
	}
	mainQuery := `{"whereList":[{"name":"publicTxn","value":"9007199254740993"}]}`
	first := request("search", mainQuery)
	require.True(t, first.GetSuccess(), "%v", first.GetError())
	require.Equal(t, [4]int{}, calls(), "首次 Search 不执行目录查询及展示 Hook")

	display := request("view", "")
	require.True(t, display.GetSuccess(), "%v", display.GetError())
	require.NotNil(t, display.GetData().(*view.ViewModel).ViewField("publicTxn").ComVtp)
	viewCalls := calls()
	require.Positive(t, viewCalls[0])
	require.Positive(t, viewCalls[1])
	require.Positive(t, viewCalls[2])
	require.Positive(t, viewCalls[3])

	child := request("search", `{"parent":{"publicTxn":"9007199254740993"},"childModel":{"name":"Entries"},"whereList":[{"name":"accountRef","value":"active"}]}`)
	require.True(t, child.GetSuccess(), "%v", child.GetError())
	require.Equal(t, int64(1), child.GetData().(*view.TableData).Total)
	hidden := request("search", `{"whereList":[{"name":"Fingerprint","value":"hidden"}]}`)
	require.False(t, hidden.GetSuccess())
	hiddenChild := request("search", `{"parent":{"publicTxn":"9007199254740993"},"childModel":{"name":"Entries"},"whereList":[{"name":"ArchivedBy","value":"hidden"}]}`)
	require.False(t, hiddenChild.GetSuccess())
	reused := request("search", mainQuery)
	require.True(t, reused.GetSuccess(), "%v", reused.GetError())
	require.Equal(t, viewCalls, calls(), "View 后的 Search 和子表查询也不增加目录查询")
}
