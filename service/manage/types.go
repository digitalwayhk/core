package manage

import (
	"strings"

	"github.com/digitalwayhk/core/pkg/server/router"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/pkg/utils"
)

func RouterInfo(own interface{}) *st.RouterInfo {
	pack, tname := router.GetRouterPackAndTypeName(own)
	name := strings.ToLower(utils.GetTypeName(own))
	index := strings.Index(name, "[")
	if index > 0 {
		name = name[:index]
	}
	ioh := own.(st.IPackRouterHook)
	owner := unwrapManageOwner(ioh.GetInstance())
	if owner == nil {
		owner = ioh.GetInstance()
	}
	manageName := strings.ToLower(utils.GetTypeName(owner))
	opts := make([]router.RouterInfoOption, 0, 4)
	if svcName := resolveManageServiceName(owner); svcName != "" {
		opts = append(opts, router.WithServiceName(svcName))
	}
	opts = append(opts,
		router.WithPathResolver(func(info *st.RouterInfo) string {
			return "/api/manage/" + info.GetServiceName() + "/" + manageName + "/" + name
		}),
		router.WithAuth(true),
		router.WithPathType(st.ManageType),
	)
	return router.NewRouterInfoWithOptions(own, pack, tname, opts...)
}
