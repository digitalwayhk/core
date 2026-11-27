package manage_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/server/router"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/stretchr/testify/require"
)

type nestedBaseDataModel struct {
	*entity.BaseModel
	Tenant string `json:"tenant"`
}

type nestedProductModel struct {
	*nestedBaseDataModel
	Name      string      `json:"name"`
	SecretKey string      `json:"-"`
	NotePtr   *string     `json:"notePtr"`
	Children  []*testItem `gorm:"foreignkey:ID" json:"children"`
}

func (n *nestedProductModel) NewModel() {
	if n.nestedBaseDataModel == nil {
		n.nestedBaseDataModel = &nestedBaseDataModel{BaseModel: entity.NewBaseModel()}
		return
	}
	if n.BaseModel == nil {
		n.BaseModel = entity.NewBaseModel()
	}
}

type concurrentWriteOwner struct {
	*manage.ManageService[nestedProductModel]
	action      *extendedMockDataAction
	editEntered chan struct{}
	editResume  chan struct{}
}

func (*concurrentWriteOwner) Routers() []st.IRouter { return nil }

func (o *concurrentWriteOwner) GetList() interface{} {
	return entity.NewModelList[nestedProductModel](o.action)
}

func (o *concurrentWriteOwner) DoBefore(sender interface{}, req st.IRequest) (interface{}, error, bool) {
	if _, ok := sender.(*manage.Edit[nestedProductModel]); ok && req.GetTraceId() == "edit-A" {
		close(o.editEntered)
		<-o.editResume
	}
	return nil, nil, false
}

func TestManageWritePoolIsolatesConcurrentEditRequests(t *testing.T) {
	createdAt := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)
	note := "keep-me"
	var mu sync.Mutex
	records := map[uint]*nestedProductModel{
		1: {
			nestedBaseDataModel: &nestedBaseDataModel{
				BaseModel: &entity.BaseModel{
					Model:           &entity.Model{ID: 1, CreatedAt: &createdAt, Hashcode: "h1"},
					Code:            "c1",
					CreatedUserName: "creator-1",
				},
				Tenant: "t1",
			},
			Name:      "old-1",
			SecretKey: "secret-1",
			NotePtr:   &note,
		},
		2: {
			nestedBaseDataModel: &nestedBaseDataModel{
				BaseModel: &entity.BaseModel{
					Model:           &entity.Model{ID: 2, CreatedAt: &createdAt, Hashcode: "h2"},
					Code:            "c2",
					CreatedUserName: "creator-2",
				},
				Tenant: "t2",
			},
			Name:      "old-2",
			SecretKey: "secret-2",
		},
	}

	action := &extendedMockDataAction{
		loadFn: func(si *pt.SearchItem, result interface{}) error {
			mu.Lock()
			defer mu.Unlock()
			slice := result.(*[]*nestedProductModel)
			for _, w := range si.WhereList {
				if strings.EqualFold(w.Column, "id") {
					id, ok := w.Value.(uint)
					if ok && records[id] != nil {
						cp := *records[id]
						bm := *records[id].BaseModel
						m := *records[id].BaseModel.Model
						bm.Model = &m
						nbm := *records[id].nestedBaseDataModel
						nbm.BaseModel = &bm
						cp.nestedBaseDataModel = &nbm
						*slice = append(*slice, &cp)
					}
				}
			}
			return nil
		},
	}

	owner := &concurrentWriteOwner{
		action:      action,
		editEntered: make(chan struct{}),
		editResume:  make(chan struct{}),
	}
	owner.ManageService = manage.NewManageService[nestedProductModel](owner)

	// Confirm every write operation factory returns distinct per-request instances.
	for name, op := range map[string]st.IRouter{
		"add":     owner.Add,
		"edit":    owner.Edit,
		"remove":  owner.Remove,
		"submit":  owner.Submit,
		"release": owner.Release,
	} {
		route := readPoolRoute(op, name)
		first, second := route.New(), route.New()
		require.NotSame(t, first, second, "%s must isolate active pool borrowers", name)
		require.NotSame(t, op, first, "%s prototype must not be handed out directly", name)
		invalidResp := route.Exec(readPoolRequest(route, "bad-json", "zh-CN", "{"))
		require.False(t, invalidResp.GetSuccess())
		nextResp := route.Exec(readPoolRequest(route, "bad-json-2", "zh-CN", "{"))
		require.False(t, nextResp.GetSuccess())
	}

	editRoute := readPoolRoute(owner.Edit, "edit")
	resA := make(chan st.IResponse, 1)
	go func() {
		resA <- editRoute.Exec(readPoolRequest(editRoute, "edit-A", "zh-CN", `{"id":"1","code":"c1","name":"new-1"}`))
	}()
	<-owner.editEntered
	resB := editRoute.Exec(readPoolRequest(editRoute, "edit-B", "zh-CN", `{"id":"2","code":"c2","name":"new-2"}`))
	close(owner.editResume)
	gotA := <-resA

	require.True(t, gotA.GetSuccess(), "%v", gotA.GetError())
	require.True(t, resB.GetSuccess(), "%v", resB.GetError())

	require.Len(t, action.updated, 2)
	byID := map[uint]*nestedProductModel{}
	for _, raw := range action.updated {
		item := raw.(*nestedProductModel)
		byID[item.GetID()] = item
	}
	require.Contains(t, byID, uint(1))
	require.Contains(t, byID, uint(2))
	require.Equal(t, "c1", byID[1].Code)
	require.Equal(t, "new-1", byID[1].Name)
	require.Equal(t, "secret-1", byID[1].SecretKey, "json:\"-\" fields must be preserved across Edit")
	require.NotNil(t, byID[1].CreatedAt, "CreatedAt must not be wiped to nil across Edit")
	require.Equal(t, createdAt, *byID[1].CreatedAt)
	require.Equal(t, "creator-1", byID[1].CreatedUserName)
	require.NotNil(t, byID[1].NotePtr)
	require.Equal(t, "keep-me", *byID[1].NotePtr)
	require.Equal(t, "c2", byID[2].Code)
	require.Equal(t, "new-2", byID[2].Name)
	require.Equal(t, "secret-2", byID[2].SecretKey)
}

func TestSubmitNestedBaseModelTransitionsState(t *testing.T) {
	stored := &nestedProductModel{
		nestedBaseDataModel: &nestedBaseDataModel{
			BaseModel: entity.NewBaseModel(),
			Tenant:    "t1",
		},
		Name: "nested-item",
	}
	stored.ID = 77
	stored.Code = "nested-77"
	stored.State = 0

	da := &extendedMockDataAction{
		loadFn: func(si *pt.SearchItem, result interface{}) error {
			slice := result.(*[]*nestedProductModel)
			*slice = append(*slice, stored)
			return nil
		},
	}
	owner := &concurrentWriteOwner{action: da}
	owner.ManageService = manage.NewManageService[nestedProductModel](owner)

	sub := owner.Submit.New(owner.Submit).(*manage.Submit[nestedProductModel])
	reqModel := &nestedProductModel{}
	reqModel.NewModel()
	reqModel.ID = 77
	sub.Model = reqModel

	out, err := sub.Do(&crudRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, stored.State, "multi-level embedded BaseModel must transition State 0 -> 1")
	require.Len(t, da.updated, 1)
	require.Same(t, stored, out)
}

func TestSearchForeignAndChildRejectInvalidInputsWithoutPanic(t *testing.T) {
	svc := newTestSearchManageSvc[nestedProductModel](&extendedMockDataAction{})
	s := manage.NewSearch[nestedProductModel](svc)
	s.New(svc)

	// Foreign search with non-pointer scalar field must return 400 validation error, not panic.
	s.SearchItem = &view.SearchItem{
		Page: 1,
		Size: 10,
		Field: &view.FieldModel{
			Field:   "Name",
			Foreign: &view.ForeignModel{OneObjectField: "Name"},
		},
		Foreign: &view.ForeignModel{
			ManyObjectTypeName: "nestedProductModel",
			OneObjectField:     "Name",
		},
	}
	_, err := s.Do(&crudRequest{})
	require.Error(t, err)
	require.Equal(t, st.ErrorKindValidation, st.ResolvePublicError(err).Kind)

	// Child search with unregistered child model name must return 400 validation error.
	s.SearchItem = &view.SearchItem{
		Page:       1,
		Size:       10,
		Parent:     &nestedProductModel{Name: "p"},
		ChildModel: &view.ViewChildModel{ViewModel: view.ViewModel{Name: "NonExistent"}, ForeignKey: "bad_col"},
	}
	_, err = s.Do(&crudRequest{})
	require.Error(t, err)
	require.Equal(t, st.ErrorKindValidation, st.ResolvePublicError(err).Kind)
}

type viewAfterHookOwner struct {
	*manage.ManageService[testItem]
	afterErr error
	override *view.ViewModel
}

func (*viewAfterHookOwner) Routers() []st.IRouter { return nil }
func (o *viewAfterHookOwner) DoAfter(sender interface{}, req st.IRequest) (interface{}, error) {
	if o.afterErr != nil {
		return nil, o.afterErr
	}
	return o.override, nil
}

func TestViewDoPropagatesDoAfterErrorAndOverride(t *testing.T) {
	owner := &viewAfterHookOwner{afterErr: st.NewPublicError(st.ErrorKindForbidden, 0, "forbidden", nil)}
	owner.ManageService = manage.NewManageService[testItem](owner)
	v := owner.View.New(owner.View).(*manage.View[testItem])
	_, err := v.Do(&crudRequest{})
	require.Error(t, err)
	require.Equal(t, st.ErrorKindForbidden, st.ResolvePublicError(err).Kind)

	custom := &view.ViewModel{Name: "custom"}
	owner.afterErr = nil
	owner.override = custom
	out, err := v.Do(&crudRequest{})
	require.NoError(t, err)
	require.Same(t, custom, out)

	req := httptest.NewRequest(http.MethodPost, "/api/manage/s/m/view", nil)
	_ = router.NewRequest(&router.ServiceRouter{}, req)
}
