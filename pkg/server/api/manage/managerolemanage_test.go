// 本文件验证系统角色页面、精确权限 CRUD 和菜单默认权限绑定契约。
package manage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/smodels"
	servertype "github.com/digitalwayhk/core/pkg/server/types"
	manageservice "github.com/digitalwayhk/core/service/manage"
	"github.com/stretchr/testify/require"
)

func TestManageRoleManageExposesStandardCRUD(t *testing.T) {
	manage := NewManageRoleManage()
	commands := make([]string, 0)
	for _, route := range manage.Routers() {
		commands = append(commands, route.RouterInfo().GetCommand())
	}

	require.ElementsMatch(t, []string{"view", "search", "add", "edit", "remove", "rolepermissions"}, commands)
}

func TestManageRolePermissionManageExposesBindingAndExactCRUD(t *testing.T) {
	manage := NewManageRolePermissionManage()
	commands := make([]string, 0)
	for _, route := range manage.Routers() {
		commands = append(commands, route.RouterInfo().GetCommand())
	}

	require.ElementsMatch(t, []string{"view", "search", "add", "edit", "remove", "bindmenu", "permissionselection", "savepermissionselection"}, commands)
}

func TestRolePermissionViewExcludesInternalAPIButtons(t *testing.T) {
	manage := NewManageRolePermissionManage()
	model := manageservice.GetViewModel(manage)
	manage.ViewModel(model)
	commands := make([]string, 0, len(model.Commands))
	for _, command := range model.Commands {
		commands = append(commands, command.Command)
	}
	require.ElementsMatch(t, []string{"add", "edit", "remove", "bindmenu"}, commands)
}

func TestDefaultMenuPermissionRowsOnlyIncludeViewAndSearch(t *testing.T) {
	menu := smodels.NewMenuModel()
	menu.Url = "/api/manage/orders/ordermanage"
	for _, command := range []string{"view", "search", "add", "approve"} {
		permission := smodels.NewPermissionsModel()
		permission.Name = command
		permission.Url = menu.Url + "/" + command
		menu.Permissions = append(menu.Permissions, permission)
	}

	rows := defaultMenuPermissionRows("ops.operator", "orders", menu)

	require.Len(t, rows, 2)
	require.Equal(t, "view", rows[0].Command)
	require.Equal(t, menu.Url+"/view", rows[0].Path)
	require.Equal(t, "search", rows[1].Command)
	require.Equal(t, menu.Url+"/search", rows[1].Path)
}

func TestBindDefaultMenuPermissionsIsIdempotent(t *testing.T) {
	role := smodels.NewManageRoleModel()
	role.Code = "ops.operator"
	role.Enabled = true
	role.Policy = servertype.ManageRolePolicyExplicit
	menu := smodels.NewMenuModel()
	menu.Url = "/api/manage/orders/ordermanage"
	for _, command := range []string{"view", "search", "remove"} {
		permission := smodels.NewPermissionsModel()
		permission.Name = command
		permission.Url = menu.Url + "/" + command
		menu.Permissions = append(menu.Permissions, permission)
	}
	store := &manageRoleBindingStoreStub{role: role, menu: menu}
	binding := ManageRoleMenuBinding{RoleCode: role.Code, Service: "orders", MenuPath: menu.Url}

	first, err := bindDefaultMenuPermissions(context.Background(), store, binding)
	require.NoError(t, err)
	second, err := bindDefaultMenuPermissions(context.Background(), store, binding)
	require.NoError(t, err)

	require.Len(t, first, 2)
	require.Len(t, second, 2)
	require.Len(t, store.saved, 2, "重复绑定不得新增重复权限")
	require.Contains(t, store.saved, permissionBindingKey(role.Code, "orders", menu.Url+"/view", "view"))
	require.Contains(t, store.saved, permissionBindingKey(role.Code, "orders", menu.Url+"/search", "search"))
	require.NotContains(t, store.saved, permissionBindingKey(role.Code, "orders", menu.Url+"/remove", "remove"))
}

func TestBindDefaultMenuPermissionsRejectsBuiltInRole(t *testing.T) {
	role := smodels.NewBuiltInManageRoles()[1]
	menu := smodels.NewMenuModel()
	menu.Url = "/api/manage/orders/ordermanage"
	store := &manageRoleBindingStoreStub{role: role, menu: menu}

	_, err := bindDefaultMenuPermissions(context.Background(), store, ManageRoleMenuBinding{
		RoleCode: role.Code, Service: "orders", MenuPath: menu.Url,
	})

	require.Error(t, err)
	require.Equal(t, servertype.ErrorKindForbidden, servertype.ResolvePublicError(err).Kind)
}

type manageRoleBindingStoreStub struct {
	role  *smodels.ManageRoleModel
	menu  *smodels.MenuModel
	saved map[string]*smodels.ManageRolePermissionModel
}

func (s *manageRoleBindingStoreStub) FindRole(context.Context, string) (*smodels.ManageRoleModel, error) {
	return s.role, nil
}

func (s *manageRoleBindingStoreStub) FindMenu(context.Context, string) (*smodels.MenuModel, error) {
	return s.menu, nil
}

func (s *manageRoleBindingStoreStub) EnsurePermissions(_ context.Context, rows []*smodels.ManageRolePermissionModel) error {
	if s.saved == nil {
		s.saved = make(map[string]*smodels.ManageRolePermissionModel)
	}
	for _, row := range rows {
		key := permissionBindingKey(row.RoleCode, row.Service, row.Path, row.Command)
		if _, exists := s.saved[key]; !exists {
			s.saved[key] = row
		}
	}
	return nil
}

func permissionBindingKey(roleCode, service, path, command string) string {
	return roleCode + "\x00" + service + "\x00" + path + "\x00" + command
}

func TestBindMenuThroughRouterExecRetainsControllerOwner(t *testing.T) {
	role := smodels.NewManageRoleModel()
	role.Code = "ops.operator"
	role.Enabled = true
	role.Policy = servertype.ManageRolePolicyExplicit
	menu := smodels.NewMenuModel()
	menu.Url = "/api/manage/orders/ordermanage"
	for _, command := range []string{"view", "search"} {
		permission := smodels.NewPermissionsModel()
		permission.Name = command
		permission.Url = menu.Url + "/" + command
		menu.Permissions = append(menu.Permissions, permission)
	}
	store := &manageRoleBindingStoreStub{role: role, menu: menu}
	manager := NewManageRolePermissionManage()
	manager.bindingStore = store

	var bindRoute servertype.IRouter
	for _, r := range manager.Routers() {
		if r.RouterInfo().GetCommand() == "bindmenu" {
			bindRoute = r
			break
		}
	}
	require.NotNil(t, bindRoute)
	info := bindRoute.RouterInfo()
	info.Freeze("server")

	req := httptest.NewRequest(http.MethodPost, info.GetPath(), strings.NewReader(`{"roleCode":"ops.operator","service":"orders","path":"/api/manage/orders/ordermanage"}`))
	resp := info.Exec(router.NewRequest(&router.ServiceRouter{}, req))
	require.True(t, resp.GetSuccess(), "BindMenu via RouterInfo.Exec must keep controller owner: %v", resp.GetError())
	require.Len(t, store.saved, 2)
}
