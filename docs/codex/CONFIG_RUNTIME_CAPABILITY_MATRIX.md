# 配置到运行时能力矩阵

状态只有三种：`supported` 表示已有运行时消费方和行为测试；`rejected` 表示非默认启用或自定义值会在校验/构造阶段明确失败；`upstream` 表示由 go-zero 直接拥有。`Cluster.Mode=off` 和 `MQ.Mode=off` 只校验 Mode 本身，其余字段不做语义校验且不会进入运行时；这用于旧 JSON 禁用后迁移。未启用能力的零值或固定默认值可继续解析，但不代表该能力已实现。

## Server 与认证

框架 shared 缓存/身份通知复用现有内置 Redis/NATS MQ 配置，由私有原生广播桥消费，不增加公共字段；无法建立或校验隔离时认证拒绝启动，缓存仅在既有显式 `RouteCache.Redis.OnUnavailable=bypass` 下旁路。自定义 MQ 工厂不等于支持内部通知。维护窗口和观测边界见 [内部通知标准](CORE_INTERNAL_NOTIFICATION_LIFECYCLE_GUIDE.md)。MQ 业务能力和原有生命周期矩阵不变。

| 字段 | 当前契约 | 运行时消费方/生命周期 | 状态 |
| --- | --- | --- | --- |
| `ServerConfig.RestConf` | go-zero 默认值和校验 | go-zero rest server | upstream |
| ID、访问控制和运行时地址字段 | 持久配置只保存稳定输入；实例地址由 ServiceContext 捕获，`Cluster.AdvertiseAddress` 可显式覆盖 | ServiceContext、router、REST request | supported |
| 三组 Auth 的 JWT、CasDoor 字段 | JWT 直接消费；CasDoor 仅在 Enable=true 时加载，false 为 inactive 默认 | auth middleware；外部认证配置由进程持有 | supported |
| `MelodyConfigPath` | 空值 inactive；非空时 `ReloadExternalConfigs` 加载 | Melody 全局配置 | supported |

## Cluster

| 字段 | 当前契约 | 运行时消费方/生命周期 | 状态 |
| --- | --- | --- | --- |
| Mode、Provider、HeartbeatInterval、MachineIDMax、Etcd Endpoints/Prefix/TTL、Consul Address | 由 Validate、factory、claim 和 membership 消费；Etcd Prefix 为空时默认 `/core/cluster`，支持自定义 keyspace；未知 provider 是构造错误，仅已知外部 provider 在 `Mode=auto` 连接失败时回退 local | ServiceContext 创建并终止 membership、broker 和 provider | supported |
| AdvertiseAddress、自动 MachineID claim | 显式广播地址覆盖 ServiceContext 捕获的本机地址；自动 MachineID 在 Snowflake 初始化前通过 Provider 申请 lease | membership、ServiceContext、ClusterProvider | supported |
| NodeName、自动 DataCenterID claim、额外 conflict policy、discovery、shard、services | 非零/非默认配置明确返回 not implemented | 无 | rejected |
| HeartbeatTimeout、SuspectTimeout、InstanceReuseCooldown、DataCenterIDMax、Consul Prefix/TTL | 仅固定默认值可通过；自定义值返回 not configurable。固定值用于兼容现有配置，当前 LocalProvider 仍按固定构造值工作 | 固定 LocalProvider 行为 | rejected |
| `Mode=off` 下的旧字段 | 不创建 cluster runtime，保留旧配置解析兼容 | inactive，无生命周期对象 | rejected |

## Transport

| 字段 | 当前契约 | 运行时消费方/生命周期 | 状态 |
| --- | --- | --- | --- |
| Internal/Fallback 的 grpc、http；MaxRetries/RetryDelay；gRPC message size | selector、ServiceContext retry、gRPC transport 消费；自定义 MaxRecv/MaxSend 经 ApplyDefaults 保持不变 | ServiceContext/TransportSelector | supported |
| Internal/Fallback 的 quic、mq；HTTP Enable；QUIC 配置 | 非默认启用时 Validate 明确失败；false/空值只是 inactive 默认 | 无 | rejected |
| GRPC Port | 0 时按 HTTP 端口派生，显式值必须在 1..65535；节点通过 `NodeInfo.GRPCPort` 发布并由 Resolver 组装端点 | gRPC server 生命周期、ServiceResolver、TransportSelector | supported |

## MQ 与 Event

`MQ.Mode` 在未配置或为空时默认 `off`：不创建 MQManager、外部 Provider 或 MQBridge，也不探测 Redis；进程内 EventStream 与 ServiceEventBridge 仍正常创建、注册、订阅和发布。需要跨节点事件的服务必须在自己的 `etc/<service>.json` 中显式设置 `MQ.Mode=on`（连接失败终止启动）或 `auto`（连接失败降级）。系统管理服务的 `etc/server.json` 默认同样关闭，不随业务服务启用。Provider 和 Usage 的默认值只补全配置，不构成启用声明。

迁移说明（2026-09-30）：此前缺省 Mode 会补成 `auto`，现在改为 `off`。已有 JSON 中明确保存的 `Mode=auto/on` 保持原样；如果旧配置曾自动生成 `auto`、而服务不需要 MQ，应手动改为 `off`。依赖缺省自动探测的服务需在升级前显式配置模式和 Broker 地址。

| 字段 | 当前契约 | 运行时消费方/生命周期 | 状态 |
| --- | --- | --- | --- |
| Mode、event-stream Usage、Redis Stream、NATS JetStream | factory 创建 provider，ServiceContext 创建 EventStream/EventBridge | ServiceContext 终止型关闭 MQManager；Health/Publish/Subscribe 的 provider 调用受 Manager 读写门禁保护，Close 等待已进入调用并阻止新调用后再按稳定 registry key/name 顺序关闭去重实例；不支持关闭后复用 | supported |
| 自定义 Provider | 通过 `RegisterProviderFactory` 注册后由 factory 创建；未注册名称是硬配置错误；测试注册必须用 `t.Cleanup` 调用 `UnregisterProviderFactory` 隔离全局状态 | MQManager/已注册 factory | supported |
| `PublishOptions.OrderingKey` | 加性元数据；零值保持既有发布行为；`MQBridge` 将 `Envelope.ShardKey` 透传为 OrderingKey、`IdempotencyKey` 透传为 IdempotencyKey | MQProvider.Publish、Redis XAdd `ordering_key` 字段 | supported |
| ordered-reliable 可选能力 | 显式 `ServiceContext`/`ServiceEventBridge.RequireOrderedReliableByShardKey` 或构造选项 + Ensure；未声明时零行为变化 | `OrderedReliableMQProvider`、`MQManager.RequireOrderedReliable`、空 ShardKey fail-closed、Outbox 同 key barrier | supported（可选） |
| Redis Streams ordered-reliable | 默认单 active owner + 全 subject 串行；`KeyConcurrency>1` 时 owner 内按 OrderingKey 分 lane，PEL cursor 有界分页、poison key 只阻断同 key；handler 丢 owner不 ACK | `RedisStreamProvider`；真 Redis测试需 `CORE_TEST_REDIS_ADDR`；发版前同时跑 failure barrier 与 keyed concurrency conformance | supported（显式 opt-in） |
| Outbox/可靠订阅 key concurrency | `UseOutbox`、`OutboxOptions`/`Subscription` 零值均为 1；只有调用方显式 `>1` 才改变跨 key完成顺序；同 subject 配置必须一致 | `UseOutboxWithOptions`、`KeyedReliableExternalSubscriber`、`KeyedReliableMQProvider`；不支持时 fail closed | supported（加性、默认关闭） |
| NATS JetStream `ReliableMQProvider` | 逻辑组映射 durable；Handler 成功 DoubleAck，失败 `NakWithDelay`，达到上限时 DLQ publish ACK 后 Term；`MaxAckPending` 使用 Broker 背压 | `NATSJetStreamProvider` + 真 NATS retry/DLQ/restart 测试 | supported |
| NATS JetStream ordered-reliable | 目前不声明 `OrderedReliableMQProvider`/`KeyedReliableMQProvider`；需要按 OrderingKey 并行或失败屏障时 fail closed | `MQManager.SubscribeReliable` capability gate | rejected（待实现） |
| 应用级 MQ lifecycle manifest | 不新增配置字段；应用通过 `RequireMessageLifecycle` 声明真实必需组、发布确认、保留、重试/DLQ、容量与回收预算。Redis/NATS 按 capability 实现；未声明时不回收 | `MQManager` lifecycle controller、Redis/NATS lifecycle Provider、共享 conformance | supported（加性、默认关闭） |
| kafka、rabbitmq、rocketmq 内建 provider | 未注册同名自定义 factory 时 BuildManager 返回 not implemented | 无内建 owner | rejected |
| transport/websocket/delayed-task Usage、request/reply、旧配置容器 retry/dead-letter、dynamic switch | 启用时 Validate 明确失败；Enable=false 和预填默认参数只是 inactive/旧配置兼容。应用级 lifecycle retry/DLQ 使用 Go manifest，不使用这些字段 | 无 | rejected |
| `Mode=off` 下的旧 MQ 字段 | 不创建 manager/provider/event bridge，保留旧配置解析兼容 | inactive，无生命周期对象 | rejected |

`ServerConfig.MQ.Retry` 与 `ServerConfig.MQ.DeadLetter` 保持 rejected 是有意的兼容边界：它们没有 Subject、必需逻辑消费组、历史起点和保留要求，不能安全表达业务生命周期。不要因为 `LifecyclePolicy` 已实现就启用这两个旧配置容器；正确入口是应用 contract manifest + `ServiceContext.RequireMessageLifecycle`。完整能力差异见 [MQ 消息生命周期与 Provider 扩展标准](MQ_MESSAGE_LIFECYCLE_GUIDE.md)。

## Persistence 边界

持久化配置由 `pkg/persistence` 各 adapter 拥有，不属于 `ServerConfig`。未来若把 persistence 字段加入 `ServerConfig`，矩阵一致性测试会要求同步更新下面的机器检查清单。

### ReliableWriteStoreConfig

| 字段 | 当前契约 | 运行时消费方/生命周期 | 状态 |
| --- | --- | --- | --- |
| `BasePath` + `ServiceIdentity` | 构造时解析为 `<base>/<service>/dc-N/machine-N`；服务名必须是安全目录片段，ID 不能为负数 | `NewReliableWriteStore`，目录在 store 生命周期内固定 | supported |
| `Badger` | 构造时覆盖 `Path` 为已解析实例目录；`SyncWrites`、冲突检测和损坏策略在绑定 target 时校验 | `SharedBadgerManager`、`PrefixedBadgerDB` | supported |
| `Badger.AutoSync` | 只控制框架内置 write-behind worker；`false` 仍保留 pending 与手动 `ForceSyncBatch/All` | `PrefixedBadgerDB.startWriteBehindWorker` | supported |
| `Badger.SyncBatchSize` | 框架 worker 和 `ForceSyncAll` 的单轮批次，同时是手动 `ForceSyncBatch(ctx, limit)` 的硬上限；调用方 limit 更大时自动截断 | `PrefixedBadgerDB.forceSyncBatch`、`ForceSyncAllContext` | supported |
| `Badger.SyncFlushThreshold/SyncMaxCollectDelay/SyncBacklogDrainDelay` | 全零保留旧调度；显式完整配置启用数量/首条期限触发和成功积压排空，替代而非叠加 `SyncBatchDelay`；错误及零进展按 min/max interval 退避；不影响手动同步 | `BadgerDBConfig.Validate`、`PrefixedBadgerDB.syncAdaptive`；见 `WRITE_BEHIND_SYNC_GUIDE.md` | supported |
| `Batch.MaxBatch`、`CollectWindow`、`QueueCapacity` | 构造时补默认值并拒绝 queue 小于 max batch | `BatchCommitter` 从接收写到本地事务完成 | supported |
| `Admission.MaxConcurrent`、`AcquireTimeout` | 每次进入 Group Commit 前读取 | `WriteAdmissionController` | supported |
| `Admission.SoftPending`、`HardPending`、`MaxBacklogDuration` | 每次写入用 O(1) pending 快照检查持续积压 | `WriteAdmissionController` | supported |
| `Admission.HardDiskBytes` | 每次写入读取 Badger 原生 LSM + VLog 大小 | `WriteAdmissionController` | supported |
| `CloseTimeout` | `Close(ctx)` 计算等待本地 drain 和 prefix 关闭的上限 | `ReliableWriteStore`，由 `ServiceContext.UseResource` 统一关闭 | supported |

业务自建 ticker 调用 `ForceSyncBatch` 与 `Badger.AutoSync` 是两个不同层次：前者是业务选择的 bounded drain 调度，后者只控制框架内置 worker，不能把 `AutoSync=false` 描述成“禁止所有同步”。

## 机器检查字段清单

| 字段路径 | 状态 | 生命周期 owner | 运行时/拒绝证据 |
| --- | --- | --- | --- |
| `ServerConfig.RestConf` | upstream | go-zero rest server | rest.MustNewServer 消费嵌入配置；门禁只跟踪嵌入点 |
| `ServerConfig.DataCenterID` | supported | ServiceContext | 服务初始化和 ID 生成消费 |
| `ServerConfig.MachineID` | supported | ServiceContext | 服务初始化和 ID 生成消费 |
| `ServerConfig.Auth` | supported | auth middleware | 认证容器由 router 装配并按子字段启用 |
| `ServerConfig.Auth.AccessSecret` | supported | JWT auth middleware | JWT 签名校验消费 |
| `ServerConfig.Auth.AccessExpire` | supported | JWT auth middleware | JWT 过期时间消费 |
| `ServerConfig.Auth.RefreshSecret` | supported | auth token issuer | Refresh Token 签名和刷新校验消费 |
| `ServerConfig.Auth.RefreshExpire` | supported | auth token issuer | Refresh Token 有效期消费 |
| `ServerConfig.Auth.CasDoor` | supported | CasDoor auth middleware | Enable 控制外部配置生命周期 |
| `ServerConfig.Auth.CasDoor.Enable` | supported | CasDoor auth middleware | ReloadExternalConfigs 和 middleware 装配消费 |
| `ServerConfig.Auth.CasDoor.YamlFilePath` | supported | CasDoor auth middleware | ReloadConfig 加载指定文件 |
| `ServerConfig.Auth.CasDoor.WebhookSecret` | supported | ServerConfig/Casdoor webhook | 配置层强制独立密钥；Webhook 运行时由认证生命周期接入 |
| `ServerConfig.ManageAuth` | supported | manage auth middleware | 管理路由认证容器装配 |
| `ServerConfig.ManageAuth.AccessSecret` | supported | manage JWT middleware | JWT 签名校验消费 |
| `ServerConfig.ManageAuth.AccessExpire` | supported | manage JWT middleware | JWT 过期时间消费 |
| `ServerConfig.ManageAuth.RefreshSecret` | supported | manage token issuer | 管理端 Refresh Token 签名和刷新校验消费 |
| `ServerConfig.ManageAuth.RefreshExpire` | supported | manage token issuer | 管理端 Refresh Token 有效期消费 |
| `ServerConfig.ManageAuth.CasDoor` | supported | manage CasDoor middleware | Enable 控制外部配置生命周期 |
| `ServerConfig.ManageAuth.CasDoor.Enable` | supported | manage CasDoor middleware | ReloadExternalConfigs 和 middleware 装配消费 |
| `ServerConfig.ManageAuth.CasDoor.YamlFilePath` | supported | manage CasDoor middleware | ReloadConfig 加载指定文件 |
| `ServerConfig.ManageAuth.CasDoor.WebhookSecret` | supported | ServerConfig/Casdoor webhook | 与 Auth、JWT、ClientSecret 密钥隔离；Webhook 运行时由认证生命周期接入 |
| `ServerConfig.ServerManageAuth` | supported | server-manage auth middleware | 服务管理路由认证容器装配 |
| `ServerConfig.ServerManageAuth.AccessSecret` | supported | server-manage JWT middleware | JWT 签名校验消费 |
| `ServerConfig.ServerManageAuth.AccessExpire` | supported | server-manage JWT middleware | JWT 过期时间消费 |
| `ServerConfig.ServerManageAuth.RefreshSecret` | rejected | server-manage token issuer | servermanage 仅颁发 Access Token，默认必须为空 |
| `ServerConfig.ServerManageAuth.RefreshExpire` | rejected | server-manage token issuer | servermanage 不支持刷新，默认必须为零 |
| `ServerConfig.ServerManageAuth.CasDoor` | supported | server-manage CasDoor middleware | Enable 控制外部配置生命周期 |
| `ServerConfig.ServerManageAuth.CasDoor.Enable` | supported | server-manage CasDoor middleware | ReloadExternalConfigs 和 middleware 装配消费 |
| `ServerConfig.ServerManageAuth.CasDoor.YamlFilePath` | supported | server-manage CasDoor middleware | ReloadConfig 加载指定文件 |
| `ServerConfig.ServerManageAuth.CasDoor.WebhookSecret` | rejected | ServerConfig.Validate | ServerManage 不接入 Casdoor Webhook，非空配置明确拒绝 |
| `ServerConfig.IsWhiteList` | supported | access-control middleware | 白名单开关消费 |
| `ServerConfig.WhiteList` | supported | access-control middleware | 白名单匹配消费 |
| `ServerConfig.TrustedProxies` | supported | REST request handling | Validate 校验 IP/CIDR，请求来源解析消费 |
| `ServerConfig.HMACAuth` | supported | Auth REST/WebSocket middleware + OpenAPI generator | 仅 Auth 用户域读取；服务未实现 IHMACAuthProvider 时不启用 |
| `ServerConfig.HMACAuth.AccessKeyHeader` | supported | Auth REST middleware + OpenAPI generator | 从配置的中性 Header 提取 AccessKey；不读取 query 备用值 |
| `ServerConfig.HMACAuth.TimestampHeader` | supported | Auth REST middleware + OpenAPI generator | 从配置 Header 提取原始时间戳字符串 |
| `ServerConfig.HMACAuth.NonceHeader` | supported | Auth REST middleware + OpenAPI generator | 从配置 Header 提取 nonce，实际消费由服务 Provider 负责 |
| `ServerConfig.HMACAuth.SignatureHeader` | supported | Auth REST middleware + OpenAPI generator | 从配置 Header 提取签名且禁止日志记录 |
| `ServerConfig.HMACAuth.RecvWindowHeader` | supported | Auth REST middleware + OpenAPI generator | 从配置 Header 提取可选接收窗口 |
| `ServerConfig.HMACAuth.MaxInFlight` | supported | ServiceContext HMAC runtime | 限制 HMAC REST 请求体预处理与 REST/WebSocket Hook 在途调用，饱和时在读取 body 前 fail closed；构造期配置，修改后需重启 |
| `ServerConfig.IsLoaclVisit` | supported | access-control middleware | 本地访问控制分支消费 |
| `ServerConfig.RemoteAccessManageAPI` | supported | manage access control | 远程管理 API 访问控制消费 |
| `ServerConfig.MelodyConfigPath` | supported | Melody global config | 非空时 ReloadExternalConfigs 加载 |
| `ServerConfig.ManageStore` | supported | WebServer Manage 控制面 runtime | 只允许出现在 `server.json`；旧配置缺失时补 SQLite 默认值，业务服务配置出现该字段时拒绝启动 |
| `ServerConfig.ManageStore.Driver` | supported | Manage 控制面 action factory | 支持 `sqlite`、`mysql`、`postgres`；未知值拒绝启动 |
| `ServerConfig.ManageStore.Database` | supported | 统一 persistence factory | 新配置 SQLite 默认 `core_manage`；旧 `server.json` 缺字段时兼容历史 `models`；固定网络数据库必填；同一进程的目录、菜单、按钮、角色、权限、管理员主体与主体角色关系共用，重复绑定不同库时启动失败 |
| `ServerConfig.ManageStore.Host` | supported | OLTP adapter | 网络数据库时必填；SQLite 模式忽略 |
| `ServerConfig.ManageStore.Port` | supported | OLTP adapter | MySQL 默认3306，PostgreSQL 默认5432；网络数据库校验 1..65535 |
| `ServerConfig.ManageStore.Username` | supported | OLTP adapter | 网络数据库模式必填 |
| `ServerConfig.ManageStore.Password` | supported | OLTP adapter | AdminView 脱敏，配置合并保留原密码，不得写入日志 |
| `ServerConfig.ManageStore.MaxIdleConns` | supported | OLTP connection pool | 默认 10；不得为负数或超过 MaxOpenConns |
| `ServerConfig.ManageStore.MaxOpenConns` | supported | OLTP connection pool | 默认 50；必须为正数 |
| `ServerConfig.ManageStore.SSLMode` | supported | persistence factory | PostgreSQL TLS 模式，默认 require；本机测试可显式 disable |
| `ServerConfig.ManageStore.SSLRootCert` | supported | PostgreSQL driver | CA 文件路径 |
| `ServerConfig.ManageStore.SSLCert` | supported | PostgreSQL driver | 客户端证书路径，与 SSLKey 同时设置 |
| `ServerConfig.ManageStore.SSLKey` | supported | PostgreSQL driver | 客户端私钥文件路径，不包含私钥正文 |
| `ServerConfig.ManageStore.TimeZone` | supported | PostgreSQL driver | 默认 UTC |
| `ServerConfig.Cluster` | supported | ServiceContext | ApplyDefaults/Validate 并构造 cluster runtime |
| `ServerConfig.Cluster.Mode` | supported | ServiceContext | 决定不创建、自动或强制 cluster runtime |
| `ServerConfig.Cluster.Provider` | supported | cluster factory | 选择 local/etcd/consul/redis provider，未知值拒绝 |
| `ServerConfig.Cluster.NodeName` | rejected | ClusterConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.Cluster.AdvertiseAddress` | supported | membership runtime | 非空时作为服务发现广播地址；否则使用 ServiceContext 创建时捕获的本机地址，REST 监听仍由 Host 决定 |
| `ServerConfig.Cluster.HeartbeatInterval` | supported | membership runtime | heartbeat ticker 构造消费 |
| `ServerConfig.Cluster.HeartbeatTimeout` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.SuspectTimeout` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.InstanceReuseCooldown` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.Claim` | supported | ClusterConfig.Validate、ServiceContext、ClusterProvider | 容器由子字段分别声明支持或拒绝；`AutoMachineID` 与 `MachineIDMax` 已接入 |
| `ServerConfig.Cluster.Claim.AutoMachineID` | supported | ServiceContext + ClusterProvider | true 时在 Snowflake 初始化前通过当前 Provider 申请 MachineID lease，并写回运行时配置 |
| `ServerConfig.Cluster.Claim.AutoDataCenterID` | rejected | ClusterConfig.Validate | true 返回 not implemented |
| `ServerConfig.Cluster.Claim.MachineIDMax` | supported | machine ID claim | claim 范围构造消费 |
| `ServerConfig.Cluster.Claim.DataCenterIDMax` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.Claim.ConflictPolicy` | rejected | ClusterConfig.Validate | 非固定兼容策略返回 not implemented |
| `ServerConfig.Cluster.Discovery` | rejected | ClusterConfig.Validate | 任一 discovery 能力启用都在启动前拒绝 |
| `ServerConfig.Cluster.Discovery.Seeds` | rejected | ClusterConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.Cluster.Discovery.Multicast` | rejected | ClusterConfig.Validate | true 返回 not implemented |
| `ServerConfig.Cluster.Discovery.MDNS` | rejected | ClusterConfig.Validate | true 返回 not implemented |
| `ServerConfig.Cluster.Shard` | rejected | ClusterConfig.Validate | 任一 shard 策略配置都在启动前拒绝 |
| `ServerConfig.Cluster.Shard.MissingKeyPolicy` | rejected | ClusterConfig.Validate | 非默认值返回 not implemented |
| `ServerConfig.Cluster.Shard.EmptyCandidatePolicy` | rejected | ClusterConfig.Validate | 非默认值返回 not implemented |
| `ServerConfig.Cluster.Shard.KeyPriority` | rejected | ClusterConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.Cluster.Services` | rejected | ClusterConfig.Validate | 非空 service shard map 返回 not implemented |
| `ServerConfig.Cluster.KeyedRouteHints` | supported | router/cluster | TestClusterConfig_KeyedRouteHints, TestServiceResolver_KeyedRouteHints |
| `ServerConfig.Cluster.Providers` | supported | cluster factory | provider 容器按 Provider 选择并验证子配置 |
| `ServerConfig.Cluster.Providers.Etcd` | supported | EtcdProvider | factory 透传 endpoints/prefix/TTL 并关闭 client |
| `ServerConfig.Cluster.Providers.Etcd.Endpoints` | supported | EtcdProvider | clientv3 客户端构造消费，强制模式缺失时拒绝 |
| `ServerConfig.Cluster.Providers.Etcd.Prefix` | supported | EtcdProvider | factory 透传至 node/service/claim key 构造 |
| `ServerConfig.Cluster.Providers.Etcd.TTL` | supported | EtcdProvider | lease grant 和 keepalive 消费 |
| `ServerConfig.Cluster.Providers.Consul` | supported | ConsulProvider | factory 依 Provider 构造并关闭 client |
| `ServerConfig.Cluster.Providers.Consul.Address` | supported | ConsulProvider | Consul client 构造消费 |
| `ServerConfig.Cluster.Providers.Consul.Prefix` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.Providers.Consul.TTL` | rejected | ClusterConfig.Validate | 仅允许固定兼容值，自定义值拒绝 |
| `ServerConfig.Cluster.Providers.Redis` | supported | RedisProvider | factory 透传 Redis 连接、前缀和租约配置并关闭 client |
| `ServerConfig.Cluster.Providers.Redis.Addr` | supported | RedisProvider | Redis client 构造消费，强制模式缺失时拒绝 |
| `ServerConfig.Cluster.Providers.Redis.DB` | supported | RedisProvider | Redis DB 选择消费 |
| `ServerConfig.Cluster.Providers.Redis.Prefix` | supported | RedisProvider | 节点、槽位、服务索引和 Watch Stream 键前缀 |
| `ServerConfig.Cluster.Providers.Redis.TTL` | supported | RedisProvider | 节点、索引和 MachineID 槽位租约时长 |
| `ServerConfig.Transport` | supported | ServiceContext | ApplyDefaults/Validate 并构造 TransportSelector |
| `ServerConfig.Transport.Internal` | supported | TransportSelector | grpc/http 主协议选择，其他值拒绝 |
| `ServerConfig.Transport.Fallback` | supported | TransportSelector | grpc/http 降级顺序，其他值拒绝 |
| `ServerConfig.Transport.MaxRetries` | supported | ServiceContext transport retry | 请求重试计数消费 |
| `ServerConfig.Transport.RetryDelay` | supported | ServiceContext transport retry | 请求重试间隔消费 |
| `ServerConfig.Transport.HTTP` | rejected | TransportConfig.Validate | Enable 容器不是协议选择入口，启用时拒绝 |
| `ServerConfig.Transport.HTTP.Enable` | rejected | TransportConfig.Validate | true 返回 not implemented，改用 Internal/Fallback |
| `ServerConfig.Transport.QUIC` | rejected | TransportConfig.Validate | 任一 QUIC 启用或文件配置都拒绝 |
| `ServerConfig.Transport.QUIC.Enable` | rejected | TransportConfig.Validate | true 返回 not implemented |
| `ServerConfig.Transport.QUIC.CertFile` | rejected | TransportConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.Transport.QUIC.KeyFile` | rejected | TransportConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.Transport.GRPC` | supported | gRPC transport | Port、message size 和安全配置由 client/server 构造消费 |
| `ServerConfig.Transport.GRPC.Port` | supported | gRPC server、NodeInfo、ServiceResolver | 0 按 HTTP Port 派生；显式值允许 1..65535 |
| `ServerConfig.Transport.GRPC.MaxRecvMsgSize` | supported | gRPC transport | ApplyDefaults 保留自定义值并透传构造器 |
| `ServerConfig.Transport.GRPC.MaxSendMsgSize` | supported | gRPC transport | ApplyDefaults 保留自定义值并透传构造器 |
| `ServerConfig.Transport.GRPC.RPCTimeout` | supported | gRPC client | 未设 ctx.Deadline 时覆盖默认 RPC 超时（默认 2s） |
| `ServerConfig.Transport.GRPC.ClientPoolSize` | supported | gRPC client pool | 每端点连接槽位数（0=环境变量或1，最大64） |
| `ServerConfig.Transport.GRPC.HealthCacheTTL` | supported | gRPC HealthPayload | 服务健康检查正向结果缓存 TTL（0=环境变量或2s） |
| `ServerConfig.Transport.GRPC.Security` | supported | gRPC client/server | 按 Mode 构造标准 transport credentials 或委托 mesh |
| `ServerConfig.Transport.GRPC.Security.Mode` | supported | TransportConfig.Validate、gRPC client/server | insecure/tls/mtls/mesh；外部发现默认 mtls |
| `ServerConfig.Transport.GRPC.Security.CAFile` | supported | gRPC client/server TLS | tls/mtls 加载 CA；缺失或无效时启动失败 |
| `ServerConfig.Transport.GRPC.Security.CertFile` | supported | gRPC client/server TLS | mtls 加载服务证书；缺失或无效时启动失败 |
| `ServerConfig.Transport.GRPC.Security.KeyFile` | supported | gRPC client/server TLS | mtls 加载私钥；缺失或无效时启动失败 |
| `ServerConfig.Transport.GRPC.Security.ServerName` | supported | zrpc client TLS | 固定名称或 `{service}` 动态目标服务名校验 |
| `ServerConfig.RouteCache` | supported | ServiceContext | 规范化配置并创建服务级 RouteCacheManager |
| `ServerConfig.RouteCache.Mode` | supported | RouteCacheManager | 默认 local；shared 要求 Redis 与 EventBridge 外部失效订阅同时就绪；旧 off 兼容规范化为 local |
| `ServerConfig.RouteCache.TTL` | supported | RouteCacheManager | 作为路由未显式指定时的默认 TTL |
| `ServerConfig.RouteCache.L1` | supported | RouteCacheManager | 使用成熟 LRU 管理本地序列化缓存，按条目数与字节预算双重淘汰 |
| `ServerConfig.RouteCache.L1.MaxEntries` | supported | RouteCacheManager | 0 按自动字节预算/4 KiB 解析，上限 10000；非零时显式限制条目数 |
| `ServerConfig.RouteCache.L1.MaxValueBytes` | supported | RouteCacheManager | 默认 1 MiB；超限响应不写入 L1/L2/L3 |
| `ServerConfig.RouteCache.L1.MaxBytes` | supported | RouteCacheManager | 0 按有效内存 2% 自动解析为进程级 16–256 MiB 总预算；非零时使用显式值 |
| `ServerConfig.RouteCache.L1.Limit` | supported | RouteCacheManager | 废弃兼容字段，映射到 MaxEntries；新配置不应再使用 |
| `ServerConfig.RouteCache.L2` | supported | RouteCacheManager | 可选装配服务隔离的纯 Badger TTL 缓存 |
| `ServerConfig.RouteCache.L2.Enable` | supported | RouteCacheManager | true 时创建并在服务关闭时关闭 Badger L2 |
| `ServerConfig.RouteCache.L2.Path` | supported | BadgerL2 | 作为服务哈希子目录的根路径 |
| `ServerConfig.RouteCache.L2.MaxBytes` | supported | BadgerL2 | 写入前根据 Badger LSM/vlog 大小执行容量保护 |
| `ServerConfig.RouteCache.L2.CorruptionPolicy` | supported | BadgerL2 | fail 保留现场；显式 reset 才清空并重建 |
| `ServerConfig.RouteCache.Redis` | supported | RouteCacheManager/RedisL3 | 仅 shared 模式消费，使用 go-zero Redis 客户端 |
| `ServerConfig.RouteCache.Redis.Addr` | supported | RedisL3 | shared 默认要求非空并在启动时 Ping；不可用时按 OnUnavailable 处理 |
| `ServerConfig.RouteCache.Redis.Password` | supported | RedisL3 | 透传 go-zero RedisConf.Pass，不得写入日志 |
| `ServerConfig.RouteCache.Redis.DB` | rejected | RouteCacheConfig.Validate | go-zero Redis adapter 不消费 DB；仅允许 0，防止配置静默失效 |
| `ServerConfig.RouteCache.Redis.Prefix` | supported | RedisL3 | 作为所有共享缓存键的显式前缀 |
| `ServerConfig.RouteCache.Redis.OnUnavailable` | supported | RouteCacheManager | fail 默认阻止启动；显式 bypass 关闭 L1/L2/L3 全部缓存层 |
| `ServerConfig.AuthRevocation` | supported | ServerConfig/AuthRevocationManager | 配置层规范化；Casdoor 启用后由服务级撤销管理器消费 |
| `ServerConfig.AuthRevocation.Mode` | supported | AuthRevocationConfig.Validate | 仅接受 local/shared；shared 强制要求 Redis |
| `ServerConfig.AuthRevocation.BadgerPath` | supported | AuthRevocationManager | local 权威存储或 shared 已确认快照目录 |
| `ServerConfig.AuthRevocation.Redis` | supported | AuthRevocationManager | 仅 shared 模式消费，使用 go-zero Redis 客户端 |
| `ServerConfig.AuthRevocation.Redis.Addr` | supported | AuthRevocationConfig.Validate | shared 且 Casdoor 启用时必须非空 |
| `ServerConfig.AuthRevocation.Redis.Password` | supported | AuthRevocationManager | 透传 go-zero RedisConf.Pass，不得写入日志 |
| `ServerConfig.AuthRevocation.Redis.Prefix` | supported | AuthRevocationManager | 撤销状态、幂等事件和世代键命名空间 |
| `ServerConfig.RuntimeObservability` | supported | runtime aggregator | ApplyDefaults/Validate；Mode off/prometheus |
| `ServerConfig.RuntimeObservability.Mode` | supported | runtime aggregator | off 默认；prometheus 需 QueryURL |
| `ServerConfig.RuntimeObservability.QueryURL` | supported | runtime aggregator | 仅查询端；AdminView 脱敏，不进日志 |
| `ServerConfig.RuntimeObservability.QueryTimeout` | supported | runtime aggregator | 默认 3s |
| `ServerConfig.RuntimeObservability.MaxConcurrentQueries` | supported | runtime aggregator | 默认 4，上限 32 |
| `ServerConfig.RuntimeObservability.CacheTTL` | supported | runtime aggregator | 默认 5s 合并相同窗口查询 |
| `ServerConfig.MQ` | supported | ServiceContext | ApplyDefaults/Validate 并按 Mode 创建和关闭 MQManager |
| `ServerConfig.MQ.Mode` | supported | ServiceContext | 决定不创建、自动或强制 MQ runtime |
| `ServerConfig.MQ.Provider` | supported | MQ factory | 选择内建或注册 factory，未实现 provider 拒绝 |
| `ServerConfig.MQ.Usage` | supported | MQManager/EventBridge | event-stream 装配消费，其他 usage 启用时拒绝 |
| `ServerConfig.MQ.RequestReply` | rejected | MQConfig.Validate | 容器仅保留 inactive 默认，Enable 时拒绝 |
| `ServerConfig.MQ.RequestReply.Enable` | rejected | MQConfig.Validate | true 返回 not implemented |
| `ServerConfig.MQ.RequestReply.Timeout` | rejected | MQConfig.Validate | 仅固定 inactive 兼容值，自定义值拒绝 |
| `ServerConfig.MQ.Retry` | rejected | MQConfig.Validate | 容器仅保留 inactive 默认，Enable 时拒绝 |
| `ServerConfig.MQ.Retry.Enable` | rejected | MQConfig.Validate | true 返回 not implemented |
| `ServerConfig.MQ.Retry.RetryCount` | rejected | MQConfig.Validate | 仅固定 inactive 兼容值，自定义值拒绝 |
| `ServerConfig.MQ.Retry.InitialDelay` | rejected | MQConfig.Validate | 仅固定 inactive 兼容值，自定义值拒绝 |
| `ServerConfig.MQ.Retry.MaxDelay` | rejected | MQConfig.Validate | 仅固定 inactive 兼容值，自定义值拒绝 |
| `ServerConfig.MQ.DeadLetter` | rejected | MQConfig.Validate | 容器仅保留 inactive 默认，Enable 时拒绝 |
| `ServerConfig.MQ.DeadLetter.Enable` | rejected | MQConfig.Validate | true 返回 not implemented |
| `ServerConfig.MQ.DeadLetter.Topic` | rejected | MQConfig.Validate | 仅固定 inactive 兼容值，自定义值拒绝 |
| `ServerConfig.MQ.Switch` | rejected | MQConfig.Validate | 容器仅保留 inactive 默认，动态切换配置拒绝 |
| `ServerConfig.MQ.Switch.AllowDynamicSwitch` | rejected | MQConfig.Validate | true 返回 not implemented |
| `ServerConfig.MQ.Switch.Strategy` | rejected | MQConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.MQ.Switch.TargetProvider` | rejected | MQConfig.Validate | 非空值返回 not implemented |
| `ServerConfig.MQ.Switch.DualWriteDuration` | rejected | MQConfig.Validate | 非零值返回 not implemented |
| `ServerConfig.MQ.Switch.RollbackOnFailure` | rejected | MQConfig.Validate | 显式配置指针值作为动态切换能力拒绝 |
| `ServerConfig.MQ.RedisStream` | supported | RedisStream provider | factory 透传连接参数并由 MQManager 关闭 |
| `ServerConfig.MQ.RedisStream.Addr` | supported | RedisStream provider | Redis client 构造消费 |
| `ServerConfig.MQ.RedisStream.DB` | supported | RedisStream provider | Redis DB 选择消费 |
| `ServerConfig.MQ.RedisStream.Prefix` | supported | RedisStream provider | stream key/subject 构造消费 |
| `ServerConfig.MQ.RedisStream.CommandPoolSize` | supported | Redis Provider 命令client | 零值8；owner/ACK/发布/生命周期和非阻塞Lua共用有限命令池；PoolSize=MaxActiveConns，负数/超int32拒绝 |
| `ServerConfig.MQ.RedisStream.BlockingReadPoolSize` | supported | Redis Provider 阻塞读client | 零值16；仅现有阻塞XREADGROUP，超过预算排队；不按CPU或每订阅增池 |
| `ServerConfig.MQ.RedisStream.ClientName` | supported | RedisStream provider | factory/池构造为 Redis ClientName 附带 :cmd/:blk 后缀，含空白字符拒绝 |
| `ServerConfig.MQ.RedisStream.DefaultShard` | supported | routed RedisStream provider | 指向默认与 ownership home 分片；多分片缺失或不存在于 Shards 时拒绝 |
| `ServerConfig.MQ.RedisStream.Shards` | supported | routed RedisStream provider | 按精确/前缀/默认路由到多 Redis 实例并校验跨进程指纹与 DLQ 同分片 |
| `ServerConfig.MQ.NATSJetStream` | supported | NATS JetStream provider | factory 透传连接参数并由 MQManager 关闭 |
| `ServerConfig.MQ.NATSJetStream.URL` | supported | NATS JetStream provider | NATS 连接构造消费 |
| `ServerConfig.MQ.NATSJetStream.StreamPrefix` | supported | NATS JetStream provider | stream/subject 命名消费 |
| `ServerConfig.MQ.NATSJetStream.DurablePrefix` | supported | NATS JetStream provider | durable consumer 命名消费 |
| `ServerConfig.MQ.Kafka` | supported | Kafka/Redpanda provider | factory 透传连接参数并由 MQManager 关闭（支持 kafka/redpanda） |
| `ServerConfig.MQ.Kafka.Brokers` | supported | Kafka/Redpanda provider | 种子节点列表，Mode=on 时校验非空并连接 |
| `ServerConfig.MQ.Kafka.Prefix` | supported | Kafka/Redpanda provider | Topic 命名前缀，默认 digitalway-core |
| `ServerConfig.MQ.Kafka.DefaultPartitions` | supported | Kafka/Redpanda provider | 自动建 Topic 默认分区数（默认 24，负数拒绝） |
| `ServerConfig.MQ.Kafka.ReplicationFactor` | supported | Kafka/Redpanda provider | 副本因子，0 按 min(3,len(brokers)) 自动推断 |
| `ServerConfig.MQ.Kafka.ProducerLinger` | supported | Kafka/Redpanda provider | 生产者批量攒批延迟（默认 1ms） |
| `ServerConfig.MQ.Kafka.MaxMessageBytes` | supported | Kafka/Redpanda provider | 单批最大字节数（默认 8MiB） |
| `ServerConfig.MQ.Kafka.FetchMaxBytes` | supported | Kafka/Redpanda provider | 消费者单次拉取最大字节数（默认 16MiB，负数拒绝，支持 CORE_MQ_KAFKA_FETCH_MAX_BYTES 覆盖） |
| `ServerConfig.MQ.Kafka.FetchMaxPartitionBytes` | supported | Kafka/Redpanda provider | 消费者单分区单次拉取最大字节数（默认 1MiB，负数拒绝，支持 CORE_MQ_KAFKA_FETCH_MAX_PARTITION_BYTES 覆盖） |
| `ServerConfig.MQ.Kafka.FetchMaxWait` | supported | Kafka/Redpanda provider | 消费者 Broker 长轮询最大等待时间（默认 500ms，范围 [10ms, int32 max ms]，负数或 <10ms 拒绝，支持 CORE_MQ_KAFKA_FETCH_MAX_WAIT 覆盖） |
| `ServerConfig.MQ.Kafka.MaxConcurrentFetches` | supported | Kafka/Redpanda provider | 消费者最大并发 fetch 请求数（默认 0 表示按活跃 broker 自适应无上限，显式正整数为全局上限，负数拒绝，支持 CORE_MQ_KAFKA_MAX_CONCURRENT_FETCHES 设为正整数或 auto/unbounded 覆盖） |
| `ServerConfig.MQ.Kafka.OwnedMaxBufferedMessages` | supported | Kafka/Redpanda ownership | 归属消费本地高水位最大缓存消息数（默认 8192，负数拒绝） |
| `ServerConfig.MQ.Kafka.OwnedMaxBufferedBytes` | supported | Kafka/Redpanda ownership | 归属消费本地高水位最大缓存估算字节数（默认 64MiB，负数拒绝） |
| `ServerConfig.MQ.Kafka.OwnershipRedisAddr` | supported | Kafka/Redpanda ownership | 持续归属租约 Redis 地址（未填自动继承 Cluster.Providers.Redis） |
| `ServerConfig.MQ.Kafka.OwnershipRedisDB` | supported | Kafka/Redpanda ownership | 持续归属租约 Redis DB |
| `ServerConfig.MQ.RabbitMQ` | rejected | MQ factory | 未注册同名自定义 factory 时返回 not implemented |
| `ServerConfig.MQ.RabbitMQ.URL` | rejected | MQ factory | 内建 RabbitMQ provider 未实现，启用时拒绝 |
| `ServerConfig.MQ.RabbitMQ.Exchange` | rejected | MQ factory | 内建 RabbitMQ provider 未实现，启用时拒绝 |
| `ServerConfig.MQ.RocketMQ` | rejected | MQ factory | 未注册同名自定义 factory 时返回 not implemented |
| `ServerConfig.MQ.RocketMQ.NameServers` | rejected | MQ factory | 内建 RocketMQ provider 未实现，启用时拒绝 |
| `ServerConfig.MQ.RocketMQ.Group` | rejected | MQ factory | 内建 RocketMQ provider 未实现，启用时拒绝 |
| `ServerConfig.Cluster.IdentityFile` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.Cluster.IdentityMode` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.Cluster.InstanceID` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.LocalPath` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Provider` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Namespace` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Epoch` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.LocalDevelopment` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.ReservationWindow` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.StartupTimeout` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Etcd` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Etcd.Endpoints` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Etcd.Prefix` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Etcd.TTL` | rejected | IDGeneratorConfig.Validate | 非零值拒绝；编号绑定不能挂发现租约 |
| `ServerConfig.IDGenerator.Providers.Consul` | rejected | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Consul.Address` | rejected | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Consul.Prefix` | rejected | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Consul.TTL` | rejected | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Redis` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Redis.Addr` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Redis.DB` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Redis.Prefix` | supported | stable identity runtime | 显式 stable 模式配置校验；identity 权威、持久锁和生成时间保护测试 |
| `ServerConfig.IDGenerator.Providers.Redis.TTL` | rejected | IDGeneratorConfig.Validate | 非零值拒绝；编号绑定不能挂发现 TTL |

## v1.4.4：可靠消费运行时选项

这些是启动组合根的 Go 选项，不增加 MQ JSON 默认值；MQ 仍缺省 off。

| 选项/能力 | Redis Streams | NATS JetStream | 校验及边界 |
| --- | --- | --- | --- |
| `Subscription.SharedKeys` / `ReliableSubscribeOptions.SharedKeys` | 显式支持 | 明确拒绝 | 零值保留单主题 owner；true 要求可靠、Subject、逻辑组，禁止 Broadcast |
| `Subscription.KeyConcurrency` | 每实例有界 worker；默认1 | >1 拒绝 | SharedKeys=false 的 >1 仅 owner 内并发，不能推断跨实例 |
| `Subscription.Prefetch` → `Count` | 共享组 PEL 预算 | SharedKeys 不支持 | 仅共享模式可非零，负值拒绝；零取4*N、至少N，再受更小MaxAckPending限制；有效W跨副本一致、持久冻结 |
| `SharedKeyReliableMQProvider` | 有序、fenced ACK、有限预取声明 | 不声明 | Manager及Bridge启动校验，不能静默降级 |
| Shared 模式在线 Provider 切换 | 拒绝 | 拒绝 | 建立要求后 SetCurrent/BeginSwitch 拒绝；新上下文维护迁移 |

存量 PEL、旧新版本及回退边界见[共享消费指南](archive/SHARED_KEY_RELIABLE_CONSUMPTION_2026-10-20.md)。

## v1.4.6持续归属是显式Go能力合同

本轮不新增ServerConfig JSON开关。通过 [ownership.Manifest/OwnedSubscription](SCOPED_EVENT_OWNERSHIP_GUIDE.md) 声明scope、原subject/group、有限键目录/预算和时限，经ServiceEventBridge→MQManager→Provider校验；正常启动不自动Provision/Bind/Recover。Redis支持，NATS/无MQ拒绝。复用命令8/阻塞16池预算，不按每scope创建client，不改变生命周期容量/回收配置。

## 原SharedKeys组同键批量能力

| 入口/能力 | Redis Streams | NATS JetStream | 边界 |
| --- | --- | --- | --- |
| SubscribeSharedKeyBatchEvent / SharedKeyBatchReliableMQProvider | 显式支持 | 明确拒绝 | 无新JSON配置；MaxBatch1..64，不等凑批，不改变有效W和每实例N |
| 批量与旧单条滚动 | 原SharedKeys组保留 | 不支持 | 不同进程可混跑，同进程同subject形状冲突拒绝；批界可变化，原ID幂等 |
| 批量自动DLQ MaxDeliveries>0 | 明确拒绝 | 不支持 | 不猜批内失败归责，旧单条有限重试/DLQ保持 |
| 原生命周期/安全回收 | 沿原必需组/容量/保留/成功ACK | 不扩展 | 不清PEL、重建组、重置游标或改observe |

固定观测名称及真实验证见[批量指南](archive/SHARED_KEY_BATCH_DELIVERY_2026-11-23.md)。
