# 集成测试、UAT 与发布门禁

## 稳定身份回归

启用 stable 时，除普通回归外必须运行 identity、cluster、router 的定向与 race 检查，以及示例 06 的 `TestStableThreeProcessDiscoveryRecovery`、`TestStableThreeProcessEtcdDiscoveryRecovery`、07 的 `TestStableNativeOrderReplicas`（含真实积压硬崩溃恢复子用例）。分别验证 Local/Redis/etcd，不互相推断。06 故障用例使用独立网络代理，不停止共享 Redis/etcd；etcd 用例需显式提供 `CORE_TEST_ETCD_ADDR`。07 必须显式提供专用 MySQL 地址，默认跳过；通过只读表锁阻止同步写入，核对已确认订单在 MySQL 为零、原 Badger 卷存在全部记录，硬杀后先验证普通启动拒绝，再显式 recover，核对订单/Outbox/幂等及 pending ACK 清空。离线打开卷检查后必须同时关闭 prefix 与专属 `SharedBadgerManager`，释放检查进程持有的实际目录锁。仅 health=200 不能代表发现或真实调用已恢复。

MQ 命令计数测试读取 Redis 全局统计，不能与其他包的流量共用同一实例并行执行；完整外部依赖回归使用独占 Redis，并以 `go test -p 1` 或独立实例隔离。失败、依赖跳过、未运行的生产消费方迁移分别登记，不以重试覆盖原始失败日志。详情见 [稳定实例身份指南](../../codex/STABLE_INSTANCE_IDENTITY_GUIDE.md)。

## 标准集成测试模板

Redis连接池变更必须以独占真实Redis运行CPU1/2、多空闲阻塞主题与活跃主题，受控确认长轮询未退出时renew/check/ACK/publish可取得命令资源；保留旧源码RED，不以加长阈值或mock代替。覆盖serial/keyed、慢handler取消、断连恢复、pending顺序、订阅启停资源、ServiceContext正式链，并运行mq/event/router/config/observability完整普通与race。固定负载对照需同订阅数/总预算/handler，显式CORE_TEST_POOL_MEASURE=1运行TestRedisPoolFixedWorkloadMeasurement；池累计等待不等于单协程等待比例，短窗积压排空不等于稳态吞吐。详见[连接池验收](../../codex/archive/REDIS_STREAM_POOL_ISOLATION_2026-10-20.md)。

集成测试是平台服务的标准能力，不是可选示例。为新服务创建集成测试时，必须优先复用以下两层模板。

### 公共测试能力

`examples/integration/helpers.go` 负责与业务无关的能力：

- `StartProcess(ProcessOptions)`：编译并启动真实服务进程。
- 为服务分配隔离端口和系统临时目录。
- 捕获服务日志并在失败时输出。
- `RequestJSON`：通过真实 HTTP 调用路由并解析统一响应信封。
- `TokenFor`：调用框架内建 `/api/servermanage/testtoken` 获取普通用户或管理员令牌。
- `WriteWebSocket`、`ReadWebSocket`、`StreamWebSocket`：使用真实 WebSocket 协议测试订阅和事件。
- `Stop`：关闭进程并清理临时目录。

不要在每个服务里重新实现进程管理、端口分配、TestToken、HTTP 信封或 WebSocket 通信。只有当验收目标本身是 Casdoor 登录、刷新、撤销或 Webhook 时，才以 `examples/integration/05-shop-casdoor-rbac` 为模板，在服务专属 Suite 中用 Fake Casdoor callback 覆盖 `TokenFor`；该测试不得回退到 TestToken。

Manage RoleCode RBAC 至少分两层验证：`examples/09-admin-manage-rbac` 的 HTTP 测试必须真实经过 JWT、角色 claim、Core authorizer、RouterInfo.Exec 和 Response，覆盖 viewer 的 view/search、写命令 403、自定义角色精确匹配、system_admin、权限存储异常和 Provider 未启用兼容；消费方的真实进程/Fake Casdoor 测试还必须覆盖首个管理员、后续 viewer、refresh 后角色变化以及 TestToken 不占首用户名额。只直接调用 `Authorize` 不能替代 HTTP 链路测试，按钮是否隐藏也不能替代 403 断言。

### 服务专属 Suite

以 `examples/integration/01-simple-shop/helpers_test.go` 为模板：

```go
type serviceSuite struct {
	*integration.Suite
}

func startServiceSuite() (*serviceSuite, error) {
	base, err := integration.StartProcess(integration.ProcessOptions{
		BuildPackage: "./path/to/service/main",
		BinaryName:   "service-name",
		TempPrefix:   "core-service-name-",
		ServiceCount: 2,
		ServiceIndex: 1,
	})
	if err != nil {
		return nil, err
	}
	// 等待本服务真实业务路由可用；失败时 Stop。
	return &serviceSuite{Suite: base}, nil
}
```

服务专属目录只保存：

- 当前服务的测试 DTO。
- 业务路由辅助方法。
- 就绪探测。
- 业务 WebSocket 登录/订阅和事件解析。

业务 DTO 放在对应服务集成测试目录，不放入 `examples/integration/helpers.go`。

### TestMain 生命周期

一个服务测试目录启动一个真实进程，供三类测试共用：

```go
func TestMain(m *testing.M) {
	created, err := startServiceSuite()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	suite = created
	code := m.Run()
	if code != 0 {
		suite.PrintLog()
	}
	suite.Stop()
	os.Exit(code)
}
```

测试必须等待认证和真实业务路由可用，不能只等待端口监听。框架应在临时目录首次启动时自动生成配置；测试可验证必要配置存在，但不向源码目录写运行配置。

### 文件和测试分组

```text
manage_test.go
public_test.go
private_test.go
```

每个 API 或 Manage command 使用独立测试函数，整组入口保留并调用全部子测试：

```go
func TestPrivateAPIs(t *testing.T) {
	t.Run("AddOrder", testAddOrderAPI)
	t.Run("GetOrders", testGetOrdersAPI)
	t.Run("DeleteOrder", testDeleteOrderAPI)
	t.Run("GetOrdersWebSocket", testGetOrdersWebSocketAPI)
}
```

Manage 按 command 拆分，而不是把 view/search/add/edit/remove 堆在一个测试函数中。Public/Private 按 API 拆分。这样既能单独定位失败，也能一次运行整类能力。

只要是多服务业务，就必须提供真实多进程 UAT。单服务测试、同进程测试或单包 handler 测试不能证明跨服务发现、内部调用、事件投递、缓存失效和角色权限边界真的可用；任一业务角色都可能通过跨服务调用链才能确认完整能力。

多服务 UAT 必须按业务角色或调用方拆文件，每个角色文件保存本角色全部功能闭环和异常权限断言，并提供一个可单独 `go test -run` 的角色闭环测试。任何角色或服务只要实现 WebSocket 接口，该角色 UAT 就必须覆盖真实 WebSocket 登录、订阅、事件投递、身份隔离和异常边界。示例 06 三进程 UAT 是标准模板：`buyer_uat_test.go` 放普通用户注册模拟、资料/地址维护、下单、支付、本人订单查询、WebSocket 订单订阅和其他用户隔离；`supplier_uat_test.go` 放供应商注册模拟、商品维护/上架、本供应商订单投影查询和其他供应商隔离；`admin_uat_test.go` 放平台管理员支付类型配置和全量订单查询。完整三角色流程测试只负责启动三个真实进程并组合这些角色步骤；共享查找、进程启动、业务 DTO 转换等跨角色辅助可以放独立 helper 文件。不要把三种角色的 API 调用、断言和异常用例全部堆在一个 UAT 大文件中。

### 最低验收范围

Manage：

- 管理员鉴权。
- view/search 元数据与列表。
- add/edit/remove 的成功和业务校验。
- 只读 Manage 的写 command 未注册。

Public：

- 空筛选、单条件和组合条件。
- 非法参数公开错误。
- DTO 不泄露持久化字段。

Private：

- 未认证请求被拒绝。
- UserID 来自令牌，不接受客户端伪造。
- 资源所有权和跨用户隔离。
- 业务事实快照、唯一性和删除语义。
- HTTP DTO 不包含仅供事件使用的 action。

WebSocket：

- 只要服务实现 WebSocket 接口，集成测试和 UAT 都必须使用真实 WebSocket 覆盖该能力，不能只测 HTTP 或 handler。
- 匿名订阅被拒绝。
- 登录后按真实 RouterInfo 路径订阅。
- 创建和删除事件结构正确。
- 事件只投递给当前用户，其他用户无消息。
- 连接和读取具有明确超时，测试结束关闭连接。

### 标准命令

```bash
go test ./examples/integration/01-simple-shop -count=1
go test ./examples/integration/01-simple-shop -count=10
go test -race ./examples/integration/01-simple-shop -count=1
```

新服务将路径替换为自身集成测试目录。涉及并发、身份隔离或 WebSocket 时必须运行 race；需要稳定性证据时运行多次，不用无断言 sleep 或 retry 掩盖失败。

## 测试与发布

服务接入 `IInitializeService` 时，至少验证：初始化先于任何监听器构造，初始化错误保留 cause 并阻止启动，后续构造失败会释放已初始化资源。必要资源绑定不能放在异步 `Start()` 或通过测试 sleep 弥补；07 首单回归使用受控延迟确认该边界。

```bash
./scripts/test.sh quick
./scripts/test.sh security
./scripts/test.sh config-contract
./scripts/test.sh persistence-unit
./scripts/test.sh performance-contract
./scripts/test.sh release-contract
```

外部依赖默认 skip：

```bash
./scripts/test.sh integration-external-docker
./scripts/test.sh integration-persistence
```

### 内嵌前端产物与子模块指针

管理后台前端产物 `pkg/server/run/dist` 直接提交进仓库，由 `scripts/build-web-admin.sh` 生成，构建时把当时的 `web/admin` HEAD 写进 `dist/build-info.json` 的 `frontend_commit`。升级前端时，**子模块指针与重建后的 dist 必须在同一个提交里同时更新**；只推进 `web/admin` 而不重建 dist，服务内嵌的仍是旧前端，运行时不会报任何错。

必过门禁 `required/web-dist-sync` 守这条不变量，本地单独运行：

```bash
./scripts/check-web-dist-sync.sh   # 只读校验，约 1 秒，不需要 node/yarn
./scripts/test.sh web-dist-sync    # 契约测试 + 校验
```

它比对 `git ls-tree HEAD web/admin` 的**已提交**指针与 `build-info.json` 的 `frontend_commit`。不要改成读子模块工作区 HEAD——本地 checkout 会让它跟着漂移，从而放过已提交的不一致。

产物内容指纹还须针对已提交树或实际下载的 Go 模块核对，不能只计算本地 dist：被忽略但未提交的 JSON 也会参与本地指纹，却不会进入发布包。dist 下的公开编译 JSON 已加入忽略例外；v1.4.1 补齐了这一实际遗漏。指针一致不等于全部产物已经提交。

Core 的 Go 构建通过 `pkg/server/run/htmlserver.go` 的 `//go:embed dist` 嵌入上述已提交产物，不读取 `web/admin` 源码，也不执行前端构建。普通消费方不需要拉取子模块。可用无前端源码的检出验证构建边界；不得把子模块远端冷获取失败误列为使用既有内嵌产物的发布阻断。

需要修改、重新构建前端或独立部署其源码时，才另行核对精确 gitlink SHA 的远端可获取性；空对象库 fetch 返回 `not our ref` 表示该源码获取路径不可用，不表示已提交的内嵌产物不可用。本地已有对象时 fetch 可能假通过；保留真实失败记录，不通过重写 gitlink、伪造 build-info 或删除子模块掩盖源码维护问题。

发布前不得自动创建 tag。开发消费方可临时引用分支或精确 commit：

```bash
go get github.com/digitalwayhk/core@codex/optimize-code-cleanup
go get github.com/digitalwayhk/core@<commit>
```

分支会移动并解析为伪版本；生产必须使用已发布 tag 或精确 commit。执行 `release-contract`，并遵循 `docs/RELEASE_POLICY.md` 与废弃登记。

从 v1.3.0 升级时必须结合[消费方升级指南](../../codex/UPGRADE_FROM_V1_3.md)盘点 MQ 缺省 off、Badger 存量数据与原生错误比较、MySQL 账号池隔离、无上下文 InitRequest.NewID，以及可选 stable 的身份/编号迁移。公共签名检查通过不代表这些行为和数据边界已验收；Core 门禁与消费方精确提交 smoke 分别登记，禁止把旧版本的迁移记录重复算作本候选通过。

## 跨实例可靠消费验收

`VerifyKeyedReliableConcurrency` 仅验证单订阅内的 key 并发；`VerifySharedKeyReliableDistribution` 验证两个连接，也不能替代独立进程。涉及 SharedKeys 时必须以独占 Redis 串行执行 mq/event 普通与 race、真实独立进程故障测试，以及 `examples/integration/10-reliable-multi-instance` 的三服务 HTTP 验收。原生默认租约崩溃恢复需显式 `CORE_TEST_SHARED_FULL_LEASE=1`，不能将加速 TTL 的网络故障注入当作原生接管时延。保留原 RED、夹具失败和最终源码哈希，未配置 NATS/MySQL/etcd 或生产迁移登记 NOT_RUN。详见[共享消费验收](../../codex/archive/SHARED_KEY_RELIABLE_CONSUMPTION_2026-10-20.md)。

## 持续归属验证

参照 [示例11](../../../examples/11-scoped-event-ownership/README.md) 与 [v1.4.6验收](../../codex/archive/RELEASE_V1_4_6_2026-10-21.md)。必须独立PID、真实Broker/SQL/WS，区分原生租约、加速注入和NOT_RUN；ACK成功、SQL持久化、Gateway引用确认及消费方UAT分别取证，不以静态能力声明替代。

## 普通与归属WS共存回归（v1.4.7）

`CORE_TEST_REDIS_ADDR=<独占地址> go test -race ./examples/integration/ws-relay -count=1 -timeout=3m` 必须用两个真实Gateway进程、同服务mTLS、真实外部WS帧，分别验证两个中继路径的索引和实际投递、普通Public/Private与归属共存、双向通知、用户隔离、退订和关闭，以及匿名HTTP/无客户端证书/伪造SourceService/异服务/非法节点/未知路由拒绝。同步注入可信context只算单元测试。示例11的真实MySQL/四进程Ready查询及免重订恢复须同时回归。保留原始RED及夹具错误，不能只凭ACK或RPC成功判断完成。

依赖安全回归包含 `TestS2RejectsOverflowedDictionaryRepeat` 和 `TestSecurityPatchedDependencyVersions`；compress最低v1.18.7，拒绝溢出字典但不调用危险Encode。S2拒绝测试通过不代替消费方自定义压缩路径验收。


## write-behind有界失败处置验收

显式新模式须覆盖完整失败选批窗口及健康组继续、同组最早未解决屏障、预算跨重启保留、未知结果不盲重放、非法决策、旧版本不能确认新值、应用先持久接管、回执丢失复用，以及Core保存回执前后的独立进程硬杀恢复。真实临时Badger与应用独立存储不能换成纯mock；handler超时后实际未退出、人工Retry、关闭pending为零仍超时必须分别验证。普通与race运行`pkg/persistence/database/nosql`及07订单服务变更范围，并执行persistence-unit、config-contract、performance-contract、release-contract及日志检查。外部MySQL、HTTP/UAT/容量和消费方接入分别登记NOT_RUN，不以配置/编译契约替代。


## 有界选批与前台长尾回归

先固定真实Badger范围RED、选批占提交器时已入队Save等待，再验证target/group/具体queue底层Prefix。Prefix不能免除前缀内部删除历史；范围复用必须覆盖mode原字节不变、跨wrapper/并发ScopeTarget变化的实际提交冲突、回滚和绑定前准备。固定真实TxnTooBig验证选中快照只写一次、InFlight/attempt/BatchID仍原子；空轮和暂停轮用实际Badger提交版本证明不变cursor不重复可靠写，推进/回绕不能省略。

性能至少含仅前台、前后台及9000保留/多次更新/删除/暂停历史三个场景，保持可靠刷盘、CPU预算和1ms合批，多轮记录Save分位数、队列及本地阶段、实际确认/pending并用独立PID重开。诊断覆盖/CPU采样与正式窗口分开，不用helper/编译或单轮平均当验收；差轮及既有硬崩溃恢复FAIL原样保留。示例04/07及nosql普通/race、持久化/配置/性能/发布/前端和日志分别取证。消费方现场、真实业务库、物理断电、未采集I/O/限流及长期容量分别登记NOT_RUN。

## PostgreSQL 验收

`bash scripts/test.sh integration-postgres` 运行显式 PostgreSQL 外部契约；`integration-persistence` 启动隔离 Compose，同时验证 PostgreSQL/MySQL/MongoDB/ClickHouse 与三库统计。07 必须覆盖真实多进程 pending 硬崩溃恢复，09 必须通过标准 server.json 将 ManageStore 切至 PostgreSQL 后跑真实 HTTP/RBAC。单元、跳过用例和连接健康不能替代这些结果。

### 归属WS退出race门禁

多进程WS验收必须在真实子进程停止后检查退出状态与完整退出日志，不得在业务断言成功后忽略清理阶段DATA RACE。现有integration.Suite.StopProcess返回实际退出错误；race非零退出和5秒未退出后的强杀均为FAIL。示例11固定/动态/固定迁移及ws-relay同时覆盖退出，原消息、SQL fence和WS安全断言保留；只验证包race或同进程helper不能替代真实Gateway退出。

## 终态保留与旧卷验收

须用真实可靠store确认默认终态不存完整Item、多轮成功及覆盖后的记录/批次/无用映射可最终回收；保留未解决版本、原hook及部分失败批次的准确集合。以精确旧正式源码独立进程建卷，在导入和回收真实提交断点SIGKILL，再由新进程重开原目录；旧二进制绑定必须拒绝新格式。禁止同进程重建对象冒充旧卷/进程恢复。普通/race、04/07、发布门禁分别取证。性能同条件测Save分位数、排空、分类逻辑/物理占用；没有观测的I/O/限流/fsync写null/NOT_RUN，逻辑回收不等于物理文件已缩小或消费方容量通过。


空组迁移回归须覆盖同一非空应用Group的终态跨多个8条块：无标记与首块清标记用现有observer证明免除后续Seek；有标记+活跃/暂停/未知仍保留组及原件。真实事务验证删除后重加、快照缺失后并发新增标记的ErrConflict、读取错误、rollback/TooBig与检查点重开。v1.9.0精确源码进程建卷、候选在提交后SIGKILL、新PID续进度，再由v1.9.0新PID验证同代格式兼容。旧于v1.9.0的格式拒绝测试不能删除。性能使用固定可靠配置和真实组内删除/MVCC历史，准备期与迁移计时分离，Seek次数、CPU累计与墙钟分开；禁止把组件结果当现场两百万记录时限。详见[专项记录](../../codex/archive/WRITE_BEHIND_EMPTY_GROUP_MIGRATION_2026-11-03.md)。


## 同进程延后错误链验收

有界失败模式须以真实 ReliableWriteStore/Badger、32 不同组、2 worker/容量2队列的受控屏障先固定4份原类型/28份说明的RED，再确认手动与自动均32份原链。健康组在屏障期间确认，失败项pending/attempt保持；普通与race分别保留。覆盖同轮旧Unknown与新target错误隔离、每个绑定维度、旧attempt不能证明后次未知、未提交Unknown结果不保留证明、容量溢出失败关闭、处置与Close释放，以及真实硬杀/新PID原目录恢复无原链且不盲重调target。`CauseOverflow`计保留拒绝，不是丢原件；子进程入口SKIP不能替代实际父测试运行证明。旧RED的race无DATA RACE但断言失败必须记FAIL，不能改成PASS。详见[验收记录](../../codex/archive/WRITE_BEHIND_DEFERRED_CAUSE_2026-11-04.md)。

## 同事务快照优化回归

新wrapper复用必须先用真实ReliableWriteStore/Badger的回读计数取得RED，再逐字对照旧规范JSON/FP/ID；自定义codec、字节不等、omitempty/null/time及同批同key回调快照隔离须覆盖。原件、改组、未知/旧确认、TooBig/回滚与清理/进程恢复不能只靠helper测试。固定最终二进制的多轮/持续对照必须与编译、回归和探索版分开，报告排空/短窗回退和分配未改善，不能只展示降低的P99。普通、race、同代卷双向独立进程验收及具体边界见[专项报告](../../codex/archive/WRITE_BEHIND_TRANSACTION_SNAPSHOT_REUSE_2026-11-11.md)。

## Outbox 持续满批与失败重试验收

先保留旧正式源码通过公开 EventBridge/UseOutbox 的真实 RED：健康生产仍开启且有满批进展，失败前序却不重试；不能先停生产使其变绿。覆盖默认/串行/分 key 并行、SkipBlocked/BatchMarker 有无、发布/确认失败、最小批次、有限屏障预算、Notify 风暴与实际回调退出。真实独占 Redis 用合成 WRONGTYPE 发布故障验证健康消费及故障恢复后原 ID 顺序/PEL；不删除 Stream、pending 或重置游标。event/router/mq 普通与 race 串行执行，另显式原生租约进程恢复；真实 Badger Outbox、SQLite Inbox 的发布后未确认硬杀应由新 PID 重开验证。纯内存故障 RED 不代表真实 Broker 结论，查询窗口饱和/慢回调/容量背压须分别登记，详见[专项验证](../../codex/archive/OUTBOX_RETRY_FAIRNESS_2026-11-12.md)。

## owner 容量补读回归

保留旧正式controller与真实Redis的CAPACITY_REFRESH_OWNER_GAP RED：旧完整快照过期、完整Inspect受控耗尽350ms而轻量容量可用时，owner拒绝、standby可实际发布。明确超时是注入，不冒充现场服务端自然延迟。候选必须保持完整deadline返回及计数、只刷新独立容量，不刷完整前沿/lag/pending、不额外回收。覆盖语义错误与deadline竞态、取消/实际回调退出、补读缺证据和hard reached、entry/policy替换、legacy、原500ms总预算、真实Redis暂停耗尽余量及8Subject命令增量；13×44既有正常轮次不加扫描。mq/event/router/observability完整普通/race与Collector固定白名单验证分别运行；NATS真实Broker未运行单列NOT_RUN。详情见[验收报告](../../codex/archive/LIFECYCLE_OWNER_CAPACITY_REFRESH_2026-11-13.md)。

## 有界本地读取验收

新分页门面必须先在旧源码真实可靠保存后保留缺能力RED，再验证范围绑定、正limit/上限、键数/原始字节预算和空页续游标，损坏/过大不静默跳过。取消与Close采用解码屏障，独立PID正常关闭和SIGKILL后重开原目录续页；pending核对持久索引，不能拿旧模式重开后未初始化缓存代替。旧ScanLocal和底层ScanPage保持行为。旧全量API与新分页对照分别报告每调用和整轮成本，分配累计不冒充存活堆；分页没有跨页快照，也不保证应用保留全部页时内存有界。消费方UAT/恢复/容量另列NOT_RUN。

## PEL正文与容量剩余预算回归

先保留真实Redis RED：handler保持在途、10轮读取已知正文重复；以及acquire/standby350ms子预算失败而原500ms余量可取可信容量。GREEN须原PEL页cursor不变、提示元数据≤原W、失败/完成/远端ACK后重扫、未知缺正文错误保持，ScriptFlush后自定义结果和lease/ACK回退可用。容量覆盖语义与deadline同现、取消/迟到成功、耗尽原预算、完整前沿隔离；以实际deadline继承证明不是额外500ms。跑四包真实Redis普通/race、显式原生长租约独立PID硬杀、10例三进程HTTP。固定读轮微基准的CPU/协议/命令与业务端到端时延分开，Lua子命令不叠加CPU，缺主线程CPU用null。真实Owned reader不带task提示，不能用普通SharedKeys测量代替其性能；消费方混合版本/接入/UAT/容量单列。

## 独立组排空验收

先以真实Badger保留B1 target返回但未本地确认的RED；显式模式须证明B1本地确认后B2可在A1释放前推进，不能只检查target进入。覆盖手动/自动共享池、同key跨组更新与条带碰撞、BatchID逐实际调用、部分成功加error、未知/确认失败、迟到/Close及实际回调未退出。新PID打开原卷，在没有新Save时核实未知业务事实、恢复原attempt与屏障、已确认项不重放。旧入口/零值与冻结policy格式保持，终态nil Item不能解引用。持续性能对照固定可靠刷盘、原1ms FIFO、CPU/组/target预算，报告Save与真实本地确认分布/计数/积压，失败和未采集原样保留。组件通过不能升级成消费方或Full-E4验收。

独立组手动模式还须用受控屏障覆盖：无关A持续在途，选批刚结束到进入等待之间发生应用Confirm或新Save；既要不丢通知，又须真实确认后才推进B。先排除旧完成通知偶然唤醒，不用加大超时掩盖。v1.13.0该边界真实RED保留，v1.13.1沿原triggerSync修复；发布后发现缺口必须新补丁，禁止移动已发布tag。

### 普通确认编解码复用回归

以真实ReliableWriteStore/Badger与业务codec计数先保留重复解析/未知字段丢失的RED；首次target必须取得实际T。覆盖同DB同MVCC不同key、跨DB、实际字节核验、同字节重写新版本、事务内重复key、旧确认/坏原件、别名/重复封套回退、部分未知、pending/hook及真实新PID硬杀恢复。固定最终源码、原可靠刷盘、1ms合批、并行度和载荷，比较无后台/立即target/受控延迟三模式的多轮持续输入；报告分配与Save各分位、差轮、未采集null，不用旧候选收益替代最终版。普通/race、04/07、真实独占MySQL及发布门禁分别取证，组件通过不代表消费方端到端或容量通过。

### 有界独立组确认convoy回归

必须以真实Badger、32组手动/自动、target已返回而原FIFO受控阻塞，先取得全部结果无法入队及逐条确认RED；修复后原预算内合批，已确认槽/组释放不二次等待控制锁。保留32份实际入队断言、前台FIFO屏障、入队后取消、坏原件导致整块回滚、旧指纹/跨库隔离、实际TooBig拆块和原cause/attempt/未知屏障；不能只用编译或helper。确认前/后硬杀用新PID打开原Core与应用存储，核实原事实及attempt且无新Save恢复。固定可靠刷盘、原1ms窗口、32worker和载荷的旧/新多轮持续数据及Go阻塞/互斥诊断分开，累计时间不换成单笔；完整普通/race、04/07及发布门禁取证，消费方容量NOT_RUN。

## SharedKeys后继正文往返验收

真实Redis受控固定8头完成/ACK，再恢复原PEL页，旧版8次正文串行往返必须RED，候选一次pipeline但实际正文/ACK非零；缺正文、取消与原PEL保留不能跳过。固定正式旧源码/候选二进制、3独立PID、2P/N32/W128/50key每键10/s及90ms合成handler，多轮直连/明确1ms回包代理分开报告；代理不是现场RTT，不能推导Full-E4全部间隙。SIGKILL后等待原生至少2分钟lease自然到期，新PID处理原ID与同key后继，独立key仍能在接管等待中推进；不允许为测试减TTL。MQ/event/router/观测普通race与示例10正式入口分别取证，剩余等待/容量/现场未验分开。详见[专项报告](../../codex/archive/REDIS_SHARED_KEY_SUCCESSOR_GAP_2026-11-17.md)。

## SQL归属业务阻挡验收

以真实Redis/MySQL和默认15s/45s固定PAUSED前序+PENDING后继，保留旧51s失去Ready的RED；新合同须保持真实Due/BlockedDue、同epoch和nil LastConfirmed，再证明同桶健康任务实际SQL提交及原暂停后继/attempt/原MQ PEL/cursor不动。不能只检查另一空闲桶Ready。默认JSON/零值/Manifest字节、部分可执行/在途/未知/非法/陈旧证明、解除阻挡资格窗口和持续Step错误分别回归。原生15s租约下正常退出、实际SIGKILL及新PID原schema接管，Activate必须等旧SQL实际提交，旧epoch/错token/Renew/Release不能破坏新owner。不合作回调取消后仍等实际退出；组件/普通/race/例11与消费方金融/UAT/容量分开登记。详见[验收](../../codex/archive/OWNERSHIP_BLOCKED_DUE_2026-11-17.md)。


## 同租约独立SQL组验收

保留旧Step整轮等待及旧排他Check真实双RED，再验显式GroupWork的B2在A1未退出前真实SQL提交、A2未进入组首查询。实例多Runtime共享worker/prefetch，不得每scope乘预算；默认30s单元超时未退出仍占槽，健康组持续超过30s不误撤销。共享Check须真MySQL多个S并存、X Activate等全部旧事务、RR旧快照不能通过当前读、旧X合同保持。未知commit/PAUSED/attempt及同组前序保留，独立PID原schema/SIGKILL/原生15s接管与旧S事务未退出不能Ready分别验证。Close、迟到完成、revision维护恢复、真实Collector指标和例11固定/动态迁移/mTLS/双Gateway WS普通race需运行。固定SQL连接/CPU/数据多轮持续对照记录实际延迟和排空，不能拿原消费方13s或Full-E4当本组件SLO，未运行项单列。

## 原SharedKeys批量交付验收

先固定旧正式入口真实RED，不以缺符号当失败行为。真实Redis覆盖不凑批、同键前缀/失败、其他key推进、N/W、旧token、取消未退出和ACK回复丢失；正式ServiceContext覆盖类型/Subject、多个handler共订阅、原控制handler、Close。真实MySQL第三条失败须整批回滚；正式旧模块和候选分别绑定构建sum，双独立PID在同原组验证SQL提交前/提交后ACK前SIGKILL及原生至少2分钟租约接管，保留原ID/正文/PEL/游标和业务幂等。新模式自动DLQ明确拒绝，不削弱旧单条策略。普通/race、例10默认与显式批量三进程分别运行；缺外部依赖明确SKIP/NOT_RUN。性能保留差轮、每批与每事件时钟分开，事务减少不代表P99/容量通过。见[验收](../../codex/archive/SHARED_KEY_BATCH_DELIVERY_2026-11-23.md)。
