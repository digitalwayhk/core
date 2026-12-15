package manage_test

import (
	"errors"
	"testing"

	"github.com/digitalwayhk/core/pkg/persistence/entity"
	pt "github.com/digitalwayhk/core/pkg/persistence/types"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/stretchr/testify/require"
)

type targetResolverHookOwner struct {
	*testManageSvc[testBaseItem]
	resolveFn             func(sender interface{}, model *testBaseItem, req st.IRequest) (*testBaseItem, error)
	resolveCalls          int
	validationAfterCalls  int
	onSubmitCalls         int
	lastSubmitTarget      *testBaseItem
	lastResolvedSender    interface{}
}

func newTargetResolverHookOwner(ada pt.IDataAction) *targetResolverHookOwner {
	return &targetResolverHookOwner{
		testManageSvc: newTestManageSvc[testBaseItem](ada),
	}
}

func (o *targetResolverHookOwner) ValidationAfter(sender interface{}, req st.IRequest) error {
	o.validationAfterCalls++
	return nil
}

func (o *targetResolverHookOwner) ResolveManageTarget(sender interface{}, model *testBaseItem, req st.IRequest) (*testBaseItem, error) {
	o.resolveCalls++
	o.lastResolvedSender = sender
	if o.resolveFn != nil {
		return o.resolveFn(sender, model, req)
	}
	return nil, nil
}

func (o *targetResolverHookOwner) OnSubmit(item *testBaseItem, req st.IRequest) error {
	o.onSubmitCalls++
	o.lastSubmitTarget = item
	return nil
}

type validationAfterTrackingSvc struct {
	*testManageSvc[testBaseItem]
	validationAfterCalls int
}

func (s *validationAfterTrackingSvc) ValidationAfter(sender interface{}, req st.IRequest) error {
	s.validationAfterCalls++
	return nil
}

func TestEditRemoveSubmitFailClosedOnAmbiguousID(t *testing.T) {
	newAmbiguousAction := func(t *testing.T) *extendedMockDataAction {
		t.Helper()
		return &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, result interface{}) error {
				require.Equal(t, 1, si.Page)
				require.Equal(t, 2, si.Size)
				require.True(t, si.SkipCount)
				require.Len(t, si.WhereList, 1)
				require.Equal(t, "Id", si.WhereList[0].Column)
				require.Equal(t, uint(42), si.WhereList[0].Value)

				slice, ok := result.(*[]*testBaseItem)
				require.True(t, ok)
				*slice = append(*slice, newTestBaseItem(42, 0), newTestBaseItem(42, 0))
				return nil
			},
		}
	}

	assertConflict := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		contract := st.ResolvePublicError(err)
		require.Equal(t, st.ErrorKindConflict, contract.Kind)
		require.Equal(t, st.PublicCodeConflict, contract.Code)
		require.Equal(t, 409, contract.HTTPStatus)
		require.Equal(t, "record target is ambiguous", contract.Message)
	}

	t.Run("Edit.Validation", func(t *testing.T) {
		svc := &validationAfterTrackingSvc{testManageSvc: newTestManageSvc[testBaseItem](newAmbiguousAction(t))}
		edit := manage.NewEdit[testBaseItem](nil).New(svc).(*manage.Edit[testBaseItem])
		edit.Model = newTestBaseItem(42, 0)

		err := edit.Validation(&crudRequest{})
		assertConflict(t, err)
		require.Nil(t, edit.OldItem)
		require.Zero(t, svc.validationAfterCalls)
	})

	t.Run("Remove.Validation", func(t *testing.T) {
		svc := &validationAfterTrackingSvc{testManageSvc: newTestManageSvc[testBaseItem](newAmbiguousAction(t))}
		remove := manage.NewRemove[testBaseItem](nil).New(svc).(*manage.Remove[testBaseItem])
		remove.Model = newTestBaseItem(42, 0)

		err := remove.Validation(&crudRequest{})
		assertConflict(t, err)
		require.Nil(t, remove.OldItem)
		require.Zero(t, svc.validationAfterCalls)
	})

	t.Run("Submit.Do", func(t *testing.T) {
		da := newAmbiguousAction(t)
		svc := newTestManageSvc[testBaseItem](da)
		sub := manage.NewSubmit[testBaseItem](nil).New(svc).(*manage.Submit[testBaseItem])
		sub.Model = newTestBaseItem(42, 0)

		_, err := sub.Do(&crudRequest{})
		assertConflict(t, err)
		require.Empty(t, da.updated)
		require.False(t, svc.doAfterCalled)
	})
}

func TestIManageTargetResolverForEditRemoveAndSubmit(t *testing.T) {
	t.Run("nil model still fails before resolver", func(t *testing.T) {
		owner := newTargetResolverHookOwner(&extendedMockDataAction{})
		edit := manage.NewEdit[testBaseItem](nil).New(owner).(*manage.Edit[testBaseItem])

		err := edit.Validation(&crudRequest{})
		contract := st.ResolvePublicError(err)
		require.Equal(t, st.ErrorKindValidation, contract.Kind)
		require.Equal(t, "record id is required", contract.Message)
		require.Zero(t, owner.resolveCalls)
	})

	t.Run("Edit resolves zero-ID projection via business key and preserves ValidationAfter", func(t *testing.T) {
		loadCalls := 0
		da := &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, _ interface{}) error {
				loadCalls++
				return nil
			},
		}
		owner := newTargetResolverHookOwner(da)
		resolvedTarget := newTestBaseItem(88, 0)
		resolvedTarget.Title = "shard-2-user"
		owner.resolveFn = func(sender interface{}, model *testBaseItem, req st.IRequest) (*testBaseItem, error) {
			require.Equal(t, "user-key", model.Code)
			return resolvedTarget, nil
		}

		// 验证池化克隆路径 New(owner) 仍保留 IManageTargetResolver[T]
		baseEdit := manage.NewEdit[testBaseItem](owner)
		pooledEdit := baseEdit.New(owner).(*manage.Edit[testBaseItem])

		reqModel := newTestBaseItem(0, 0) // 投影行 ID 可为 0
		reqModel.Code = "user-key"
		reqModel.Title = "updated-title"
		pooledEdit.Model = reqModel

		err := pooledEdit.Validation(&crudRequest{})
		require.NoError(t, err)
		require.Equal(t, 1, owner.resolveCalls)
		require.Same(t, pooledEdit, owner.lastResolvedSender)
		require.Same(t, resolvedTarget, pooledEdit.OldItem)
		require.Equal(t, 1, owner.validationAfterCalls)
		require.Zero(t, loadCalls, "resolver must bypass default ID SearchId load")
	})

	t.Run("Remove resolves target via resolver and preserves ValidationAfter", func(t *testing.T) {
		loadCalls := 0
		da := &extendedMockDataAction{
			loadFn: func(_ *pt.SearchItem, _ interface{}) error {
				loadCalls++
				return nil
			},
		}
		owner := newTargetResolverHookOwner(da)
		resolvedTarget := newTestBaseItem(99, 0)
		owner.resolveFn = func(_ interface{}, model *testBaseItem, _ st.IRequest) (*testBaseItem, error) {
			require.Equal(t, "shard-3-key", model.Code)
			return resolvedTarget, nil
		}

		baseRemove := manage.NewRemove[testBaseItem](owner)
		pooledRemove := baseRemove.New(owner).(*manage.Remove[testBaseItem])
		reqModel := newTestBaseItem(0, 0)
		reqModel.Code = "shard-3-key"
		pooledRemove.Model = reqModel

		require.NoError(t, pooledRemove.Validation(&crudRequest{}))
		require.Equal(t, 1, owner.resolveCalls)
		require.Same(t, resolvedTarget, pooledRemove.OldItem)
		require.Equal(t, 1, owner.validationAfterCalls)
		require.Zero(t, loadCalls)
	})

	t.Run("Submit resolves target and passes it to ISubmitHook without default ID load", func(t *testing.T) {
		loadCalls := 0
		da := &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, result interface{}) error {
				loadCalls++
				if slice, ok := result.(*[]*testBaseItem); ok {
					*slice = append(*slice, newTestBaseItem(101, 0))
				}
				return nil
			},
		}
		owner := newTargetResolverHookOwner(da)
		resolvedTarget := newTestBaseItem(101, 1) // State=1 跳过 list.Update
		owner.resolveFn = func(_ interface{}, model *testBaseItem, _ st.IRequest) (*testBaseItem, error) {
			require.Equal(t, "submit-key", model.Code)
			return resolvedTarget, nil
		}

		baseSubmit := manage.NewSubmit[testBaseItem](owner)
		pooledSubmit := baseSubmit.New(owner).(*manage.Submit[testBaseItem])
		reqModel := newTestBaseItem(0, 0)
		reqModel.Code = "submit-key"
		pooledSubmit.Model = reqModel

		res, err := pooledSubmit.Do(&crudRequest{})
		require.NoError(t, err)
		require.Same(t, resolvedTarget, res)
		require.Equal(t, 1, owner.resolveCalls)
		require.Equal(t, 1, owner.onSubmitCalls)
		require.Same(t, resolvedTarget, owner.lastSubmitTarget)
		require.Zero(t, loadCalls)
	})

	t.Run("resolver returning nil maps to 404 record not found", func(t *testing.T) {
		owner := newTargetResolverHookOwner(&extendedMockDataAction{})
		owner.resolveFn = func(interface{}, *testBaseItem, st.IRequest) (*testBaseItem, error) {
			return nil, nil
		}

		edit := manage.NewEdit[testBaseItem](owner).New(owner).(*manage.Edit[testBaseItem])
		edit.Model = newTestBaseItem(0, 0)
		err := edit.Validation(&crudRequest{})
		require.Equal(t, st.ErrorKindNotFound, st.ResolvePublicError(err).Kind)
		require.Equal(t, "record not found", st.ResolvePublicError(err).Message)

		remove := manage.NewRemove[testBaseItem](owner).New(owner).(*manage.Remove[testBaseItem])
		remove.Model = newTestBaseItem(0, 0)
		err = remove.Validation(&crudRequest{})
		require.Equal(t, st.ErrorKindNotFound, st.ResolvePublicError(err).Kind)
		require.Equal(t, "record not found", st.ResolvePublicError(err).Message)

		sub := manage.NewSubmit[testBaseItem](owner).New(owner).(*manage.Submit[testBaseItem])
		sub.Model = newTestBaseItem(0, 0)
		_, err = sub.Do(&crudRequest{})
		require.Equal(t, st.ErrorKindNotFound, st.ResolvePublicError(err).Kind)
		require.Equal(t, "record not found", st.ResolvePublicError(err).Message)
	})

	t.Run("resolver custom PublicError propagates unchanged", func(t *testing.T) {
		customErr := st.NewPublicError(st.ErrorKindValidation, 0, "userID_required", errors.New("missing userID"))
		owner := newTargetResolverHookOwner(&extendedMockDataAction{})
		owner.resolveFn = func(interface{}, *testBaseItem, st.IRequest) (*testBaseItem, error) {
			return nil, customErr
		}

		edit := manage.NewEdit[testBaseItem](owner).New(owner).(*manage.Edit[testBaseItem])
		edit.Model = newTestBaseItem(0, 0)
		err := edit.Validation(&crudRequest{})
		require.ErrorIs(t, err, customErr)
		require.Equal(t, "userID_required", st.ResolvePublicError(err).Message)

		remove := manage.NewRemove[testBaseItem](owner).New(owner).(*manage.Remove[testBaseItem])
		remove.Model = newTestBaseItem(0, 0)
		err = remove.Validation(&crudRequest{})
		require.ErrorIs(t, err, customErr)

		sub := manage.NewSubmit[testBaseItem](owner).New(owner).(*manage.Submit[testBaseItem])
		sub.Model = newTestBaseItem(0, 0)
		_, err = sub.Do(&crudRequest{})
		require.ErrorIs(t, err, customErr)
	})
}

type truncParentItem struct {
	*entity.Model
	TransactionID uint              `json:"transactionID,string"`
	Entries       []*truncChildItem `json:"entries" gorm:"-;foreignkey:TransactionID;references:TransactionID"`
}

func (m *truncParentItem) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type truncChildItem struct {
	*entity.Model
	TransactionID uint   `json:"transactionID,string"`
	Note          string `json:"note"`
}

func (m *truncChildItem) NewModel() {
	if m.Model == nil {
		m.Model = entity.NewModel()
	}
}

type truncTrackingSvc struct {
	*testSearchManageSvc[truncParentItem]
	lastSearchAfter *view.TableData
	lastChildAfter  *view.TableData
}

func newTruncTrackingSvc(ada pt.IDataAction) *truncTrackingSvc {
	return &truncTrackingSvc{
		testSearchManageSvc: newTestSearchManageSvc[truncParentItem](ada),
	}
}

func (s *truncTrackingSvc) OnSearchData(list interface{}, total int64) *view.TableData {
	return &view.TableData{Rows: list, Total: total}
}

func (s *truncTrackingSvc) SearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error) {
	s.lastSearchAfter = result
	return s.testSearchManageSvc.SearchAfter(sender, result, req)
}

func (s *truncTrackingSvc) ChildSearchAfter(sender interface{}, result *view.TableData, req st.IRequest) (interface{}, error) {
	s.lastChildAfter = result
	return s.testSearchManageSvc.ChildSearchAfter(sender, result, req)
}

func TestSearchAndChildSearchPropagateTruncation(t *testing.T) {
	t.Run("main search propagates truncated=true and message before SearchAfter", func(t *testing.T) {
		da := &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, result interface{}) error {
				si.Total = 5001
				si.Truncated = true
				si.TruncatedMessage = "shard limit 5000 reached"
				return nil
			},
		}
		svc := newTruncTrackingSvc(da)
		s := manage.NewSearch[truncParentItem](svc).New(svc).(*manage.Search[truncParentItem])
		s.SearchItem = &view.SearchItem{Page: 1, Size: 20}

		res, err := s.Do(&crudRequest{})
		require.NoError(t, err)
		td := res.(*view.TableData)
		require.True(t, td.Truncated)
		require.Equal(t, "shard limit 5000 reached", td.TruncatedMessage)
		require.Same(t, td, svc.lastSearchAfter)
	})

	t.Run("main search keeps truncated=false when not truncated", func(t *testing.T) {
		da := &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, _ interface{}) error {
				si.Total = 5
				si.Truncated = false
				return nil
			},
		}
		svc := newTruncTrackingSvc(da)
		s := manage.NewSearch[truncParentItem](svc).New(svc).(*manage.Search[truncParentItem])
		s.SearchItem = &view.SearchItem{Page: 1, Size: 20}

		res, err := s.Do(&crudRequest{})
		require.NoError(t, err)
		td := res.(*view.TableData)
		require.False(t, td.Truncated)
		require.Empty(t, td.TruncatedMessage)
	})

	t.Run("child search propagates truncated=true and message before ChildSearchAfter", func(t *testing.T) {
		da := &extendedMockDataAction{
			loadFn: func(si *pt.SearchItem, result interface{}) error {
				si.Total = 6000
				si.Truncated = true
				si.TruncatedMessage = "child query truncated at 5000"
				return nil
			},
		}
		svc := newTruncTrackingSvc(da)
		s := manage.NewSearch[truncParentItem](svc).New(svc).(*manage.Search[truncParentItem])
		s.SearchItem = &view.SearchItem{
			Page:       1,
			Size:       20,
			Parent:     &truncParentItem{Model: entity.NewModel(), TransactionID: 777},
			ChildModel: &view.ViewChildModel{ViewModel: view.ViewModel{Name: "Entries"}},
		}

		res, err := s.Do(&crudRequest{})
		require.NoError(t, err)
		td := res.(*view.TableData)
		require.True(t, td.Truncated)
		require.Equal(t, "child query truncated at 5000", td.TruncatedMessage)
		require.Same(t, td, svc.lastChildAfter)
	})
}
