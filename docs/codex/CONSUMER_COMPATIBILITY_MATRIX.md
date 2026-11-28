# Core 消费方兼容性矩阵

初始证据采集于 2026-07-13，v1 候选刷新于 2026-09-06。commit 用于复现**已提交树**中的锁定，不代表自动跟随。脏工作树中的未提交 `go.mod` 不得写入「Core 锁定」列，只能作为旁注。

| 消费方 | 本地 commit | 工具链 | Core 锁定 | 状态 | Smoke |
| --- | --- | --- | --- | --- | --- |
| bitzoom | `4b2b18a8298d47ec1edd3f8dabd1d7c086a2d49c` | Go 1.26.6 | 候选 `v0.0.248-0.20260906080609-e7cf45a7e9db` | 当前重构消费方；已迁移 gRPC/full-e4 | 临时 archive 中 bootstrap + contract 行为测试、全仓 Go 编译通过；未修改消费方工作区 |
| 旧 Go 后端 `digitalwayhk/futures` | `203ff8eda53a9691d9409d3ee32aa5868fa1d61f` | Go 1.26.1 | `v0.0.247` | 已退役，历史记录 | 2026-07 历史 smoke 使用临时 `go.work` 指向当时的候选 Core，覆盖 gateway/worker 行为与 services 根包编译 |
| omni-flow-ai/grok | `6865e7c497b76ffd883d56998f2db4669f9c02be` | backend Go 1.24.1 | not-applicable | backend `go.mod` 不依赖 core | 在 core 发布门禁中不运行；由该项目自身构建验证 |
| ops-ai | `78499df57832577ac0358b7137f0ee39cf9db135` | Node/TypeScript | not-applicable | 当前仓库无 Go module/core 依赖 | 在 core 发布门禁中不运行；执行其自身 agent/build 流程 |
| ai-ops-platform（提交态） | `a64a3bbf03a014dd0b520f1bf55ab1caa20aaecd` | Go 1.26.0 | `v0.0.247`（`git show a64a3bb:go.mod`） | 可选兼容参考，非当前 ops-ai；可从该 commit 复现 | 仅在仓库恢复为活动消费方后运行其 Go smoke |
| ai-ops-platform（脏工作树旁注） | 同上 HEAD，但 `go.mod`/`go.sum` 等未提交 | Go 1.26.0 | 工作树曾出现未提交 `v0.0.248-0.20260611104225-b17bfabcd8af`；**不可**与上列 commit 同时当作已提交锁定 | 非生产证据；仅说明本地漂移，不得作为发布锁定 | 不作为 core 发布门禁通过条件 |

生产消费方必须使用 tag 或精确 commit。移动开发分支只用于临时验证，不得写入生产锁定列。

## v1.18.0：安全加固、Manage 请求池隔离与 OLTP 事务边界

`v1.18.0` 为加性 MINOR 发布（新增 `types.SearchItem.ValidateWhere` / `ValidateSort`、`WhereItem.Validate` 与 Manage 路由 `Clean()`），主要修复管理端读写请求池并发隔离（含兼容消费方 `NewView(nil)`/`NewSearch(nil)` 包装路由首次 `New(owner)` 就地绑定、`Search.New` 延迟 `ModelList` 获取与 `ToSearchItem`/`vsTops`/`ModelList` 空保护）、OLTP 事务边界、路由器/缓存与运行时并发安全问题；消费方升级需核对以下三项收紧边界：

1. **OLTP 事务内禁止隐式建表 DDL**：`MySQL.HasTable` 在活动事务内遇到缺失表直接报错，不再触发会导致隐式提交的 `CREATE TABLE` / `AutoMigrate`。消费方服务启动入口及数据库相关单测夹具必须在开启业务事务前完成 `EnsureStorage()` 建表初始化。
2. **Manage 查询入参前置防注入校验**：`manage.Search.Validation` 已前置执行 `ValidateWhere()` / `ValidateSort()` 白名单检查并拒绝 `WhereList` / `SortList` 中的 `null` 元素，非法运算符、注入表达式与未闭合括号会在进入 `Search.Do()` 前统一返回 `400 ErrorKindValidation`。
3. **控制面鉴权与本地 Token 边界**：`AIProvider`（含 `AILLMChatCompletions`）、`RuntimeTopology` 与 `RuntimeService` 已统一启用 `WithAuth(true)`；`TestToken` 在未携带授权时仅允许本机回环地址访问（不受 `RemoteAccessManageAPI` 放行）。

验证情况：已在 GCP 隔离验证环境中通过 `go.mod replace` 对 `bitzoom` 执行全仓库非 `docs/` 包编译检查以及 `position-service/api/manage` 真实 MySQL 与单元测试复验（核心与管理端回归全部通过），未修改消费方仓库工作区；跨 `v1.11.0 -> v1.17.1` 上游 `ToSearchItem` 列名映射及消费方单测缺省 `EnsureStorage()` 等属于消费方侧适配事项，已在本次发布归因中明确界定。

## v1.17.1：gRPC 预排空（Pre-Drain）

`ServiceContext.PrepareGRPCDrain(ctx, handoff)` 是面向 Redis stable 与 legacy `AutoMachineID` 服务的显式加性能力，用于容器优雅摘流而不改变既有默认停机路径。调用前须保证传入带 deadline 且剩余时间严格大于 `handoff` 的上下文、服务处于运行期、使用标准 `transport/grpc.Server` 且不存在进行中的 Provider 迁移。触发后同步将 gRPC 健康切为 `NOT_SERVING`、停止成员心跳并原子摘除 Redis 发现记录，同时保留持久 `owners` 世代键或 legacy `slots` 编号槽位直至后续 `SetRunState(false)` 清理。等待 `handoff` 窗口后再进入 `GracefulStop` 排空已受理 RPC；等待超时仅返回错误且不强杀在途 RPC，消费方可使用原 `handoff` 与新预算幂等重试，更换 `handoff` 将被拒绝。

| 适用与验证路径 | 说明 | 验证范围 |
| --- | --- | --- |
| Redis stable / legacy `AutoMachineID` 节点预排空 | Bitzoom Trades 维护入口 `POST /prepare-grpc-drain` 显式调用 `sc.PrepareGRPCDrain`；普通 Local、etcd、Consul 与固定 MachineID 路径明确拒绝并维持既有行为 | Core `pkg/server/cluster`、`pkg/server/transport/grpc`、`pkg/server/router` 全量与 `-race` 测试覆盖 RESP2 Redis 桩、端到端在途 RPC 超时重试、并发停机唤醒及既有接口兼容检查 |

## v1.17.0 候选：Redis legacy 就绪与只读预检改选

`ServiceContext.CallServiceUseApiWithPreSendReselect` 是显式新增的只读入口，按发布策略评估为 MINOR。既有 `CallServiceUseApi`、写路由、显式实例和 keyed owner 继续使用原入口。只有业务请求尚未发送、首选端点传输预检失败且上下文仍有效时，才从同一发现快照最多预检一个不同物理端点。业务拒绝、发送后的传输错误和超时均沿原调用返回。本轮无需变更配置、发现 payload、Redis TTL 或持久格式。Redis legacy `AutoMachineID` 启动修复沿用原子竞争和实例围栏。stable 身份与其他 Provider 沿用既有启动契约。

| 支持的 Bitzoom 路径 | 精确业务提交 | 该提交原锁定 | 候选验证 |
| --- | --- | --- | --- |
| Trades 深度读副本 | `ec65543cb531a9af82eef0c0a63f87845ea3e546` | Core v1.16.1 | 真 MySQL 锁表时普通 Redis 发现不含候选，旧 owner 正常。同 DNS 和固定 IP 两轮解锁后各一次首次公告，真实 REST、mTLS gRPC 和原盘口通过。初始化中 SIGTERM 无公告，运行中 SIGTERM 正常释放，SIGKILL 按 TTL 过期。 |
| Pricing 盘口读取与采样 | `e80f1950cfa54cdf106eb674dfbeeb92e8d96591` | Core v1.15.0 | 两个长驻进程的四个观察槽共 12 条唯一实际样本。C 提交全部样本，两个目标槽中 C 有逐市场单槽键读取，A 有覆盖该槽的期间范围读且无单槽键读取或提交。两端真实 gRPC 夹具验证健康单次发送和已发送后的错误、超时不改投。 |

验证使用 Core 源码树 `9421639e44c6f200c91135eebd6b106a4b707770`，由 `5d40b1a651c923808beada7b415bc090e28803cd`、`f49e3273b347c5f3649f5245e9584cb036637477` 和 `02bf6b1c7680ed5ab9c0a0a1de3a7ad98c854f11` 组合。消费方仅在隔离归档中替换 vendor 内 Core，原锁文件逐字保留。正式模块锁定、实际镜像和 Full-E4 仍须按各精确版本复验。首次让两份 Pricing 同时初始化空投影时，A 遇 MySQL 1213 并退出，原件单独保留。双冷启动并发恢复仍需独立验证，滚动方案采用已就绪存储并串行启动。

滚动时至少保留一个健康读副本。逐副本确认新实例通过普通发现、REST、mTLS gRPC 和真实盘口读取，再替换下一副本。隐藏占位期间启动旧软件，在尝试同一自动编号槽时可能报冲突。回退先确认候选进程停止且原槽位已清除，再启动旧版。硬中断留下的占位应等其现有 TTL 自然过期。禁止手工删键、缩短 TTL 或同时替换所有读节点。

## v1.16.1 Manage 查询隔离

旧 `digitalwayhk/futures` 已停止使用，其固定 smoke 自本轮退出发布门槛。历史提交在 v1.16.0 和本轮源码候选上均因先前获批退役的 `RunIp` 编译失败，保留原失败结论。Bitzoom 及同名的前端仓库是独立项目。

第一批仅含 Bitzoom Trades 和 Positions。业务提交 `062513d7f5e46b0d227ec0b2612021f27d849134` 的已提交依赖为 Core v1.15.0。在临时源码副本以 Core `095008e56f93e57b469a3a0696d4a3f555d52032` 验证已注册 Manage 的真 MySQL 冷池并发、复用、跨市场主子表和同修订仓位风险，连续三轮 race 通过。

正式 Core 标签可下载后，两服务须在实际业务提交中锁定正式模块，复跑真库用例，按镜像 digest 与部署清单核验 Full-E4 原单。Funds 属第二批，独立接线、锁定和复验冷账头、账腿、`Entries.CreatedAt` 排序及分页。正式依赖接入与部署复验当前均未执行。

## v1.8.1 归属WS退出竞态（2026-11-02）

兼容修复，无新增生产API、配置、manifest或卷格式；内部白名单预期拒绝从误报500修正为Forbidden403，权限范围不变并保留errors.Is。v1.8.0消费方直接升级并重新执行真实进程退出race。仍保留v1.8.0固定→动态维护迁移和禁止混跑/直接降回固定状态的边界，不清消息/PEL/sequence/SQL fence。权威skill已更新；Core真实Redis/MySQL/多进程/WS与消费方接入验收分开，Bitzoom/Full-E4由消费方后续执行，当前NOT_RUN。详见[专项记录](archive/OWNERSHIP_WS_SHUTDOWN_RACE_2026-11-02.md)。

## v1.7.1 跨进程菜单发现（2026-11-02）

修复菜单发现与 ServerManage 内部入站限制冲突；仅内部传输识别的菜单元数据操作，不增加 HTTP/API 认证例外、配置或卷格式。逐副本一致性校验保持，所有被发现节点都需要升级。Core真实双进程 mTLS、SQLite菜单保存/搜索/重启与拒绝边界已验证；Full-E4 消费版本、实际部署和真实账号浏览器验收另行记录，不以Core测试替代。基于v1.7.0，v1.6.x消费方还须核对v1.7.0存储共享行为变化，不能把本次协议修复当作整个升级的业务验收。详见[修复记录](archive/INTERNAL_MENU_SNAPSHOT_FIX_2026-11-02.md)。

## v1.6.4 后台选批范围与重复工作（2026-10-31）

[发布说明](archive/RELEASE_V1_6_4_2026-10-31.md)与[原件/指标](archive/WRITE_BEHIND_SELECTION_CONTENTION_2026-10-31.md)。原FIFO/1ms/可靠刷盘及版本、预算、未知、接管与顺序边界保持；无新API、配置、磁盘key、格式或StoreID变化。既有mode原字节不变，ScopeTarget变更推进Badger提交版本；绑定前冷核验、重开重建缓存。已执行Core合成原卷旧→新、新→旧新PID核验，不能推断允许不识别有界状态的旧版回退或同卷混跑。权威skill已更新，消费方旧模块软链/复制须同步。选批成本下降但Save P99未一致改善，Mac异常与既有硬杀恢复FAIL保留；消费方接入/UAT/Full-E4容量NOT_RUN，不改上表历史锁定。

## v1.6.3 前台空组核验（2026-10-31）

[发布说明](archive/RELEASE_V1_6_3_2026-10-31.md)。无需新配置，公共API、policy和卷格式不变；保留事务/版本/顺序与清理保护。权威skill已更新，消费方复制或旧模块链接需同步。独立进程旧算法→新算法→旧算法兼容验证不等于允许不识别有界状态的旧版本打开卷。分散跨组负载未见一致提速，既有Badger偶发恢复失败仍保留；消费方接入/UAT/容量NOT_RUN。

## v1.6.2 有界本地确认与前台公平提交（2026-10-31）

[发布说明](archive/RELEASE_V1_6_2_2026-10-31.md)与[实施证据](archive/WRITE_BEHIND_BATCH_CONFIRMATION_2026-10-31.md)。原ReliableWriteStore/UseWriteBehindWithFailureHandler入口及配置保持；有界结果按预算可靠分块，元数据复用原FIFO提交器，SQL/handler在外。成功块才更新计数及hook，失败块/旧版本/未知与组首合同不变。仅增加只读本地事务观测，不改持久格式和policy指纹；原卷同StoreID/policy重开，无需清数据。保留v1.5.0之后的旧二进制回退限制及内存回收队列不补删边界。Core普通/race、原卷独立进程恢复及同机性能单独取证；Full-E4同档、消费方接入/业务UAT/容量均NOT_RUN，不更改历史锁定表，也不保证任意机器Save低于10ms。

## v1.6.1 有界 write-behind 本地回收（2026-10-30）

[发布说明](archive/RELEASE_V1_6_1_2026-10-30.md)与[修复验收](archive/WRITE_BEHIND_LOCAL_CLEANUP_2026-10-30.md)。有界 target 成功和应用显式 Confirm 仅在真实本地确认提交后，复用 `IsSyncAfterDelete` 和原版本保护；false 保留、副本更新不误删、非成功处置不触发回收。无需新 API/配置，未改存储格式、依赖、重试、历史保留或顺序屏障。升级者须核对 hook=true 的业务条件；旧版已确认残留不自动回收，既有内存清理队列不提供跨重启补删。Core 临时 Badger、自动 worker、原卷恢复、普通/race及04/07回归分别取证；消费方接入、外部数据库/UAT/容量/部署均 NOT_RUN，不更新上表历史锁定。

## v1.6.0 显式仅Broker可靠消费（2026-10-26）

[发布说明](archive/RELEASE_V1_6_0_2026-10-26.md)与[接入/原件](archive/EVENT_BROKER_ONLY_DELIVERY_2026-10-26.md)。Subscription.BrokerOnly零值false保留旧交付；显式true须可靠Subject、逻辑组及同Stream可靠入站能力，不降级。只解除选中handler的发布前同步依赖，同服务Source仍经Broker消费；不改Outbox批次屏障、Provider、组、游标、pending和幂等身份。Core真实Redis/SQLite/Badger、双消费者/示例10三进程、硬崩溃原生租约和普通/race分别取证。NATS新模式、消费方接入/部署/UAT/容量均NOT_RUN；不更新上表历史锁定。

## v1.5.0 可选有界失败处置（2026-10-23）

[正式合同](WRITE_BEHIND_FAILURE_DISPOSITION_GUIDE.md)与[验收](archive/RELEASE_V1_5_0_2026-10-23.md)。原WriteBehindTarget/UseWriteBehind/零配置兼容；只有显式WriteBehindFailure和应用handler才提供有限预算、未知确认、暂停/接管与有界组隔离，不能宣称所有旧消费者已变成有界。policy和StoreID冻结，新状态禁止旧二进制回退、混跑或删标记；旧pending先交应用确认，不盲目重放。接管不是IsSynced/APPLIED，组屏障保留到应用Release。Core真实存储、独立PID硬杀、07资源链及race单独取证；消费方升级/真实MySQL/HTTP/UAT/容量均NOT_RUN，不改变上表历史锁定。

## v1.4.8 write-behind 部分进展修复（2026-10-23）

[修复与验收](archive/WRITE_BEHIND_PARTIAL_PROGRESS_2026-10-23.md)。已有自适应 write-behind 在真实本地部分确认且有错误时按原 drain 配置继续，零确认仍指数退避；错误不吞、失败 pending 保留，同轮确认数与失败次数分别累计。配置零值模式、存储格式、版本确认和手动 ForceSync 错误契约不变，无需清数据或更换接入 API。失败占满索引前缀窗口的队头问题仍存在。Core 真实临时 Badger 自动 worker、关闭恢复、普通/race及契约单独取证；真实 MySQL 外部集成、Bitzoom 升级/UAT/容量均 NOT_RUN，不改变上表历史锁定。

## v1.4.7普通WS中继与依赖安全补丁（2026-10-22）

[升级与验收](archive/RELEASE_V1_4_7_2026-10-22.md)。普通Public/Private不声明归属接口，保持已注册两个中继及用户隔离；同服务可信mTLS通过后继续原处理器。归属路由Ready/引用恢复不变。HTTP/用户Token中继明确403，不支持匿名HTTP或仅网络ACL的旧调用；不删除任何Stream、组、PEL或游标。compress最低v1.18.7。Core独立双Gateway/真实mTLS/WS与示例11验证单独取证；消费方升级、UAT、部署和容量均NOT_RUN，不改上表历史锁定。

## v1.4.6跨主题持续归属（2026-10-21）

[发布验收](archive/RELEASE_V1_4_6_2026-10-21.md)。旧默认订阅/SharedKeys零值兼容；新增正式OwnedSubscription、SQL fence凭据、Ready精确选址及WS原会话恢复。启用须维护绑定原shared/W=8组、验证应用事务fence/幂等和静态键目录；不删除原组/PEL/游标或改变payload。明确拒绝NATS/无MQ/有限次批次DLQ/在线Provider切换，不自动升级业务接线。Core独立PID、真实Redis/MySQL/mTLS/WS与race通过；Bitzoom消费版本签收、G1–G5、UAT/部署/容量均NOT_RUN，不改变历史锁定版本记录。

## v1.4.5 Redis Streams连接池隔离（2026-10-20）

[发布说明](archive/RELEASE_V1_4_5_2026-10-20.md)。旧构造器及消息契约兼容，新增有限command8/blocking16默认预算与显式配置；需按订阅数核对配置和指标，读预算不足仍背压。消息/PEL/owner/生命周期策略不变，无需清数据；实际handler仍须有界，Close终态且幂等。现场消费方迁移NOT_RUN，不更改上表历史锁定版本。

## v1.4.4 可靠事件跨实例分担（2026-10-20）

旧 SharedKeys=false 保留单 owner 与 v1.4.2 持续调度；显式新合同需要维护窗口停旧订阅、确认实际 handler 结束及旧 lease 释放，使用同组原 pending，不删除或重置历史。模式与有效组级预取冻结，不支持在线 Provider 切换或直接回旧版本消费共享组。NATS 未支持且拒绝，业务跨副本幂等仍必需。真实 Core 双进程、原生租约硬杀恢复、TCP断网/迟到ACK与第10例三服务 HTTP 分别记录；Bitzoom/生产迁移 NOT_RUN。完整命令、结果和边界见[v1.4.4 发布说明](archive/RELEASE_V1_4_4_2026-10-20.md)。

## v1.4.3 OpenAPI 依赖安全补丁（2026-10-20）

`kin-openapi` 升至 `v0.149.0`，`jsonschema/v6` 升至 `v6.0.3`；gRPC 保持已修复对应 xDS 告警的 `v1.83.2`。Core 的 OpenAPI 生成、HTTP 文档路由和兼容快照须通过本轮普通、race 与发布门禁；五组依赖级安全回归先用 v1.4.2 锁定文件复现失败，再用新依赖验证。详细命令、结果和公告映射见 [v1.4.3 发布说明](archive/RELEASE_V1_4_3_2026-10-20.md)。

公开 API、消息编码、认证域、MQ 默认配置及内嵌产物不变。消费方若自行使用 `openapi3filter.ValidationHandler`，须复测编码斜杠与路由分派；无 `items` 的 query 数组会返回解码错误，OAS 3.1 无约束表单数组可能被接受，不应一律期待 400。第三方库行为收紧不替代业务鉴权。未修改或部署 Bitzoom 等消费方，其升级、部署及自定义中间件验收为 `NOT_RUN`；上表的历史锁定保持原样。

## v1.4.2 Redis 可靠订阅补丁（2026-10-20）

本版修复 `v1.4.1/60791a7` 的 Redis 分 key 可靠订阅跨读取批次屏障，修复提交 `65806a2`；正式版本、发布门禁与升级命令见 [v1.4.2 发布说明](archive/RELEASE_V1_4_2_2026-10-20.md)。公开签名和消息编码不变，零值/1 仍串行；`Count` 增加预取预算约束，满时背压；可靠 handler 不得手动提前 ACK；分 key 超时后等待真实 handler 退出，会影响不合作 handler 的关闭时长。不会清空 PEL、重置 group 或替消费方迁移业务数据。

Core 已在独占 Redis 7.4.11 验证新读取、PEL 分页/恢复、同 key 顺序与失败隔离、并发/预取上限、owner/取消/关闭和正式 MQBridge 链；三包普通回归及 race 各 207 条 PASS 记录，十轮重复回归 200 条 PASS 记录。详细结果见[修复验收](archive/REDIS_RELIABLE_CROSS_WINDOW_FIX_2026-10-20.md)。这些是 Core 证据；Bitzoom 等生产消费方的依赖升级、部署、现场 11.33 秒归因及容量复测仍为 `NOT_RUN`，不得覆盖上表的历史项目锁定或声称已完成消费方迁移。

## v1.4.0 升级边界（2026-10-20）

v1.4.1 补齐了内嵌编译 JSON；当前推荐 [v1.6.4](archive/RELEASE_V1_6_4_2026-10-31.md)，另含 Redis 可靠订阅、普通 WS 中继及依赖安全修复。以下仍是 v1.4.0 的历史功能与源码验收边界，不替代新版验证。

上版基线为 `v1.3.0` / `7cdf8d998d9ac54a9e880736284536d27380838b`，本轮功能审查起点为 `5df05bbb2bc31a53e0e3691baa59cea64d844558`；源码验证固定为 `7b5795b`，最终版本与回归范围见[发布记录](archive/RELEASE_V1_4_0_2026-10-20.md)。上述历史表不代表当前生产锁定或本版消费方 smoke，禁止把旧通过结果覆盖成本轮通过。

本轮未修改、升级、重启或部署 Bitzoom/futures 等消费方，消费方精确提交 smoke 与实际存量卷迁移均为 `NOT_RUN`。已完成的 Core 自测仅属于本仓库证据。升级者须按[从 v1.3.0 升级](UPGRADE_FROM_V1_3.md)核对 MQ 缺省、Badger 数据及 v3 原生错误比较、MySQL 认证池隔离、可选 stable 身份与编号迁移，再登记自己的项目/Core 精确提交和结果。依赖本地 Badger 的项目未通过旧卷副本恢复前不得直接切正式流量。

本次变更已合入 main，07 首单启动窗口在 `7b5795b` 修复；固定源码全仓回归 133 包、2656 项测试及子测试通过，55 跳过，变更范围 race 184 项通过。Core 使用已提交的 `pkg/server/run/dist`，普通 Go 消费方不依赖前端子模块源码；该源码精确提交的远端冷获取失败另列为维护限制，不作为内嵌产物发布阻断。消费方升级仍为 NOT_RUN，不把 Core 自测或历史项目 smoke 等同于生产升级验收。

## v1.3.0 Manage RoleCode RBAC 候选

本候选为标准 WebServer 增加默认启用的 Manage 授权。Core 保存管理员主体与稳定 RoleCode 的关系；消费方不得重复建立管理员/角色关系表，也不得把权限明细或权限哈希塞入 token。Core 内置 `core.system_admin` 与 `core.viewer`，自定义角色权限按精确 `service + path + command` 保存和判断。只有角色权威位于外部 IAM 时，消费方才覆盖 `IManageRoleProvider`。

Bitzoom 接入时不需要新增管理员模型或 Provider；升级后直接使用 Core 的管理员主体与角色绑定页面，再做真实 Casdoor Manage callback、refresh 和 HTTP 403 回归。第一个真实 Manage 用户由 Core 绑定 `core.system_admin`，后续用户绑定 `core.viewer`；TestToken 不创建主体或占用首用户名额。若 Bitzoom 已有仅为该功能增加的本地管理员存储/Provider，可删除；既有 `IAuthHookProvider`、业务限域与审计 Hook 保留，外部 IAM 映射仅在确有需要时作为 Provider 兜底。当前没有修改 Bitzoom，本节也不把 Core 单元/HTTP 测试当作 Bitzoom smoke；消费方升级、真实 Casdoor/MySQL 验证和部署状态均为 `NOT RUN`。

本能力不修改 `web/admin`、不隐藏菜单/按钮，也不改变 `/api/servermanage/getmenu`。测试阶段应明确点击无权 Add/Edit/Remove/自定义 command 并断言 403；用户角色关系改变后 refresh/重新登录，角色权限明细改变后下一请求立即复测。

控制面存储只在 `etc/server.json.ManageStore` 配置一次：新配置默认 SQLite `core_manage`；旧配置缺少该字段时继续使用历史 `models` SQLite 库；正式多进程环境可显式改为共享 MySQL。业务服务 JSON 不得重复配置，同一进程也不能绑定两个不同控制面库。`NewWebServer` 在监听前初始化 Core 的目录、菜单、按钮、角色、权限、管理员主体和主体角色关系；不公开控制面 action，也不需要消费方 `ConfigureStorage`。SQLite 库名切换或 SQLite 到 MySQL 的既有数据迁移不由 Core 自动执行。

## v1.2.2 公共错误分类修复

候选补丁把未分类 Do 错误从历史误判的 HTTP 422 / `business rule rejected` 收紧为
HTTP 500 / `50000` / `internal server error`，并把标准 Manage 重复记录及数据库唯一约束
稳定映射为 HTTP 409 / `40900` / `record already exists`。显式 Business、Conflict、
NotFound、RateLimited、Unavailable PublicError 的 Kind、Code、HTTPStatus、Message 保持不变。

Bitzoom 升级后应复测 Simple-E4 Manage FuturesSpec 重复市场、普通未知数据库错误、显式业务拒绝、
跨服务公开码/消息恢复和 Admin 展示。`internal/apierrors.NormalizeServiceBoundary` 中针对 Core 旧版
`800`/泛化错误的兼容分支可在所有运行节点升级后删除；对混跑旧节点或非 Core 下游的防御性
Internal fallback 应暂时保留并降级为兜底。本文不把 Core 本地测试当作 Bitzoom smoke；消费方
实际升级、真实 MySQL/HTTP 回归和部署状态均为 `NOT RUN`，完成后再登记精确 commit 与结果。

## 历史记录：任务 15.5 与已退役 futures

2026-07-13 使用 `/private/tmp` 临时 `go.work` 将 futures 指向当前 Core 工作树，未修改 futures 的 `go.mod/go.sum`。Go 因 futures 的 `go 1.26.1` 要求自动选择 1.26.5；以下 smoke 退出码为 0：

```bash
go test ./gateway/api/... ./internal/pkg/services/... -count=1 -timeout=10m
```

omni-flow/grok 与当前 ops-ai 已按上表证据判定 not-applicable，不伪造 Core 消费测试结果。

## 历史记录：任务 16.5 与已退役 futures 门禁

矩阵原命令包含 `./internal/pkg/services/...` 的全部行为测试，但同一精确 futures commit 在其锁定 Core `v0.0.247` 下已有服务注册、心跳和 Redis mock 失败，不能作为候选 Core 的有效通过基线。任务 16.5 将可复现 smoke 收敛为：

```bash
go test ./gateway/api/... ./internal/pkg/services/worker/... -count=1 -timeout=10m
go test ./internal/pkg/services -run '^$' -count=1 -timeout=10m
```

第一条运行基线稳定行为，第二条仍编译 services 根包以捕获 Go API 破坏。已知红行为测试不计为候选通过，也不伪装成已验证；其修复属于 futures owner。

## 历史记录：已退役 futures 的 gRPC MAJOR 候选

2026-07-17 在 futures 精确提交 `e0bc32088b2125bb5d6e8880ef37c5b033541b5e` 上，以临时 `go.work` 指向 Core `3d6b888`，未修改 futures 的 `go.mod/go.sum`：

```bash
go test ./gateway/api/... ./internal/pkg/services/worker/... -count=1 -timeout=10m
go test ./internal/pkg/services -run '^$' -count=1 -timeout=10m
```

两条命令均退出 0。Go 源码扫描没有发现 `SocketPort`、`Transport.Socket`、`TargetSocketPort`、`SourceSocketPort` 或旧 `SetAttachService` 调用，因此源码编译迁移通过。

配置扫描发现 `docker/local/etc` 下 13 份 JSON 仍含顶层 `SocketPort`。通过 Core `ReadConfig` 加载临时 `gateway.json` 副本时，`migrateConfig` 会先移除已废弃的 Socket 字段；随后 `conf.MustLoad` 因既有 `Telemetry.Batcher=jaeger` 不属于 go-zero 当前允许值而 fail closed。该失败不是本次 Socket 删除引入，但会阻止消费方原样升级。futures 需先选择当前受支持的 telemetry exporter 并更新这些配置，再复跑迁移后的完整配置 smoke。

当时旧 futures 工作树仍含 `SocketPort` 与 `Telemetry.Batcher=jaeger`，因此当时保留 `v0.0.247` 锁定。现已退役，原结果只用于复现历史。

## Bitzoom v1 候选刷新

2026-09-06 在干净的 Bitzoom `main` 精确提交 `4b2b18a8298d47ec1edd3f8dabd1d7c086a2d49c` 上验证。当前提交已不含旧 futures 的 `SocketPort` 或 `Telemetry.Batcher=jaeger` 配置，`bootstrap/config_test.go` 明确断言内部传输为 gRPC；full-e4 gRPC 发布链可追溯到 `110779fa`。

为遵守 Bitzoom 不使用本地 `go.work`/`replace` 的规则，从已提交树创建临时 archive，仅在临时副本执行：

```bash
go get github.com/digitalwayhk/core@e7cf45a7e9dbc138ac737a88957a9a88e5201698
go test ./bootstrap ./contract/... -count=1 -timeout=10m
go test -exec=/usr/bin/true ./... -count=1 -timeout=15m
```

解析出的候选版本为 `v0.0.248-0.20260906080609-e7cf45a7e9db`；bootstrap、全部 contract 行为测试和全仓 Go 编译均退出 0。archive 不含 `.git` 与三个前端/Casdoor 子模块，因此依赖这些仓库元数据的 architecture 行为测试不作为本次证据；需要真实 MySQL/Redis 的 fullsystem、orderedtradefill 与用户市场 UAT 也明确为 `NOT RUN`，不以编译替代。

本次证据证明 Bitzoom 已跨过 Socket→gRPC 的源码、配置与全仓编译迁移边界，解除 Core v1 tag 的消费方配置阻断。同期的旧 futures 锁定仍为 `v0.0.247`，现已退役。

## 可信内部调用方的消费方迁移

采用 `router.WithInternalCallers` 后，受限 Public 的 HTTP 直连不再是兼容调用方式。消费方应直接构造目标服务注册的 API，通过 `req.CallService` 进入 Core Resolver：同进程由源 ServiceContext 提供身份，跨进程由 mTLS 客户端证书 SAN 绑定 `SourceService`。不得通过 Header、请求字段、静态地址 client 或仅自报服务名绕过。

消费方 smoke 至少覆盖：允许服务成功、错误服务在 Parse 前拒绝、普通 HTTP 拒绝、无证书/错误 SAN 拒绝，以及重试写请求具备业务 `requestID` 幂等。该变化是加性的安全能力；一旦现有路由增加白名单，HTTP 可达性会收紧，必须随迁移说明和路由兼容快照一起发布。

## OpenAPI HTTP 入口迁移

旧 `/api/servermanage/openapi` 已按 `openapi-audience-split-v1` 批准删除。只需普通 Public/Private 描述的工具改用匿名 `GET /api/openapi`；需要内部专用 Public 和 `x-internal-callers` 的联调工具改用 `GET /api/internal/openapi`，携带 ServerManage 域 Token，并可通过 `service` query 筛选服务。

消费方不得继续探测旧路径，也不得把匿名文档缺少内部路由视为接口删除。发布前应分别验证匿名文档不泄露内部调用方，以及内部身份能读取完整文档；当前已登记消费方未声明对旧 OpenAPI HTTP 路径的直接依赖，后续发现实际调用方时必须补充其精确 commit 和 smoke 证据。

## 稳定实例身份候选的消费方门禁

本轮只修改 Core 及其 06/07 示例，没有升级、重启或迁移 Bitzoom/futures 等消费方。消费方实测状态为 NOT_RUN；既有表中的锁定不能当成本候选的兼容证据。

升级前先盘点实际 WorkerID 编码、容量/别名、原身份、可信完整历史时间上界及 pending 路径；旧值冲突或无法证明时停止 stable 迁移。为每个副本准备独占持久卷、显式独立编号权威和运维恢复流程。不得把既有事件消费组按新 InstanceID 自动改名，不回填历史实例字段。先在隔离部署验证断网超过 TTL 的真实调用恢复、原卷重启、硬崩溃拒绝抢占、授权 recover 和退出不复活，再固定精确 Core commit。具体步骤见 [指南](STABLE_INSTANCE_IDENTITY_GUIDE.md)。

## PostgreSQL 存储扩展消费方边界

当前候选保留 IDataAction 与旧数据库构造器。切库只在消费方 models 组合根配置统一工厂；Manage 和 StatSpec 不分支。原生 SQL 正文不是自动可移植契约。Core 本地验收不等于 Bitzoom 或其他消费方已升级；本次未修改消费方，消费方 PostgreSQL smoke 为 NOT_RUN。

## v1.7.0 PostgreSQL 发布验证

本轮整合主线v1.6.4后，真实三库同模型对照、PostgreSQL完整07/09验收、相关普通/race及发布候选契约均通过。07旧MySQL构造保留DSN字段及主线协议选择。SQLite ISO周桶和MySQL ManageStore连接寿命变化、消费方skill刷新及回退步骤见[v1.7.0说明](archive/RELEASE_V1_7_0_2026-11-01.md)。Core本机结果不等于消费方升级；Bitzoom等外部消费方smoke仍为NOT_RUN。

## v1.8.0持续归属动态key

- 默认固定声明、普通消息和普通WS：沿用旧配置；动态字段nil的JSON和Fingerprint有精确兼容回归。
- 显式动态声明：受信应用运行期登记；仅支持声明完整动态能力的Provider。新持久目录不能让旧固定声明混跑或直接回退。
- 固定scope迁移：停稳实际回调后，使用正式MigrateOwnershipKeys及SQL正下界，保留消息/PEL/游标/sequence/fence/WS会话。
- Core真实Redis/MySQL/多进程/mTLS/WS验收与消费方功能、UAT、Full-E4容量分别交付；消费方未接入部分为NOT_RUN。

## 终态历史回收消费方边界

普通legacy卷不变；已有有界失败卷绑定时单向转换，新代码保留原policy/未解决原件并建立可恢复引用。终态Item可空、历史不再永久存在；旧v1.8.1在真实独立进程中拒绝新格式。消费方先停稳、保留原卷及权威事实，在副本演练后升级；回退须用支持新格式的修复版本，不能删mode/pending。Core真实Badger/独立进程及组件回归不等于消费方恢复；Bitzoom/Full-E4部署、功能、物理16GiB恢复和容量全部NOT_RUN。


## v1.9.1空组迁移兼容补丁

仅在当前Badger事务内点读组标记，已缺失时免除冗余历史Seek。API、配置、Group、StoreID/policy、terminal-history-v1格式及8条检查点边界不变。真实v1.9.0进程建卷后，候选硬杀/新PID续迁移，再由原v1.9.0进程复开验证同代卷兼容；更早有界格式迁入的单向限制不变。消费方业务、原卷维护完成、物理释放、Full-E4功能和容量仍由消费方独立验收，Core侧NOT_RUN。详见[专项记录](archive/WRITE_BEHIND_EMPTY_GROUP_MIGRATION_2026-11-03.md)。


## v1.10.0 有界同进程错误链（2026-11-04）

Core原32组真实RED转GREEN、2worker/2queue背压、overflow/旧attempt/旧Unknown/本地失败与新PID硬杀恢复单独取证。原UseWriteBehind/零配置不变；显式有界模式无需新增参数，cause引用按ScanLimit保留，新增三个低基数观测字段。格式/policy不变，可停稳后用v1.9.1重开同代卷，但原保留缺口仍存在；早于v1.9.0的格式迁移/回退门禁保持。增强不会自动解除旧paused或补造跨进程回滚证明。消费方接入、真实业务SQL、Full-E4恢复/UAT/容量均NOT_RUN；交付正式模块不代表消费方已升级。详见[范围与验收](archive/WRITE_BEHIND_DEFERRED_CAUSE_2026-11-04.md)。

## v1.11.1 同事务新快照复用

无公开API/配置/持久格式改变，原StoreID/policy及更早单向格式迁移门禁保持。Core合成同代卷旧路径→候选→旧路径及反向独立进程往返均PASS；真实Bitzoom/Full-E4接入、业务UAT与容量NOT_RUN，不能从组件结果推导。显式有界模式自动判断可复用类型，规范字节不等或自定义codec保持旧路径；原pending/attempt/组屏障及IsSyncAfterDelete不变。正式验证见[专项报告](archive/WRITE_BEHIND_TRANSACTION_SNAPSHOT_REUSE_2026-11-11.md)。

## v1.11.2 Outbox 持续健康流下的失败重试

原 UseOutbox/UseOutboxWithOptions 接线不变，无新配置、API 或卷格式。原 EventID/ShardKey、消息、组、PEL、游标及业务 Inbox 保持；不需要清 pending、重建消费组或补写业务事实。Notify 同窗口最多一次提前重试，其余按原 Interval；有限屏障饱和时背压。没有 SkipBlocked 且失败前缀占满窗口，以及未退出的同批回调，仍有进度边界。精确组件/进程/真实 Redis 普通和 race 结果与未运行项见[交付记录](archive/OUTBOX_RETRY_FAIRNESS_2026-11-12.md)。消费方接入、部署、功能/UAT/容量均 NOT_RUN；不把本节更新作为上表历史消费方 smoke 的替代。

## v1.11.3 owner 容量刷新

兼容修复不新增公开API、配置、Provider公共接口、policy指纹或持久格式。内置owner完整检查可恢复超时后，在同一整轮剩余预算内补一次容量，原完整错误继续返回/计数；不回收、不假刷新完整证据。补读失败/取消/缺证据仍unknown，语义/fence错误不降级，真实hard reached保持Backpressure。未实现内置协调的legacy Provider不额外读取，保留原检查及phase错误处理；同时含语义错误/取消和deadline的内部失败分类按安全优先级记录。加性9项固定Runtime counter及限频诊断不新增动态标签。无需清消息、PEL/游标、换组、迁移卷或改应用开关，消费方应重新链接精确权威skill。真实验证、原始RED和未运行项见[交付记录](archive/LIFECYCLE_OWNER_CAPACITY_REFRESH_2026-11-13.md)；不把组件结果作为消费方部署/UAT/容量通过。

## v1.12.0 有界本地读取

加性API，直接升级无需新配置/迁移；原ScanLocal仍可调用，恢复改用ScanLocalPage才能有界续页。游标不能跨store路径/模型/请求prefix使用，不保证跨页一致快照，不给旧版本增加可调用方法。保留原卷及既有格式保护；消费方边读边折叠和准入/fence/水位接入、实际OOM/业务/容量均NOT_RUN，不改变上表历史锁定。详见[接入](RELIABLE_LOCAL_SCAN_PAGE_GUIDE.md)及[Core验收](archive/RELIABLE_LOCAL_SCAN_PAGE_2026-11-13.md)。

## v1.12.1 Redis PEL与容量余量

兼容修复，无API/配置/持久格式或fingerprint变化。producer升级修复自身acquire/standby/owner超时后的有限容量补读；普通SharedKeys consumer升级省其本地task已知正文。任一方升级不能替代另一方，Owned专用reader性能未由此改变。v1.11.0/1.11.1/1.12.0混合运行必须按各实际二进制和入口映射，不用根go.mod推断。保留原volume、原Stream/消费组/PEL/cursor、序号及SQL fence；既有格式回退禁令不放松。无调参、无清理步骤，不改应用的私有诊断刷盘设置。Core组件与消费方接入/经济事实/UAT/容量独立；详见[升级与验收](archive/REDIS_PENDING_CAPACITY_BUDGET_2026-11-14.md)。

### 同store独立组排空接入

旧 `UseWriteBehindWithFailureHandler`、零值target执行和同代原卷保持。新入口显式传 `WriteBehindExecutionOptions{IndependentGroups: N}`，N为1–64；应用负责验证稳定组、线程安全与独立事务。没有原policy不能静默启用。保持StoreID/attempt/指纹/终态保留，停稳原回调后升级；回退仅限识别同代格式的二进制并先关闭新选项验证副本，不能删mode或并发开原卷。消费方功能、UAT、Full-E4与容量尚须独立执行，Core组件不代认证。

## v1.14.0：SQL持久任务的显式业务阻挡

`ownership.Observation.BlockedDue`为非负、已核实Due子集；默认0保持旧规则与JSON字节形状。旧StartRuntime/Owned订阅、Manifest/Fingerprint、SQL fence与持久格式保持。显式采用者按[SQL任务指南](OWNERSHIP_SQL_TASKS_GUIDE.md)升级相关owner及真实分类，不能把旧实例混跑认证为新能力。直接SQL Runtime不必Bind原MQ；回退同时回退应用新增字段接线，保留任务、attempt、scope和PEL，旧规则可能重新按45s停滞撤销。Core合成Redis/MySQL/多进程验证不等于消费方金融功能、UAT或容量；这些仍NOT_RUN。

## v1.14.1：归属固定指标导出

仅修复九个既有快照名称被过滤及固定Keys目录量未初始化的问题，无API/配置/SQL/卷/消息变化，不要求重建scope、消费组或清理数据。消费方按各自维护安排升级相关采集进程；混跑时旧副本仍缺样本，应保持null/state，不阻断本轮独立业务验证。go get不安装skill，按既有流程重新同步观测与归属分片。Core本地Collector/HTTP验证不代表消费方部署、UAT或容量。


## 同租约独立SQL组

旧Step/零值、固定及动态manifest、原SQL guard行字节和MQ消息保持兼容；新GroupWork/CheckFenceShared为显式加性能力，旧二进制不认识新增源码API。切换/回退先停止准入并等所有真实回调退出，不删除SQL/pending/attempt或重置fence。Core真实Redis/MySQL/PID及例11证据分别登记于[专项验收](archive/OWNERSHIP_SQL_INDEPENDENT_GROUPS_2026-11-18.md)；Bitzoom正式接入、金融/UAT/Full-E4与容量NOT_RUN，由消费方完成。go get不安装skill，须同步权威skill。
