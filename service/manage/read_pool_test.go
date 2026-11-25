package manage_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/router"
	st "github.com/digitalwayhk/core/pkg/server/types"
	"github.com/digitalwayhk/core/service/manage"
	"github.com/digitalwayhk/core/service/manage/view"
	"github.com/stretchr/testify/require"
)

type readPoolViewOwner struct {
	*manage.ManageService[testItem]
	entered chan struct{}
	resume  chan struct{}
}

func (*readPoolViewOwner) Routers() []st.IRouter { return nil }

func (*readPoolViewOwner) GetLocaleTitle(locale string) string {
	if locale == "en-US" {
		return "Orders"
	}
	return "订单"
}

func (o *readPoolViewOwner) DoAfter(sender interface{}, req st.IRequest) (interface{}, error) {
	key, label := 202, "B"
	if req.GetTraceId() == "A" {
		close(o.entered)
		<-o.resume
		key, label = 101, "A"
	}
	sender.(*manage.View[testItem]).Model.ViewField("Name").ComBoxValue(key, label)
	return nil, nil
}

func readPoolRoute(operation st.IRouter, command string) *st.RouterInfo {
	info := &st.RouterInfo{
		Path: "/api/manage/fixture/orders/" + command, ServiceName: "fixture",
		Method: http.MethodPost, PathType: st.ManageType, PoolSize: 1,
	}
	info.SetInstance(operation)
	info.Freeze("fixture")
	return info
}

func readPoolRequest(info *st.RouterInfo, trace, locale, body string) *router.Request {
	r := httptest.NewRequest(http.MethodPost, info.GetPath(), strings.NewReader(body))
	r.Header.Set("X-Locale", locale)
	r.Header.Set("X-Trace-Id", trace)
	return router.NewRequest(&router.ServiceRouter{}, r)
}

func TestManageViewPoolIsolatesConcurrentRequests(t *testing.T) {
	for _, mode := range []struct {
		name, locale, title string
		warm                bool
	}{
		{"首次同语种", "zh-CN", "订单", false},
		{"首次异语种", "en-US", "Orders", false},
		{"复用同语种", "zh-CN", "订单", true},
		{"复用异语种", "en-US", "Orders", true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			o := &readPoolViewOwner{entered: make(chan struct{}), resume: make(chan struct{})}
			o.ManageService = manage.NewManageService[testItem](o)
			route := readPoolRoute(o.View, "view")
			first := route.New()
			if mode.warm {
				route.ExecDo(first, readPoolRequest(route, "warm", "en-US", ""))
				reused := route.New()
				require.Same(t, first, reused)
				first = reused
			}
			second := route.New()
			if first == second {
				t.Error("两个活跃借用返回同一个 View")
			}
			finished := make(chan st.IResponse, 1)
			go func() {
				finished <- route.ExecDo(first, readPoolRequest(route, "A", "zh-CN", ""))
			}()
			<-o.entered
			b := route.ExecDo(second, readPoolRequest(route, "B", mode.locale, ""))
			close(o.resume)
			a := <-finished

			for _, result := range []struct {
				res   st.IResponse
				title string
				items map[int]string
			}{{a, "订单", map[int]string{101: "A"}}, {b, mode.title, map[int]string{202: "B"}}} {
				require.True(t, result.res.GetSuccess(), result.res.GetMessage())
				model := result.res.GetData().(*view.ViewModel)
				require.Equal(t, result.title, model.Title)
				require.Equal(t, result.items, model.ViewField("Name").ComVtp.Items)
			}
		})
	}
}

func TestManageSearchPoolHasExclusiveBorrowers(t *testing.T) {
	o := &readPoolViewOwner{}
	o.ManageService = manage.NewManageService[testItem](o)
	route := readPoolRoute(o.Search, "search")
	first, second := route.New(), route.New()
	require.NotSame(t, first, second, "两个活跃借用必须拥有独立 Search")
	require.NotSame(t, o.Search, first, "注册 Search 仅作为工厂")
	require.Same(t, o, first.(*manage.Search[testItem]).GetInstance())
	require.Same(t, o, second.(*manage.Search[testItem]).GetInstance())
}
