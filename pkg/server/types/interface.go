package types

import (
	"net/http"
	"time"
)

// IRequest
type IRequest interface {
	GetTraceId() string
	GetUser() (string, string)                                                      //获取用户ID和name，获取设置在token中的userid和name，name可能为空
	GetClientIP() string                                                            //获取客户端IP
	NewID() uint                                                                    //生成新的ID
	Authorized() bool                                                               //该请求是否授权路由
	CallService(router IRouter, callback ...func(res IResponse)) (IResponse, error) //调用其它服务,当callback为空时，表示该请求是同步请求，否则是异步请求，当有1个callback，网络异常请求未完成不会回调，第2个callback是网络异常时的回调(已经尝试了重试方案依然异常时)
	CallTargetService(router IRouter, info *TargetInfo, callback ...func(res IResponse)) (IResponse, error)
	GetValue(key string) string                         //获取请求参数
	Bind(v interface{}) error                           //Json绑定传输数据
	GoZeroBind(v interface{}) error                     //GoZero方式绑定传输数据,用于支持GoZero的标签
	NewResponse(interface{}, error) IResponse           //创建一个响应
	GetPath() string                                    //获取当前请求路径
	GetClaims(key string) interface{}                   //获取用户自定义在token中的信息
	ServiceName() string                                //获取服务名称
	GetServerInfo() *TargetInfo                         //获取当前服务信息
	GetTargetServerInfo(serviceName string) *TargetInfo //获取目标服务信息
}

// IRequestKeyedServiceCaller 为需要按稳定业务 key 固定目标实例的跨服务调用提供加性契约。
// 普通 IRequest 实现无需实现；依赖分片正确性的业务必须显式检查该能力并 fail closed。
type IRequestKeyedServiceCaller interface {
	CallServiceWithKey(router IRouter, hashKey string, callback ...func(res IResponse)) (IResponse, error)
}
type IRequestHttp interface {
	GetHttpRequest() *http.Request //获取原生http请求
}

// IRequestSecretClaims 是受保护 Router 可选实现的服务端秘密 Claim 读取契约。
// 不将方法加入 IRequest，避免破坏既有消费方 mock 和自定义请求。
type IRequestSecretClaims interface {
	GetSecretClaim(key string) (string, bool)
}

// IRequestSecretClaimsSetter 仅供框架验证边界将已解密 Claim 注入当前请求。
type IRequestSecretClaimsSetter interface {
	SetSecretClaims(claims map[string]string)
}
type IRequestClear interface {
	ClearTraceId()
	SetPath(path string)
}

type INewResponse interface {
	NewResponse(data interface{}, err error) IResponse //创建一个响应
}

// IPreAuthErrorResponse 允许服务自定义前置认证、授权与限流中间件阶段的公开错误响应外壳。
// 未实现该接口的服务继续沿用 Core 默认 ErrorResponse，保持完全向后兼容。
type IPreAuthErrorResponse interface {
	NewPreAuthErrorResponse(err error) IResponse
}

// IResponse
type IResponse interface {
	GetSuccess() bool                                //是否成功
	GetMessage() string                              //获取消息
	GetData(instanceType ...interface{}) interface{} //获取数据,参数为实例类型，如果为空，则返回map[string]interface{}
	GetError() error                                 //获取错误
}
type ISetResponseData interface {
	SetCode(code int)                   //设置状态码
	SetTraceId(traceId string)          //设置追踪ID
	SetDuration(duration time.Duration) //设置持续时间
	SetHost(host string)                //设置主机
}

type ISetPublicError interface {
	SetPublicError(code int, message string)
}

// IWebSocket 客户端WebSocket接口
type IWebSocket interface {
	Send(event, channel string, data interface{})
	IsClosed() bool
}

type ITypeInfo interface {
	//返回类型的code和name
	GetInfo() (string, string)
}

type ITitle interface {
	GetTitle() string //获取标题
}

// ILocaleTitle 按展示语言返回标题，是 ITitle 的加性扩展。
// locale 由框架规范化为 zh-CN 或 en-US；返回值只用于展示，
// 不得影响 Name、Url、权限和路由。某语言无文案时返回空串，由调用方回退。
type ILocaleTitle interface {
	GetLocaleTitle(locale string) string
}

type IDescription interface {
	GetDescription() string //获取描述
}
