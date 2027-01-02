# 公共 API 兼容性表面

本文登记 `github.com/digitalwayhk/core` 对下游服务承诺维护的兼容表面。它描述边界和证据，不复制配置字段清单。配置字段的唯一权威来源是 [CONFIG_RUNTIME_CAPABILITY_MATRIX.md](CONFIG_RUNTIME_CAPABILITY_MATRIX.md)。

## 兼容级别

| 级别 | 含义 | 变更规则 |
| --- | --- | --- |
| Stable | 已被框架示例或下游服务采用 | 允许加性变更；删除、改签名或改语义必须经过任务 15 发布治理 |
| Deprecated | 为源码兼容保留，已有替代入口 | 保留至废弃登记指定的最早删除版本，并提供迁移测试 |
| Experimental | 尚未形成稳定承诺 | 变更必须写入 changelog，不能静默进入 Stable |
| Internal | 框架实现细节或测试 hook | 不纳入下游兼容承诺，外部项目不应引用 |

## Go API

新增可选 `types.ITokenUIDMutator.SetTokenUID(string) error`，由 `safe.Claims` 实现。
普通用户显式设置后 JWT `uid` 可用于展示，保留字段 `auth_identity_uid` 维持认证身份。
未设置时格式不变，旧令牌仍可验证；刷新/撤销/请求用户身份和秘密 Claim 使用原始 UID。
所有验证端必须先升级，再启用新格式签发；详见 [展示 UID 升级边界](archive/TOKEN_DISPLAY_UID_2026-11-04.md)。

| 包或入口 | 级别 | Owner | 消费场景 | 当前证据 |
| --- | --- | --- | --- | --- |
| `pkg/server/types.IRouter`、`IRequest`、`IResponse`、`RouterInfo` | Stable | server/router | public/private/manage 路由、服务间调用 | `pkg/server/types/router.go`、`interface.go`、examples |
| `pkg/server/config.ServerConfig` 及项目自有子配置 | Stable（按能力矩阵） | server/config | 服务配置、默认化和启动校验 | 任务 14 配置矩阵与 `config-contract` |
| `pkg/server/event` 的 EventBus、EventStream 与 Bridge 入口 | Stable（按能力矩阵） | server/event | 进程内事件与受支持 MQ 事件流 | event 单元测试与任务 14 生命周期测试 |
| `mq.PublishOptions.OrderingKey`、`OrderedReliableMQProvider`、`MQManager.RequireOrderedReliable` | Stable（加性） | server/mq | 按 key 有序可靠投递的可选契约；未声明 requirement 时零值兼容 | `pkg/server/mq` unit/conformance；Redis 需 `CORE_TEST_REDIS_ADDR` |
| `event.MQBridge` 透传 IdempotencyKey/OrderingKey、`EnsureOrderedReliable` | Stable（加性） | server/event | Envelope → provider 元数据；Require 后门禁空 ShardKey | mqbridge 与 ordered-reliable require 测试 |
| `ServiceEventBridge`/`ServiceContext.RequireOrderedReliableByShardKey`、`OutboxStore` earliest-first 与可选 `OutboxStoreSkipBlocked`、可选 `OutboxBatchMarker` | Stable（加性） | server/event、router | 启动 fail-closed、Outbox 同 key barrier、hot-key 可选跳过；批量确认未实现时逐条 `MarkPublished` | outbox barrier / batch mark / require 测试 |
| `OutboxOptions.KeyConcurrency`、`ServiceContext.UseOutboxWithOptions`、`Subscription.KeyConcurrency` | Stable（加性） | server/event、router | 默认未启用 SharedKeys 时零值/1 保持串行；显式 `>1` 启用实例内同 key 串行、不同 key 并行；同 subject 配置冲突或 provider 不支持时 fail closed | event/router keyed concurrency + race |
| `OutboxRuntimeOptions.BatchSize` | Stable（加性） | server/router | 服务组合根显式设置每次扫描上限；非正值沿用底层100，保持默认、同key顺序、失败屏障及批量确认语义 | `TestServiceContextOutboxBatchLimit` + Outbox/race；07的512试验未通过，示例维持默认100 |
| `types.ITransactionDB`、`message.Run` / `ConsumeInboxWith` / `ConfirmPublishedWith` | Experimental（加性） | persistence/types、database/oltp、persistence/message | 不增加 `IDataAction` 必选方法，不改变 `GetRunDB`；显式当前 SQL 事务，应用提供记录及字段，不自动建表/推断业务状态；批量确认仅支持不可变事件行 | message SQLite/MySQL 事务、并发幂等、业务行复用及 outbox 回滚测试 |
| `persistence/types.SearchItem.Context` | 加性 | persistence/types、database/oltp | 可选MySQL/SQLite查询执行上下文，覆盖COUNT、免COUNT读取和统计；nil保持旧行为，JSON忽略；不增加`IDataAction`必选方法，不承诺其他适配器或初始建连可中断 | `TestSQLQueryContext`、07真实MySQL锁等待取消、关闭池恢复及分页/确认回归 |
| `mq.ReliableSubscribeOptions.KeyConcurrency`、`KeyedReliableMQProvider`、`VerifyKeyedReliableConcurrency` | Stable（加性） | server/mq | provider 必须显式声明能力；SharedKeys=false 时 Redis 保持单 owner，在 owner 内按 OrderingKey 调度 | provider-neutral + 真 Redis conformance |
| `event.Subscription.BrokerOnly`、`BrokerOnlyReliableExternalSubscriber`、`MQBridge.EnsureBrokerOnlyReliable(ctx, stream)`、`ErrBrokerOnlyReliableUnsupported` | Stable（v1.6.0加性） | server/event | 显式仅外部可靠入站；零值保留旧路径，可靠/有效Subject/逻辑组/同Stream能力校验失败不降级；不新增Provider必选方法或业务来源字段 | 默认兼容、混合handler/类型/组过滤、真实Redis/ServiceContext/独立进程恢复与race；[接入与验收](archive/EVENT_BROKER_ONLY_DELIVERY_2026-10-26.md) |
| `event.Subscription.SharedKeys/Prefetch`、`ReliableSubscribeOptions.SharedKeys`、`SharedKeyReliableMQProvider`、`MQManager.RequireSharedKeyReliable`、`MQBridge.EnsureSharedKeyReliable` | Stable（v1.4.4 加性） | server/event、mq | 显式跨实例分键；N=每实例并发、W=组级预取；作用域 subject/group/key；旧零值行为保留；共享模式持久冻结，不支持在线 Provider 切换或原地回退 | 真 Redis 双进程、崩溃/断网/旧 ACK fence、例10三进程与 race；[升级边界](archive/SHARED_KEY_RELIABLE_CONSUMPTION_2026-10-20.md) |
| `ownership.Credential/Manifest/Runtime/FenceTransaction`、`event.OwnedSubscription`、`OwnedReliableMQProvider`、`ServiceContext.SubscribeOwnedEvents`、`IRequestOwnedServiceCaller`、`IWebSocketOwnedReference` | Stable（v1.4.6加性，显式启用） | server/event、mq、router、ownership、melody | 跨主题持续scope/key、有界批次、SQL fence、Ready精确调用、现有WS引用恢复；原组和零值保留，不支持者拒绝 | 真实独立PID/Redis/MySQL/mTLS/WS及race；[边界和迁移](SCOPED_EVENT_OWNERSHIP_GUIDE.md) |
| `mq.VerifySharedKeyReliableDistribution` | Stable（测试辅助） | server/mq | 双连接通用 conformance；不能替代独立 PID 与真实故障验收 | Redis helper + event 双进程测试分别登记 |
| `mq.LifecyclePolicy`、`LifecycleMQProvider`、`MQManager.RequireMessageLifecycle`、`ServiceContext.RequireMessageLifecycle` | Stable（加性） | server/mq、router | 应用声明必需组、发布确认、保留、重试/DLQ、容量和有界回收；Provider 能力不足或状态不确定时 fail closed | 共享 lifecycle conformance + Redis/NATS 真 Broker 测试 |
| `mq.LifecyclePolicy.NoRequiredGroups`、`LifecycleCapabilities.NoRequiredGroups` | Stable（加性） | server/mq | 显式纯保留主题；正数保留期、零重试、禁止组订阅；零值保持旧策略指纹和空组拒绝语义 | 无组单元/共享 conformance、Redis/NATS 真 Broker 验证；边界见 MQ_MESSAGE_LIFECYCLE_GUIDE |
| `mq.VerifyMessageLifecycleConformance` | Stable（测试辅助） | server/mq | 自定义 Provider 在隔离 Subject 上验证失败 pending、离线组、多组完成与物理回收 | Redis/NATS 共用同一 conformance runner |
| `pkg/server/router.DefaultRouterInfo`、`NewRouterInfo` | Stable | server/router | 普通服务路由元数据 | `pkg/server/router/servicerouter.go`、`use-digitalway-core` skill |
| `ServiceContext.CallServiceUseApiWithPreSendReselect` | Stable（加性，显式启用） | server/router | 只读调用在业务发送前最多改选一个不同物理端点，沿用调用上下文和同一发现快照。健康一次预检、一次发送，发送开始后的错误不改投 | 定向用例、真实双 gRPC 接收端 race 及[消费方兼容性矩阵](CONSUMER_COMPATIBILITY_MATRIX.md#v1170-候选redis-legacy-就绪与只读预检改选) |
| `ServiceContext.PrepareGRPCDrain`、`cluster.MembershipManager.WithdrawOwnedRedisDiscovery`、`cluster.WithLegacyRedisMembership`、`cluster.RedisProvider.WithdrawOwnedDiscovery`、`cluster.LegacyMachineIDLease.WithdrawDiscovery` / `AppliesTo` | Stable（加性，显式启用） | server/router、cluster、transport/grpc | 仅面向运行中的 Redis stable 或 legacy `AutoMachineID` 与标准 gRPC listener；先设 `NOT_SERVING` 并停心跳定向摘除发现（保留槽位/owner），等待 `handoff` 后再排空已受理 RPC，支持原 `handoff` 重试，不主动退出进程 | `cluster`/`transport/grpc`/`router` `-race` 预排空测试及[消费方兼容性矩阵](CONSUMER_COMPATIBILITY_MATRIX.md#v1171grpc-预排空pre-drain) |
| `router.WithInternalCallers`、`RouterInfo.GetInternalCallers`、可信调用方上下文读取契约 | Stable security | server/router | 受限内部 Public 的冻结白名单与执行前授权 | RouterInfo 冻结、同进程、gRPC mTLS 身份和示例 06 测试 |
| `types.IRequestKeyedServiceCaller`、`Request.CallServiceWithKey`、`ServiceContext.CallServiceWithKey`、`ServiceContext.OwnsServiceKey`、`ServiceResolver.ResolveWithKey` | Stable（加性） | server/router、cluster | 按市场/租户稳定 key 将同步调用固定到同一健康实例，并让服务 owner gate 复用同一成员快照；普通 `CallService` 继续轮询 | rendezvous hash 顺序独立/最小迁移、local bypass 防回归、Resolver 与 ServiceContext 定向/race 测试 |
| `types.ICrossNodeSubscriptionIndex`、`cluster.CrossNodeNoticeBroker.PeerSubscribedHashes` | Stable（加性） | server/types、cluster | 跨节点 WebSocket notice 合并本地与对等节点订阅 hash；未实现可选接口的自定义 forwarder 保持原本仅按本地 hash 转发的兼容语义 | remote-only subscription notice、types/cluster race 测试 |
| `Subscription.Broadcast`、`ServiceEventBridgeOptions.InstanceSubscriberID` | Stable（加性） | server/event、router | 可靠、幂等的低频控制事件可按稳定副本端点广播；默认 false 继续使用逻辑服务共享组 | broadcast 组身份、缺失稳定身份与非可靠订阅 fail-closed 测试 |
| `pkg/server/router.NewServiceContext`、`NewServiceContextWithConfig` | Stable | server/router | 文件配置启动、程序化启动 | 任务 14 生产构造器与生命周期测试 |
| `pkg/server/types.ServerOption`、`IService` 和服务生命周期接口 | Stable | server/run | 服务注册、CORS、WebSocket、Start/Stop | `pkg/server/types/server.go`、run 生命周期测试 |
| `types.IInitializeService.Initialize() error` | Stable（v1.4 加性） | server/run | 标准 WebServer 配置校验后、监听器构造前同步调用；失败反向回滚 Stop 与托管资源。旧 IService 不增加必选方法，旧 Start 保持异步；已有同签名方法须核对升级行为 | `service_initialization_test.go` 的顺序/错误/panic/托管资源回滚，07 受控延迟首单与 WebSocket 回归 |
| `pkg/persistence/entity.Model`、`BaseModel`、`ModelList` | Stable | persistence | SQLite/MySQL/Badger 模型与查询 | persistence 单元/外部集成测试、`examples/01-simple-shop` |
| `pkg/persistence/types` 的模型与数据库接口 | Stable | persistence | entity、ModelList 和数据库实现扩展 | persistence 编译与契约测试 |
| `oltp.NewFixedSqlite` | Stable（v1.3 加性） | persistence、server/manageauth | 为进程级控制面固定 SQLite 库名，不再接受模型 `IDBName` 改写路由 | OLTP、controlplane startup 测试 |
| `types.SearchItem.SkipCount` | Stable（加性） | persistence | 无需完整总数的有界业务查询跳过 COUNT 往返；零值保持原 Load/Total 语义 | `pkg/persistence/database/oltp` 单查询回归测试 |
| `service/manage.ManageService`、标准 CRUD、hook、`Operation` | Stable | service/manage | 管理后台 CRUD 与自定义操作 | `service/manage/crud_test.go`、`examples/01-simple-shop` |
| `service/manage/view` 的 ViewModel、FieldModel 与查询视图类型 | Stable | service/manage | Manage 元数据与管理前端契约 | Manage view/CRUD 测试与 apidiff 基线 |
| `types.SearchItem.ValidateWhere`、`ValidateSort`、`types.WhereItem.Validate` | Stable security（v1.18.0 加性） | persistence/types、service/manage | 条件与排序标识符/符号/括号白名单校验，Manage Search 前置复用 | `searchitem_security_test.go`、`write_pool_isolation_test.go` |
| `service/manage` 标准路由与 `Operation[T]` 的 `Clean()` | Stable（v1.18.0 加性） | service/manage、server/types | 请求池归还时释放请求级模型、旧记录、查询条件与视图引用，保留已绑定控制器原型 | `write_pool_isolation_test.go`、`router_execution_pool_test.go`、`apidiff` |
| `service/manage.IManageTargetResolver[T]`（`ResolveManageTarget(sender, model, req) (*T, error)`） | Stable（v1.18.11 加性） | service/manage | 分片或按业务键寻址的 Manage 控制器在 `Edit.Validation`/`Remove.Validation`/`Submit.Do` 接管旧记录定位，替代默认按本地自增 `id` 跨分片查库 | `service/manage/hooks.go`、`target_resolver_and_truncation_test.go` |
| `pkg/persistence/types.DefaultMaxPageSize`、`SearchItem.{Truncated, TruncatedMessage}`、`service/manage/view.TableData.{Truncated, TruncatedMessage}` | Stable（v1.18.11 加性） | persistence/types、database/oltp、service/manage | 统一单次分页上限 `5000` 与截断元数据透传；非截断 JSON 省略两字段、字节不变 | `searchitem.go`、`gorm_update_test.go`、`target_resolver_and_truncation_test.go`、`json_contract_test.go` |
| `types.ManageRoleRef`、`ManagePrincipalRequest`、`ManagePrincipal`、`IManageRoleProvider` | Stable（v1.3 加性） | server/types、router | Core 默认映射可信 Manage 主体；外部 IAM 可覆盖 Provider，且只返回角色、不返回权限 | token/callback/refresh/TestToken 测试、`examples/09-admin-manage-rbac` |
| `types.ManageAuthorizationRequest`、`IManageAuthorizer`、`RouterInfo.GetCommand` | Stable（v1.3 加性） | server/types、manageauth | Router 前按目标 `service + path + command` 鉴权；标准与自定义命令共用 | manageauth、REST 与 09 HTTP 测试 |
| `smodels.ManageRoleModel`、`ManageRolePermissionModel`、`ManagePrincipalModel`、`ManagePrincipalRoleModel` | Stable（v1.3 加性） | server/smodels | Core 角色、精确权限、管理员主体及主体角色关系；Code/RoleCode 为稳定键；首位主体与引导角色关系受保护 | smodels、系统 Manage 页面测试 |
| `config.ManageStoreConfig` | Stable（v1.3 加性） | server/config、server/run | `server.json` 选择唯一控制面 SQLite/MySQL；新配置默认 `core_manage`，旧缺字段配置兼容 `models`；WebServer 在监听前初始化七类表并验证首管理员唯一索引 | config-contract、controlplane_store、09 HTTP 测试 |
| Cluster、Transport、MQ 的已登记 factory/provider 入口 | Stable（按能力矩阵） | server runtime | 可插拔基础设施组装 | 任务 14 config-contract 与六包 race |
| gRPC Client、Server 与标准 health 入口 | Stable（按能力矩阵） | server/transport | 默认内部同步调用、独立 ServiceContext 生命周期 | gRPC lifecycle/security/resolver 测试与示例 06 三进程测试 |
| `ManageService.Req`、`SetReq`、`IRequestSet` | Deprecated | service/manage | 旧代码读取共享请求状态 | `service/manage/manageservice.go`、请求隔离回归测试 |
| 进程级 `SetCrossNodeForwarder`、`GetCrossNodeForwarder` | Deprecated | server/types | 旧单服务跨节点转发 | `pkg/server/types/crossnode.go`；替代为 service-scoped API |
| `router.TestResult` 变量 | Deprecated | server/router | 旧 OpenAPI 测试结果注入 | `SetTestResult/GetTestResult` 为并发安全替代入口 |
| `types.RouterStats`、`ServiceContext.GetAllRouterStats` 族 | Deprecated | server/router | 旧内存路由统计；生产 `enableStats=false` | Runtime API + Prometheus；见 DEPRECATION_REGISTER |
| `POST /api/servermanage/runtimetopology`、`runtimeservice` | Experimental → 趋向 Stable | server/api/public、server/runtime | Admin 多服务运行与请求聚合 | 规格与 runtime 包测试；ServerManageAuth |
| `pkg/utils` 导出辅助函数 | Experimental | utils | examples 和框架内部通用辅助 | 尚未完成逐符号稳定性登记；不得由包级存在推导全部 Stable |
| `pkg/server/transport/grpc/proto` 生成类型 | Experimental | server/transport | 内部 gRPC payload | 不纳入 apidiff；生成器与 wire 版本由后续发布/CI 任务锁定 |
| 未导出符号、测试 helper、`internal/compat` | Internal | 对应包 | 实现与门禁 | 不允许下游直接依赖 |

## HTTP 与响应

| 表面 | 级别 | 契约 | 证据 |
| --- | --- | --- | --- |
| 普通 public/private 路由 | Stable | `/api/{service}/{router}`；private 要求认证 | `router.DefaultRouterInfo`、`examples/01-simple-shop` 集成测试 |
| 受限内部 Public | Stable security | 普通 HTTP 不具备内部身份；同进程信任 Source ServiceContext；远程要求已验证客户端 SAN 等于 `SourceService`；拒绝早于 Parse | internal caller、gRPC identity、示例 06 集成测试；受保护的内部 OpenAPI `x-internal-callers` |
| Manage CRUD | Stable | `/api/manage/{service}/{manage}/{operation}`；重复记录→409，缺少 Edit ID→400，Edit/Remove 不存在→404，默认按 ID 定位命中多条（跨分片 ID 碰撞）→409（40900 / record target is ambiguous），统一安全文案 | `service/manage.RouterInfo`、CRUD 测试 |
| Manage RoleCode RBAC | Stable（v1.3 加性） | 标准 WebServer 自动绑定 Core 默认主体 Provider 与 Authorizer；Access Token 只携带 RoleCode，所有 Manage command 在 Router 前精确鉴权；拒绝为 403 / `40300` / `permission denied`。外部 IAM 可显式覆盖 Provider；旧无角色 Token 需重新登录 | `pkg/server/manageauth`、REST 与 `examples/09-admin-manage-rbac/http_test.go` |
| ServerManage | Stable | `/api/servermanage/{router}`，注册时按服务重写 | server API 与 `TestToken` 文档 |
| Runtime 运行图 API | Experimental | `POST /api/servermanage/runtimetopology`、`POST /api/servermanage/runtimeservice`；窗口 `15s|5m|1h`；指标 `null+state` 不得伪装为零 | runtime 包与 public 路由测试；浏览器不直连 Prometheus |
| 路由元数据 | Stable | method、path、pathType、auth、service | `internal/compat/testdata/routes.golden.json` |
| OpenAPI 结构 | Stable baseline | paths、method、schema、security；Host、端口和运行时 example 不属于契约 | `internal/compat/testdata/openapi.golden.json` |
| OpenAPI HTTP 入口 | Stable security | `/api/openapi` 匿名且过滤内部专用 Public；`/api/internal/openapi` 使用 ServerManageAuth，可用 `service` 筛选并禁止缓存 | run/public/rest 定向测试 |
| 默认成功/失败 JSON | Stable baseline | `traceid/errorCode/errorMessage/success/duration/data/host/showType` | `pkg/server/router.Response`；15.2 改造前不得改字段名或含义 |
| 自定义 `INewResponse` | Stable | 响应实例与 JSON 由服务拥有，框架只依赖 `IResponse` | `pkg/server/router.Request.NewResponse` |
| 类型化公共错误 | Stable | `ErrorKind` 决定 HTTP 状态、默认公共码与安全消息；嵌套 PublicError 的 Kind/Code/HTTPStatus/Message 完整透传；`payload_too_large` 固定为 HTTP 413 / `41300`；支持 `%w`、`errors.Join` 和 `errors.Is/As` | `pkg/server/types/publicerror.go`、REST 表驱动测试 |
| 历史 `TypeError` 阶段码 | Stable compatibility | `NewTypeError` 签名和内部 600/700/800 字段保留，但不覆盖公开 Code；未分类 parse/validation→400，do/panic/未知→500；只有显式 Business PublicError→422 | `pkg/server/types/typeerror.go`、兼容测试 |
| 未分类普通错误 | Stable security | 固定返回 HTTP 500、`50000` 和 `internal server error`，不得按错误文字猜状态 | `pkg/server/trans/rest/error.go`、安全测试 |
| OLTP 写入错误 | Stable security | GORM/MySQL/SQLite 唯一约束→409 / `40900` / `record already exists`；未知错误→500；均保留 cause 且响应不公开驱动原文 | `pkg/persistence/database/oltp/error.go`、adapter/REST 回归测试 |
| Casdoor 配置与回调 | Stable | `/api/casdoor?type=auth|manage&service=<name>` 返回目标服务对应域配置；回调路径为 `/api/casdoor/callback` 并保留可选 `service`；旧 `/api/callback` 已删除 | `pkg/server/api/public/casdoor.go`、`casdoorcallback.go`、真实集成测试 |
| Token 刷新 | Stable security | `/api/refresh?service=<name>` 只接受目标服务的框架 Refresh Token；Auth/Manage 密钥、用途和撤销域严格隔离 | `pkg/server/api/public/refresh.go`、认证生命周期测试 |
| Casdoor Webhook | Stable security | `/api/casdoor/webhook?type=auth|manage`；独立 Bearer Secret、64KiB 上限、域绑定、幂等控制事件 | `pkg/server/api/public/casdoorwebhook.go`、authstate 测试 |

`run.GetOpenApi` 输出匿名外部视图：普通 Public 与 Private，不含受限内部 Public。`run.GetInternalOpenApi` 和兼容性 golden 输出内部视图：包含受限内部 Public 及 `x-internal-callers`。两者都只覆盖业务 Public/Private；Manage 与 ServerManage 由路由元数据、Manage CRUD 和 server API 测试保护。

默认 `router.Response` 在 HTTP 边界通过 `ISetPublicError` 写入稳定公共码和安全消息，响应字段名保持不变。服务自定义 `INewResponse` 仍由服务拥有；若希望框架写入标准安全错误，应同时实现 `ISetPublicError`，否则其序列化与脱敏责任由该服务承担。

## 配置

Redis连接池隔离新增 `mq.NewRedisStreamProviderWithConfig(config.RedisStreamMQConfig)`，旧三参构造器保留；零预算采用有限command8/blocking16。字段闭集在配置矩阵维护。Connect校验实际预算；Close幂等且终态，重启需新Provider；同consumer重复登记明确拒绝。消息/group/PEL/ACK与跨窗口调度不变，无需清历史；取消不保证已发socket读取立即返回，Close仍等待真实handler退出。详见[升级与验证](archive/REDIS_STREAM_POOL_ISOLATION_2026-10-20.md)。

- 项目自有 Server/Auth、Cluster、Transport、MQ 字段、默认值、owner、支持状态和运行时证据仅维护在 `docs/codex/CONFIG_RUNTIME_CAPABILITY_MATRIX.md`。
- `supported` 值属于兼容表面；`rejected` 值只承诺在启动前返回可操作错误；`upstream` 字段遵循 go-zero 对应版本的契约。
- `Cluster.Mode=off` 和 `MQ.Mode=off` 的旧字段保留规则属于迁移兼容，不代表关闭字段已获得运行时支持。
- 配置 struct 或 tag 变化必须同时通过 `./scripts/test.sh config-contract`，不能在本文复制另一份字段表规避闭集门禁。

## 已批准的破坏性删除

自定义内部 Socket 的 Go API、配置、flag、payload 字段和实现包，以及为 gRPC 端点选择与安全关闭而调整的 TransportSelector、CrossNodeSender、GetServers、MembershipManager 生命周期签名，已按 `socket-to-grpc-v1` 批准直接变更。Logto、静态 ServiceAttach/Observe 体系和顶层遗留配置按 `logto-legacy-service-config-removal-v1` 批准删除。两组变更都不进入长期 Deprecated 状态，只能作为 MAJOR 发布；公共 API 基线必须与迁移文档、`BREAKING_CHANGE_APPROVAL.md` 和消费方 smoke 一起审查。WebSocket 与 Unix socket 不在删除范围。

## 数据与生命周期

| 表面 | 级别 | 兼容要求 | 证据 |
| --- | --- | --- | --- |
| `Model.NewModel` 初始化 | Stable | 嵌入模型必须可由 `ModelList.NewItem` 初始化 | entity/manage 测试与 skill |
| `BaseModel.Code/GetHash` | Stable | Code/hash 语义不能无迁移改变 | persistence/manage 兼容测试 |
| Manage hook 顺序与 stop 语义 | Stable | Before/After、stop/result/error 顺序保持 | `service/manage/crud_test.go` |
| ServiceContext 运行资源关闭 | Stable | owner 有界关闭、重复关闭幂等、关闭后不承诺复用 | 任务 12/14 生命周期与 race 测试 |
| Provider 注册扩展点 | Stable（已登记部分） | 注册、注销、并发与关闭语义保持 | cluster/transport/mq factory 测试 |
| MQ lifecycle manifest | Stable（加性） | 未声明时不启动回收；声明后策略在进程内冻结，observe/enforce 切换通过重启；旧配置升级不静默删除消息 | `pkg/server/mq` lifecycle/controller/真 Broker 测试与 `MQ_MESSAGE_LIFECYCLE_GUIDE.md` |
| Casdoor 认证身份 | Stable security | Access/Refresh 携带 `auth_provider`、`provider_subject`、`auth_generation`；旧世代和 blocked 身份拒绝访问 | `pkg/server/safe/tokenissuer.go`、`pkg/server/authstate` |
| 认证服务 Hook | Stable | `IAuthHookProvider` 在签名前运行；`IAuthRequestHookProvider` 在已验签、Router 前运行；`ICasdoorEventHookProvider` 在撤销事实提交后异步重试；`IHMACAuthProvider` 仅在 Auth 用户域无 Bearer 时可选运行。未实现第四接口时继续只认框架 Access Token；`GetHMACAuthRuntime`/`InvokePreparedHMACAuth` 在服务终止或未实现 Provider 时 fail closed | `pkg/server/types/auth.go`、`pkg/server/router/servicecontext.go`、REST/WebSocket 认证 Hook 测试 |
| Manage 角色与权限生命周期 | Stable（标准 WebServer 自 v1.3 默认启用） | `manage_roles` 仅出现在 Manage Access Token；TestToken 固定 system_admin 且不调 Provider，并以仅存在于 Refresh Token 的已签名内部标记保持刷新语义；启用 RBAC 后，普通无 Provider 的旧 Manage Refresh Token 必须重新登录。Casdoor callback/refresh 调 Provider。角色关系变更需新 token，权限明细变更下一请求生效；鉴权顺序为撤销权威→RBAC→业务请求 Hook | safe/public/rest/manageauth/09 测试 |

## Casdoor 迁移与运行约束

- Auth 与 Manage 必须配置不同的 Casdoor Client、Access Secret、Refresh Secret 和 Webhook Secret；升级后需要轮换四个 Token Secret，并要求全部用户和管理员重新登录。
- 单节点默认使用 Badger 撤销权威。`AuthRevocation.Mode=shared` 时 Redis 是共享事实源，并且服务必须配置 MQ `event-stream` 供 EventBridge 可靠传播控制事件；Redis 或控制通道故障时 Private、Manage、Callback、Refresh 和新 WebSocket fail closed，Public REST 不受影响。
- Webhook Secret 不得复用 Client/Token Secret，只能通过 HTTPS 传输；日志不得记录 Authorization Header、Token、Secret、Claims 或原始 Payload。
- Hook 只有 `types.PublicError` 的安全消息可以返回调用方；普通错误、panic 和超时统一脱敏为 `internal server error`。
- `AuthenticateHMAC` 位于身份建立前，不沿用 `OnAuthRequest` 的消息透出规则：凭证拒绝统一为 401，依赖不可用、限流与内部错误只返回固定脱敏契约。
- `safe.ValidateHMACAuthClaims` 是消费方构造 `HMACAuthResult` 前的稳定保留键预检查入口，与 Core 最终身份构造使用同一规则。
- 实现 `IHMACAuthProvider` 的服务会在 OpenAPI Private 操作上增加 Bearer OR HMAC 要求与 `x-core-hmac-auth`，并在文档顶层增加 `x-core-websocket-hmac-logon`；未实现时文档保持 Bearer-only。

## MySQL显式驱动插值

`oltp.Config.InterpolateParams bool` 为加性字段，零值false保持旧驱动协议。`MysqlDSN`、`SetMysqlDSN`及内部两条DSN路径透传；非法布尔配置报错，建池在插值启用时仅支持默认/显式utf8mb4，其他字符集连接前拒绝。不同协议的共享池隔离，GORM PrepareStmt仍false。07示例与原生对照显式启用，完整 `SHOP_ORDER_REMOTE_MYSQL_DSN` 未带此参数时保留false；现有解析器识别出的DSN格式/参数错误在启动组合根拒绝且不输出原DSN。该入口沿用Config字段映射，不是任意驱动参数的DSN直通；未知参数仍未接线。既有SQL事务、写入不重放和错误契约保持。

## MySQL共享池身份隔离

同地址/最终数据库下，不同认证或驱动语义现在建立独立连接池，错误凭据不再借用首个账号的已认证池。同配置仍复用；池容量和日志参数仍由首次拥有者决定。`GetSyncPoolKey` 与连接管理器键均为进程内不透明身份，不能依赖旧 `host:port/db` 完整字符串、跨进程比较或持久保存。新键使用随机进程密钥生成认证摘要，不暴露密码或固定的可离线猜解摘要。模型、HTTP及数据库事实不变。

## 写路径观测加性字段

写路径观测加性字段：`BatchCommitMetrics.TotalQueueWaitDuration`、`WriteAdmissionMetrics.Attempts/TotalDuration`；既有字段、写入返回值、准入和确认语义保持。Runtime白名单新增固定的本地阶段、SQL池及Outbox阶段累计指标；无业务ID标签，未采集字段不伪装为0。阶段计数与耗时仅供观测，不作为写重试、ACK或业务状态依据。

## Badger v4.9.6 存储适配

Core后端由v3.2103.5适配至v4.9.6，外部存储接口及配置默认值保持；Badger对象仍为内部实现，不新增面向业务的原生DB/Txn接口。固定版本的普通/加密人工夹具已验证物理副本直接打开、Backup/Load及升级后新增事实经备份回退，见[验证记录](archive/BADGER_QUEUE_REPRO_2026-10-19.md)。此结果不扩大为任意旧目录和未来版本的双向兼容保证。

公开方法签名保持不代表底层错误身份保持：直接比较 `badger/v3.ErrKeyNotFound` 等 sentinel 的消费方须调整到 v4 并回归。Go 官方 apidiff 不覆盖此运行时行为；存量卷、错误比较及完整升级检查见[从 v1.3.0 升级](UPGRADE_FROM_V1_3.md)。

迁移说明：停准入并停止旧写入进程，保留完整原件，在副本验证值、版本、TTL、删除和重开后再切换。pending及authstate保持fail策略；禁止清库、truncate或把它们当可重建缓存。新版本接单后回退必须保全新增事实，停写后从新版本Backup并在新目录验证Load；不能直接切回旧快照，也不能未经验证让v3打开v4已写目录。Core不执行自动清库或备份还原。

## 快照规则

- 路由和 OpenAPI 快照由生产 `RouterInfo`、`ServiceRouter` 和 `run.GetInternalOpenApi` 生成；外部与内部视图共同委托 `pkg/server/internal/openapidoc`，不维护第二套生成器。
- 普通测试只读 golden，缺失或漂移立即失败；仅显式设置 `UPDATE_GOLDEN=1` 才会更新测试基线。
- 更新 golden 必须与对应公共变化、迁移说明和外部审查放在同一小节提交中。
- 规范化仅删除 Host、端口、trace ID、duration 等运行时噪声；method、path、auth/security、请求/响应 schema 变化必须保留为 diff。

## 导出 Go API 门禁

- `api/public-packages.txt` 是当前受保护公共包的唯一清单；`api/public-api.txt` 记录工具版本和包到基线文件的确定映射。
- `api/public-api/*.apidiff` 由 Go 官方维护的 `golang.org/x/exp/cmd/apidiff` 生成，版本固定在独立 `tools/go.mod`，不进入根运行时依赖。
- `scripts/check-public-api.sh` 只读比较当前工作树：兼容新增会报告但允许通过；删除导出符号、改变签名、收紧接口等不兼容变化返回非零。
- `scripts/update-public-api.sh` 是唯一更新入口。普通测试不会覆盖基线；更新必须与 changelog、迁移说明和审查一起提交。
- `apidiff` 保护编译期 Go API 兼容性，但官方文档明确它是近似判断，不能发现行为变化。HTTP/JSON/路由由 `api-compat` 保护，配置由 `config-contract` 保护，生命周期和安全仍需对应行为测试。

## 验证

```bash
./scripts/test.sh api-compat
./scripts/test.sh public-api
./scripts/test.sh config-contract
```

废弃窗口与消费方精确版本分别见当前废弃登记和消费方矩阵。上述门禁已由仓库脚本执行；它们不替代本候选的消费方 smoke、持久数据迁移或正式发布验收。

## 稳定实例身份与注册恢复候选

加性入口：`config.IDGeneratorConfig`、`ClusterConfig.IdentityMode/InstanceID/IdentityFile`、`cluster.OwnedRegistry`、`RegistrationOwner`、`ServiceContext.CheckServiceAdmission()` 和 `GET /api/ready`。stable 需显式启用，legacy 为兼容默认；旧 DiscoveryProvider 接口签名不变，未实现 OwnedRegistry 的 Provider 不支持 stable。低层 `pkg/server/identity` 作为候选工具/框架组合入口，暂按 Experimental 管理；消费方优先使用正式配置与 ServiceContext。

stable 模式下 ServiceInstanceID 跨重启稳定，BootID/BootEpoch 仅为新增诊断字段；历史业务数据不回填。NewID 维持 uint 签名，以 panic 拒绝无保护编号；临时未就绪可恢复，永久错误触发停止。无服务上下文的 InitRequest.NewID 不再使用包级备用生成器，元数据枚举不得依赖其生成真实业务主键。旧 legacy 编号布局及普通注册路径保持；legacy 接口不能操作带 stable owner 的节点。

`/api/health` 保持存活语义；`/api/ready` 只检查本进程自身服务，未就绪为安全 HTTP 503，不输出内部身份或连接信息。完整迁移和证据边界见 [稳定实例身份指南](STABLE_INSTANCE_IDENTITY_GUIDE.md)。

实现复审补充：`CheckProcessAdmission()` 保留已清理 stable 服务的终态故障，只有同名服务成功重建才清除；`OutboxOptions.Admission` 为可选 `OutboxAdmission` 接口，保持结构可比较，零值保持旧行为，ServiceContext 仅为 stable 自动注入。stable 的 SubscribeEvent 在业务 Handler 前检查准入，可靠订阅失败不 ACK；它不新增无 MQ 时的启动依赖。

## v1.4.6持续归属兼容边界

公开API均为加性，原IRequest和Provider必选接口不变；PayLoad.TargetInstanceID仅本机选址，JSON忽略、原protobuf不变。新OwnedReliableMQProvider单独声明；NATS拒绝。静态manifest、有限次DLQ拒绝、保全绑定/解除、显式RecoverOwnership及SQL权威下界要求见[指南](SCOPED_EVENT_OWNERSHIP_GUIDE.md)。显式归属WS的两个内部gRPC中继仅同服务可信mTLS可达，不开放管理域或匿名HTTP。

## v1.4.7普通WS中继兼容修复

`IWebSocketOwnedReference`可选，不改变普通Public/Private WS、EventBridge、MQ组/PEL/游标或业务payload。两个精确WS中继共同校验同服务可信mTLS/SourceService、有效摘要节点及目标路由，普通路由回到已注册的正式中继，归属路由保留既有Ready owner/引用恢复。两个旧中继的HTTP入口收紧为403，用户/管理Token和自报头不能替代内部服务身份；依赖匿名HTTP/仅网络ACL转发的消费方须改用已支持的可信mTLS gRPC。内部gRPC对其它ServerManage路径明确拒绝，同服务证书不替代管理域认证；管理HTTP入口和认证域不变。Go签名、路由路径和JSON字段不变。参见[v1.4.7](archive/RELEASE_V1_4_7_2026-10-22.md)。


## v1.5.0 可选write-behind失败处置

加性公开表面：`BadgerDBConfig.WriteBehindFailure`、`WriteBehindFailurePolicy.Validate`、`WriteBehindFailureHandler[T]`、`WriteBehindFailure[T]`、`WriteBehindFailureRecord[T]`、`WriteBehindDecision`、相关Action/Scope/Outcome/State常量、`WriteBehindHandoffReceipt`、`WriteBehindDispositionMetrics`、`ErrWriteBehindDisposition`和`ErrWriteBehindDispositionCloseTimeout`。`SyncQueueItem.HandedOff`是可省略的独立技术交接标志，不表示IsSynced或业务APPLIED。

PrefixedBadgerDB和ReliableWriteStore增加`UseWriteBehindWithFailureHandler`、`ApplyWriteBehindDecision`、`ListWriteBehindFailures`；原始store的`GetWriteBehindDispositionMetrics`由可靠门面`WriteBehindDispositionMetrics`委托。原`WriteBehindTarget.SyncBatch`、`UseWriteBehind`、ForceSync及零配置签名不变。RetryKeys/DeadKeys不自动重试或删除，新模式交应用处理实际未确认项。

只有显式配置有限预算并绑定handler才启用。新状态使用原Badger可靠事务，policy持久冻结；禁止旧二进制回退打开新模式卷或在线删除标记。签名兼容不等于状态迁移已完成，消费方须分别验收原pending、未知结果、幂等接管及顺序屏障。完整接口、资源预算与信任边界见[正式指南](WRITE_BEHIND_FAILURE_DISPOSITION_GUIDE.md)。

## v1.6.0 显式仅Broker消费兼容边界

`Subscription.BrokerOnly`为加性布尔选项，false不要求旧消费者修改。true必须同时Reliable、有效Subject和实际可靠外部订阅；正式MQBridge验证入站Stream与注册Stream相同，旧自定义适配器未声明新入站能力时返回`ErrBrokerOnlyReliableUnsupported`。新增可选接口签名为`EnsureBrokerOnlyReliable(context.Context, *Stream) error`，没有增加任何MQProvider必选方法。Broker入站仍须全部匹配handler成功，Source相同不跳过。原Envelope/ID/ShardKey/幂等、组名、SharedKeys、Prefetch、Broadcast互斥、持久pending与生命周期算法均不变。

本轮同时将可靠控制订阅的取消身份从函数代码地址改为独立注册对象，防止同一闭包代码的多个handler被一次取消误删；外部订阅创建串行化，防止并发注册临时创建重复同组消费者。SubscribeEvent在途可靠handler纳入Bridge关闭等待，取消后迟到成功返回错误，不能ACK；Close超时仍不证明在途代码停止。旧公开SubscribeControl/PublishControl签名保持，只在Core内部引入可靠Broker分发入口，不从业务Source或payload识别来源。完整调用链及升级说明见[验收](archive/EVENT_BROKER_ONLY_DELIVERY_2026-10-26.md)。


## v1.6.2 本地提交诊断

SyncMetrics加性增加ForegroundLocal、ConfirmationLocal、MetadataLocal（LocalTransactionMetrics）与TargetDuration，facade仍通过原Metrics/Sync读取；无新HTTP路由或业务协议。原字段含义保持。新增计数描述本地Update调用/块输入，并非业务成功证明；SyncedItems仍是实际本地确认。QueueWait与CommitDuration的采集边界、累计不能相加等详见WRITE_BEHIND_SYNC_GUIDE.md。绑定入口、配置、policy指纹、原卷格式、失败预算及应用决定语义不变。

## PostgreSQL 加性存储扩展

新增 types.StorageConfig、IAggregateAction 和 oltp.NewDataAction/NewPostgres；IDataAction 必选方法及既有构造器不变。ManageStore 加性接受 postgres 和 TLS/TimeZone 配置；默认 SQLite 及旧库名不变。唯一冲突包含 PostgreSQL SQLSTATE 23505，继续返回409并保留cause。GetSyncPoolKey 文本改为不透明存储身份，不作为业务键持久化。统计旧 Dialect 提示不匹配时明确拒绝；SQLite 周桶修正为 ISO 周年。消费方真实升级仍需自身 smoke。

## v1.8.0动态持续归属（加性）

新增`ownership.DynamicKeyPolicy`、`Manifest.DynamicKeys/PendingWindow`、`KeyPage/KeyRegistry`；新增`mq.DynamicOwnedReliableMQProvider`、Provider/Manager的`RegisterOwnershipKey/MigrateOwnershipKeys`及`ServiceContext.RegisterOwnedKey`。旧OwnedReliableMQProvider接口未扩方法，默认固定模式JSON/Fingerprint保持；仅固定能力Provider明确拒绝动态合同。Observation新增CapacityBlocked区分有效有限观察。CrossNodeNoticeBroker.ReplayLocalSubscriptions只由既有归属Gateway心跳复用，不改WS协议或认证。状态迁移与旧版本回退限制见[指南](OWNERSHIP_DYNAMIC_KEYS_GUIDE.md)。

## 终态技术历史有界回收

加性`BadgerDBConfig.WriteBehindTerminalRetention`、`WriteBehindTerminalRetention.Validate`、`WriteBehindHistoryCompaction`、`WriteBehindHistoryUsage`、`StorageReclaimResult`。PrefixedBadgerDB/ReliableWriteStore提供`CompactWriteBehindHistory`，逻辑分类分别为`GetWriteBehindHistoryUsage`/`WriteBehindHistoryUsage`；独立Admin新增`ReclaimStorage`。原Save/target/handler/policy签名保持，普通legacy默认不改。

显式有界模式的成功历史泄漏修复改变终态保留语义：Snapshot.Item可空、历史在安全窗口后可不存在。StoreID/policy指纹保留；存量绑定单向转换`terminal-history-v1:`并建立引用索引，旧v1.8.1真实绑定拒绝。不能新旧混开或删标记回退，正式迁移见[指南](WRITE_BEHIND_TERMINAL_RETENTION_GUIDE.md)。这是用户已授权的终态回收合同变更，不删除旧公开方法或削弱未解决恢复/顺序/版本保护。


v1.9.1空组迁移补丁不新增/删除公开API、配置或持久字段；沿用v1.9.0的mode及记录/批次检查点，原卷直接续跑。只省掉不存在组标记的冗余Seek和删除墓碑；有标记的队列可见性、冲突/回滚和顺序核验不变。v1.9.0同代格式复开与更早版本拒绝分别由真实进程验证，见[记录](archive/WRITE_BEHIND_EMPTY_GROUP_MIGRATION_2026-11-03.md)。


## v1.10.0 同进程延后处置原错误链

加性扩展现有 `WriteBehindDispositionMetrics`：`CauseRetained int`、`CauseCapacity int`、`CauseOverflow uint64`。查询入口和未启用错误契约不变，不新增 HTTP/方法/配置。`Cause` 在本进程成功保留时按 ID/Version/Fingerprint/Attempts/BatchID 精确交付；保留引用上限复用 ScanLimit，固定 worker/队列和全部持久预算保持。满容量、重启、无原 error 或本地 Unknown 提交失败只保留原件和说明，不假装有 typed 证明。

无 policy 指纹、StoreID、卷格式、业务状态或 MQ 变化，v1.9.1 同代卷可停稳后回开，但旧版仍可能在队满时丢原链。v1.7.1 旧卷的 v1.9.0 单向格式升级边界不变。公开 API/配置/发布门禁与真实原件恢复分别验收，见[专项记录](archive/WRITE_BEHIND_DEFERRED_CAUSE_2026-11-04.md)。

### v1.11.1 事务内新快照复用

仅内部路径优化，无公开Go/HTTP/JSON/配置或卷格式变化。当前事务新版本只有在独立快照的规范JSON与实际写入字节一致时免回读；自定义codec等继续旧路径。原指纹/ID、同代卷及既有单向迁移边界保持。详见[验证](archive/WRITE_BEHIND_TRANSACTION_SNAPSHOT_REUSE_2026-11-11.md)。

### v1.11.2 Outbox 失败重试窗口

无新增公开 API、配置、依赖或持久格式。失败 key 的重试资格不再依赖健康 drain 退出，沿既有 Interval 共享窗口恢复；Notify 在同一窗口最多提前恢复一次，防止持续通知忙重试。earliest-first、同 key 前序屏障、发布后确认及 at-least-once 保持；批量确认失败仍可重放。取批前两批 key 屏障预算及最多 `3*BatchSize-1` 峰值形成明确背压；未实现 SkipBlocked 的满前缀、任意多失败 key、同批未退出 handler 不保证健康 key 穿透。版本不要求搬迁消息、PEL/游标或业务表；回退会恢复旧重试饥饿行为。[完整边界与验证](archive/OUTBOX_RETRY_FAIRNESS_2026-11-12.md)。

## v1.11.3 owner 容量刷新

兼容修复不新增公开API、配置、Provider公共接口、policy指纹或持久格式。内置owner完整检查可恢复超时后，在同一整轮剩余预算内补一次容量，原完整错误继续返回/计数；不回收、不假刷新完整证据。补读失败/取消/缺证据仍unknown，语义/fence错误不降级，真实hard reached保持Backpressure。未实现内置协调的legacy Provider不额外读取，保留原检查及phase错误处理；同时含语义错误/取消和deadline的内部失败分类按安全优先级记录。加性9项固定Runtime counter及限频诊断不新增动态标签。无需清消息、PEL/游标、换组、迁移卷或改应用开关，消费方应重新链接精确权威skill。真实验证、原始RED和未运行项见[交付记录](archive/LIFECYCLE_OWNER_CAPACITY_REFRESH_2026-11-13.md)；不把组件结果作为消费方部署/UAT/容量通过。

## v1.12.0 有界本地读取（加性）

`nosql.ReliableWriteStore[T].ScanLocalPage(context.Context,string,string,int) ([]*T,string,error)` 为Stable加性入口，三个公开LocalScanPageMax常量及ErrInvalidLocalScanPage/ErrLocalScanItemTooLarge/ErrLocalScanData为其合同。旧LocalScanOptions结构、ScanLocal/底层ScanPage语义不变，无配置或存储格式改变。范围绑定cursor、空页续读、每页快照与错误原件保护见[正式指南](RELIABLE_LOCAL_SCAN_PAGE_GUIDE.md)。nosql包加入受保护清单，公开基线通过官方apidiff入口更新；普通/有界卷仍遵守原格式回退边界。

## v1.12.1 内部Redis轮询与容量补读

无公开签名/接口/配置或持久字段变化。普通SharedKeys会话有限ID提示只减少已知正文传输，仍按原PEL页/游标、共享W和fenced执行/成功后ACK。原有reclaim_read指标继续计实际返回的正文，不把少读正文当业务完成。新进程无提示按原PEL恢复，Owned专用reader不传提示。生命周期新增acquire/standby可恢复超时的原runCtx余量补读，原错误及fail-closed门禁保持。详见[验证及角色升级](archive/REDIS_PENDING_CAPACITY_BUDGET_2026-11-14.md)。

### 同store独立组执行（加性）

`nosql.WriteBehindExecutionOptions{IndependentGroups: int}` 与 `ReliableWriteStore[T]` / `PrefixedBadgerDB[T].UseWriteBehindWithFailureHandlerOptions(target, handler, options)` 为显式加性API。0/旧绑定保持整批，1–64固定worker，其余拒绝；要求原有限policy且target可并发独立提交。`WriteBehindDispositionMetrics` 加 TargetActive/Queued/Limit，旧模式0表示未启用。没有更改旧签名、业务协议、config字段、policy指纹或存储格式；同代卷停稳后可切换，既有更老格式门禁不放松。[合同与升级](WRITE_BEHIND_INDEPENDENT_GROUP_DRAIN_GUIDE.md)。

## 普通write-behind确认内部优化

原UseWriteBehind、WriteBehindTarget.SyncBatch、ForceSync与零配置签名不变；SyncQueueItem仅新增不持久化的私有读证明，原公开JSON/卷格式不变。真实选批仍完整解码T，技术复核/确认在身份、版本及实际字节未变时免除重复业务codec调用；首次和回退继续原codec。自定义codec不能依赖重复确认执行副作用。原pending、CAS、失败、tombstone、hook与新PID恢复保护保持。无需新开关或格式迁移，既有更早卷门禁不放宽。[实际验收与升级](archive/PLAIN_WRITE_BEHIND_CONFIRMATION_2026-11-16.md)。

## 显式独立组确认控制区内部补丁

不增加公开API、配置、worker/队列、StoreID/policy或持久格式。旧普通UseWriteBehind及IndependentGroups=0保持；已显式启用的ReliableWriteStore自动沿同一FIFO有界合并相邻独立确认，不跨前台保存、元数据、store或原8项/约1MiB量子。实际事务重核原身份/状态/attempt/BatchID及取消/关闭，真实提交后由原worker计数/hook；直接PrefixedBadgerDB不增加提交器。原槽只在原回调实际退出且结果已提交或保留未知后归还。原卷与同代版本的停稳回退边界不变，性能差轮与兼容验证见[正式报告](archive/WRITE_BEHIND_CONFIRMATION_CONVOY_2026-11-16.md)。

### SharedKeys已知候选正文读取

普通Redis SharedKeys只将原PEL页内的已知候选正文命令合入一个有限pipeline，不增加公开选项/API/持久格式。原Group/W冻结标记、原Stream/PEL/消息ID、最早key候选、fence与成功ACK保持；Owned reader原单项方法保持。升级消费者可减少其串行往返，混合旧副本仍有旧成本；无需变更发布者或清除/重建组。回退须正常停止订阅并等待实际handler退出，保持原数据和预算。受控实验与现场性能分开，见[验收](archive/REDIS_SHARED_KEY_SUCCESSOR_GAP_2026-11-17.md)。

### ownership.Observation.BlockedDue（v1.14.0）

加性非负Due子集，零值+omitempty保留旧Check语义/默认JSON；正值仅显式全阻挡且观察完整、无技术错误时免于可执行stall。真实HasWork/LastConfirmed与旧执行/未知/续约保护不改。公开方法签名、Manifest/Fingerprint、Store/SQL/消息格式均不变。回退应用新增字段接线后旧版继续旧停滞行为，不能认证混跑的新能力。详见[SQL任务归属](OWNERSHIP_SQL_TASKS_GUIDE.md)与[验收](archive/OWNERSHIP_BLOCKED_DUE_2026-11-17.md)。

### 归属固定指标导出白名单（v1.14.1）

补齐Runtime已提供的1个目录gauge及8个counter，并初始化固定Keys的真实目录长度，沿原core_component_gauge/core_component_counter的固定name标签输出；不改变Go API、DTO、配置、持久格式或归属算法。新增固定样本有界，不放行动态名称；旧版缺失不能解释为0。单Runtime目录量不可跨副本直接求和，恢复耗时为累计秒。见[验收与升级](archive/OWNERSHIP_METRICS_EXPORT_GAP_2026-11-17.md)。


## 显式SQL独立组与共享fence（加性MINOR）

Stable新增ownership.GroupWorkBudgetOptions、NewGroupWorkBudget、GroupWorkBudget.Close/Done、GroupWorkRequest、GroupWorkOptions、Options.GroupWork和ServiceContext.NewOwnedWorkBudget。Step与GroupWork互斥，nil保持原Step；预算实例共享且有界，Close等待真实退出。新增SharedFenceTransaction.LockFenceShared/CheckFenceShared，原FenceTransaction/CheckFence/ActivateFence排他合同不变。无必选Provider方法、配置、manifest指纹或SQL/卷/消息格式变化；共享锁需应用显式适配和原SQL事务/业务幂等，见[接入](OWNERSHIP_SQL_TASKS_GUIDE.md)。GroupWork不写Broker模式标记，无法凭本地启动证明所有副本都启用；旧Step副本仍有旧性能合同，混跑不认证新并发能力。未停稳真实回调不做模式热切换。

### 原SharedKeys组同键批量（加性）

新增 `event.SharedKeyBatchSubscription`、`ServiceContext/ServiceEventBridge.SubscribeSharedKeyBatchEvent`、`MQBridge/MQManager.SubscribeSharedKeyBatchReliable` 及可选 `SharedKeyBatchExternalSubscriber` / `SharedKeyBatchReliableMQProvider`。MaxBatch显式1..64；原订阅、必选Provider接口、配置/消息/PEL/游标/原W标记不变。Broker-only入口与同进程单条形状互斥；旧/新独立进程同原SharedKeys组可混跑，批边界不作幂等身份。Redis支持，NATS/Provider切换拒绝；首版自动DLQ策略MaxDeliveries>0明确返回ErrSharedKeyBatchRetryUnsupported，禁止猜测批内归责或静默关闭原策略。完整升级/退回原单条及预算边界见[指南](archive/SHARED_KEY_BATCH_DELIVERY_2026-11-23.md)。

批量MaxBatch仅为上界：连续同类型且唯一匹配handler可合并；类型切换分段，重叠handler或原Stream控制处理器参与时沿原事件顺序逐条执行，避免跨类型或处理器副作用越序。原Provider批的全部分段真实成功才ACK；已提交分段重投仍依原EventID幂等。

## WriteBehind 失败处置 O(1) 观测、非静默告警与串行 ErrTxnTooBig 折半重试（加性）

基于 `v1.18.10-rc.1`（`2b6a98b8`）加性扩展以下公开契约，不破坏既有签名与结构体可比较性，不修改 `WriteBehindFailurePolicy` 或其持久 `mode` 指纹，旧卷完全兼容：

- `nosql.SyncMetrics` 新增加性字段 `DispositionPaused`、`DispositionUnknown`、`DispositionHandedOff`（均 `int`），由 `writeBehindDispositionRuntime` 在启动扫描及每个 Badger 事务实际提交成功后按 O(1) 原子维护（回滚不改变计数），口径与 `GetWriteBehindDispositionMetrics()` 严格一致，`Metrics()` 零 Badger 扫描；未启用失败处置模式时恒为 `0`。
- `nosql.WriteBehindFailureRecord[T]` 新增加性可选字段 `PausedAt time.Time` 与 `PreviousReason string`（均 `json:",omitempty"`），用于保留进入暂停/停滞态的时间与上一步固定诊断原因，不影响既有 `Fingerprint` 与旧记录读取。
- 新增 `nosql.WriteBehindDispositionEvent`（纯脱敏标量/枚举/时间技术元数据，不含 `Snapshot`/`Key`/`Group`/`ErrorMessage`/`Receipt`）及 `PrefixedBadgerDB[T].SetOnWriteBehindDispositionEvent` / `ReliableWriteStore[T].SetOnWriteBehindDispositionEvent` 注册回调（在本地事务提交与存储互斥之外触发，内置 `recover` 隔离 panic 且不泄露载荷）。
- `observability.ReliableWriteMetricsSnapshot` 新增加性字段 `DispositionPaused`、`DispositionUnknown`、`DispositionHandedOff`，`ReliableWriteProvider` 按 `disposition_paused`、`disposition_unknown`、`disposition_handed_off` 导出并在 `allowedGaugeNames` 登记固定低基数白名单。
- 补齐 `handler_timeout`、`handler_budget_exhausted`（含 `dispatchDisposition`）、`handler_capacity`、`target_budget_exhausted` 等迁移的 `write_behind_disposition_paused` / `write_behind_disposition_stalled` 脱敏告警日志、启动留存 `write_behind_disposition_paused_retained` 及 60s 限频 `write_behind_disposition_paused_stalled` / `write_behind_disposition_selection_failed` 告警。
- 串行选批 `selectDispositionRoundAdaptive`、启动恢复 `bootstrapDispositions`、普通同步确认 `batchConfirmSyncedStatusRange` 与 `runPlainConfirmsDirect` 补充 `badger.ErrTxnTooBig` 自动折半拆批提交，不卡死调度队列；既有包内原子单次入口 `selectDispositionRound` 语义不变。

## Kafka/Redpanda 消费并发自适应与 FetchMaxWait 有界化（加性 + 默认行为修复）

- `config.KafkaMQConfig` 新增加性可选字段 `FetchMaxWait time.Duration`（默认 `500ms`，范围 `[10ms, int32 max ms]`，`Validate()` 拒绝负数、`<10ms` 及超 `int32` 毫秒上限；支持 `CORE_MQ_KAFKA_FETCH_MAX_WAIT` 环境变量覆盖，非法值忽略）。
- `config.KafkaMQConfig.MaxConcurrentFetches` 默认语义由固定 `2` 调整为 `0`（按活跃 broker 自适应无上限，构建 `franz-go` 消费客户端时透传 `kgo.MaxConcurrentFetches(-1)`，由 `franz-go` 内建单 broker `s.sem` 保证每 broker 至多 1 路在途/缓冲 fetch），保留显式正整数全局上限与负数拒绝；`CORE_MQ_KAFKA_MAX_CONCURRENT_FETCHES` 新增接受 `auto`/`unbounded`（忽略区分大小写）以显式覆盖回自适应无上限，`"0"`、负数与非数字继续忽略。
- `buildKafkaConsumerClientOpts` 始终下发 `kgo.FetchMaxWait`（默认 `500ms`，替代 `franz-go` 默认 `5s`），纵深防御显式设限或背压占槽时的极端长轮询饥饿尾延迟。

## Manage 目标定位扩展、ID 歧义 fail-closed 与分页截断元数据（v1.18.11 加性 + 安全收紧）

- 导出接口 `service/manage.IManageTargetResolver[T persistencetypes.IModel]`（方法 `ResolveManageTarget(sender interface{}, model *T, req servertypes.IRequest) (*T, error)`）：
  - 调用时机：`Edit.Validation`、`Remove.Validation` 在 `ValidationBefore` 通过且 `Model != nil` 之后、默认 `GetID() != 0` 校验之前调用，返回值写入 `OldItem` 并继续执行 `ValidationAfter`；`Submit.Do` 在 `Model != nil` 校验之后、默认 `GetID() != 0` 校验之前调用，返回值传给 `ISubmitHook[T].OnSubmit` 或回退 `DoBefore` / `State` 变更 / `DoAfter` 流程；
  - 返回语义：返回 `(nil, nil)` 按目标不存在处理并返回标准 `404`（`record not found`）；返回非 nil `error` 原样透传（支持 `types.PublicError`）；
  - 生命周期与初始化：池化克隆 `New(owner)` 保持生效；`Edit.Do`、`Remove.Do`、`Submit.Do` 补充 `own.list == nil` 惰性初始化保护。
- 默认按 `ID` 定位目标记录 fail-closed 安全收紧：`manage.Edit.Validation`、`manage.Remove.Validation`、`manage.Submit.Do`（包内 `resolveManageOldItem` / `loadManageTargetByID` / `newRecordAmbiguousError`）与 `entity.ModelList.Update`（`modelUpdateValid`）统一改为 `Page=1, Size=2, SkipCount=true, Where("Id", id)` 探测；命中多条时 fail-closed 返回 `types.PublicError`（`ErrorKindConflict` / `PublicCodeConflict` `40900` / HTTP `409` / `"record target is ambiguous"`），不进入 `ValidationAfter`、`DoAfter` 或 `updateList`。
- 导出常量 `pkg/persistence/types.DefaultMaxPageSize = 5000` 与 `types.SearchItem.{Truncated bool, TruncatedMessage string}`：`oltp.load` / `oltp.sqlload`（覆盖标准、`IScopes`、`SkipCount`、`IDBSQL` 路径）入口清零两字段保证 `SearchItem` 复用安全，`applyPaginate` 使用 `DefaultMaxPageSize` 夹紧上限；当 `Size > DefaultMaxPageSize` 且发生截断（带 `Count` 为 `Total > 5000`；`SkipCount=true` 时 `Page==1` 返回满 `5000` 行保守标记或 `Page>1` 有返回行标记）由 `markLoadTruncated` 置位 `Truncated=true` 与默认安全提示文案 `"query page size exceeded maximum limit (5000); narrow filters to inspect remaining records"`。
- 导出字段 `service/manage/view.TableData.{Truncated bool, TruncatedMessage string}`（`json:"truncated,omitempty"` / `json:"truncatedMessage,omitempty"`）：`manage.Search.Do` 与子表查询 `childSearch` 在 `SearchAfter` / `ChildSearchAfter` 前通过 `applySearchTruncation` 自动透传（不覆盖已设自定义 `TruncatedMessage`）；非截断响应省略两字段、JSON 字节兼容；外键查询 `view.ForeigData` 保持不变。
- 兼容性说明：Go API 全加性兼容（无签名变更、不破坏可比较性、不修改 `api/public-api/*.apidiff` 既有基线兼容门禁）；行为变化仅在跨分片/多行同 `id` 碰撞时由静默取首条收紧为 HTTP `409` fail-closed。

## KafkaProvider 生命周期租约与 REST 路由熔断背压豁免（加性兼容）

- `pkg/server/mq.KafkaProvider`（行为修复与包内租约对齐，无新增导出符号）：
  - `EnsureLifecycle` 不再将 `policy.Retention.MinAge` 写入新建或已存在 topic（含 DLQ）的 broker `retention.ms`；`MinAge` 仅作为 Core 安全回收前的最小保留下限，由 `ReclaimLifecycle` 执行。
  - `InspectLifecycle` 按 `topic + partition + startOffset` 缓存首条消息时间戳，避免每轮冗余调用 `ListOffsetsAfterMilli(0)`，并在 `ReclaimLifecycle` 推进 `LowWatermark` 或主题变空时失效缓存；若已缓存 `oldestTs > cutoffMs`，`ReclaimLifecycle` 跳过冗余 `ListOffsetsAfterMilli(cutoffMs)` 查询。
  - 实现包内 `lifecycleWorkerProvider` / `lifecycleWorkerReleaser`：配置 `ownerRedis` 时复用 Redis 租约脚本（`<prefix>:kafka:lifecycle:<subjectHash>:owner`）与共享容量快照（`<prefix>:kafka:lifecycle:<subjectHash>:capacity`，TTL `4*Interval`、新鲜度 `2*Interval`），实现单 owner 扫描、standby 零 Kafka RPC 复用容量证据及 `ReclaimLifecycle` 租约 fencing；`ownerRedis == nil` 时优雅降级为本实例直接获租并执行轻量偏移量容量探测。
- `pkg/server/types`（加性导出符号，100% 向后兼容）：
  - `PublicCodeBackpressure = 50302`：表示显式声明的瞬态背压 `503` 错误，默认置 `BreakerExempt = true`。
  - `PublicErrorContract.BreakerExempt bool`：加性可比较字段，标识该契约是否豁免 REST 路由熔断；`PublicCodeUnavailable (50300)` 与 `PublicCodeAuthDependencyUnavailable (50301)` 默认仍为 `false`。
  - `NewBackpressureError(safeMessage string, cause error) *PublicError`：构造 `ErrorKindUnavailable` / `PublicCodeBackpressure` / `BreakerExempt=true` 的安全公共错误。
  - `(*PublicError).WithBreakerExempt() *PublicError`：返回副本不修改原值；仅在 `HTTPStatus == 503` 时置 `BreakerExempt = true`，防止非 `503`（如 `500`/`422`）误获豁免。
- `pkg/server/router.Response.GetError()`：`responseErrorKind` 在 `ErrorKindUnavailable` 分支显式包含 `types.PublicCodeBackpressure`，跨服务 JSON/gRPC 往返自动恢复 `BreakerExempt = true`；`50300`/`50301` 仍恢复为 `BreakerExempt = false`。
- `pkg/server/trans/rest`（接管原生 `BreakerHandler`，无新增导出符号）：
  - 新增自有 `routeBreakerMiddleware` 接管 go-zero 原生 `BreakerHandler`（`configureRESTBreaker` 保留原 `Middlewares.Breaker` 开关语义及默认 `true` 开启姿态，关闭 go-zero 内置重复熔断）。
  - 挂在 `securityHeaders` 内侧、`externalRateLimitHandler` 外侧（`/ws` 同理）；显式豁免 `503` 作为中性样本（既不 `Reject` 也不 `Accept`，防背压误熔断且不掩盖同窗口真实 `5xx`）；普通 `5xx`、未豁免 `503`（`50300`/`50301`/裸 `503`）与 `panic`（含逃逸 `panic` 与 recover 后 `500`）仍正常触发熔断；熔断拒绝记录脱敏 `http_route_breaker_dropped`（不含 `RequestURI`/Header）并返回标准 JSON `503`（`PublicCodeUnavailable`）。
  - 兼容性说明：全部变更与 `v1.18.11` 100% 向后兼容；`PublicErrorContract` 仅增加可比较 `bool` 字段，不改变既有方法签名与 `api/public-api/*.apidiff` 基线门禁。

