# Write-behind 有界重试与应用失败处置

本能力自 v1.5.0 提供，复用 `ReliableWriteStore / PrefixedBadgerDB`、原 pending 和 worker。应用决定失败分类、原结果确认、预算及恢复责任；Core 负责可靠快照、有限调度、版本核验和恢复。不提供业务异常管理页面、业务补偿或另一套队列服务。

## 显式启用与正式配置

旧 `UseWriteBehind(target)` 签名不变。`BadgerDBConfig.WriteBehindFailure=nil` 保持旧模式，**不代表旧消费者已经有界重试**；v1.4.8 的自适应部分进展修复继续保留。`RetryKeys / DeadKeys` 在两种模式中都不直接执行重试或删除。新模式的未确认项进入应用处置，不据这两个字段猜分类；额外 key、同 key 交叉分类被拒绝，重复成功 key 不增加确认数。

```go
cfg := nosql.DefaultProductionConfig(pendingPath)
cfg.AutoSync = true
cfg.SyncBatchSize = 128
cfg.WriteBehindFailure = &nosql.WriteBehindFailurePolicy{
    StoreID: "orders:stable-instance-a:order-facts",
    MaxAttempts: 3, // 包含首次target调用，不是额外重试次数
    MaxElapsed: 5 * time.Minute,
    MinRetryInterval: time.Second,
    MaxRetryInterval: 10 * time.Second,
    HandlerMaxAttempts: 8,
    HandlerTimeout: 2 * time.Second,
    HandlerWorkers: 2,
    ScanLimit: 128,
}
// 用cfg在组合根创建store；接受写入前绑定应用handler。
err := store.UseWriteBehindWithFailureHandler(target, handler)
```

`StoreID` 必须非空、长度不超过 1024，按服务、稳定实例和 store 区分；重启、移动原卷及回执恢复时保持不变，不能每次 NewID。`MaxAttempts / MaxElapsed` 非负且至少一种大于零，任一先耗尽即停止重试；MaxElapsed 从首次 target 尝试起按壁钟累计，停机也计入，不强杀在途代码。重试最小间隔为正、最大值不小于最小值；handler 次数和超时为正，workers 为 1–64，ScanLimit 为 1–65536。缺 policy、缺 handler 或非法配置明确拒绝，不代填金融容忍时间。

JSON/YAML 为 `write_behind_failure` 下的 `store_id/max_attempts/max_elapsed/min_retry_interval/max_retry_interval/handler_max_attempts/handler_timeout/handler_workers/scan_limit`。duration 沿用标准数字纳秒序列化，Go 使用 `time.Duration`。零指针不启用，空对象不是安全默认。

## 应用接口与稳定快照

`WriteBehindFailureHandler[T]` 包含两个方法：

- `OrderingGroup(*SyncQueueItem[T]) (string, error)`：确定、有界、无 I/O 的纯函数，在本地事务中调用。空字符串表示仅同 key 依赖；非空字符串是应用声明的顺序组。Core 不识别 UserID、MarketID 或成交序号。
- `HandleFailure(context.Context, WriteBehindFailure[T]) (WriteBehindDecision, error)`：在固定 worker、独立超时上下文及原同步执行互斥之外调用。

输入提供原 `Record`、`Cause`、预算耗尽标志、已等待时间、`BatchID`、实际本地 `ConfirmedKeys` 和完整 `Unconfirmed` 原版本记录。包含稳定 ID、StoreID、key、指纹、原操作/数据、版本、组、持久序号、target/handler 次数、首次尝试/失败时间和状态。批次成员在 target 调用前持久记录，回调从同一 Badger 快照核对原版本状态；崩溃不能伪造确认集合。整个原子事务未知时可声明 target 范围，不要求编造精确坏条目。

尝试次数在调用 target **之前**持久预占；预占后崩溃可能消耗一次预算，但绝不多授予执行次数。进程在 target 返回或本地确认前退出，恢复 unknown，先交应用确认，不能盲调 target。旧 pending 首次启用时，历史次数/事务结果不可恢复，先标记 `legacy_outcome_unknown`；应用确认后才能重试，新预算从启用后计，不声称约束旧版本已经发生的次数。

从 v1.10.0 起，当前进程中 target 已返回、且原记录 Unknown 结果已可靠提交的原错误链，可在固定回调队列背压时有界保留；只绑定该记录 ID、版本、指纹、target Attempts 和 BatchID，不能传给另一批旧 Unknown 或后次尝试。未准入引用上限复用既有 `ScanLimit`（1–65536），准入后移交原 job 并释放；固定 HandlerWorkers 和等容量队列保持，最多另有 2×HandlerWorkers 个在途/排队 job 引用。该上限计引用条数，不是任意 error 对象的精确内存字节预算。没有新增配置或 policy 指纹字段。

超出保留上限时拒绝新增引用，不驱逐已有有效证明、不阻止健康组 target、不丢原件或补次数。后续回调仍能收到持久说明，但不能假装保留了原类型。`WriteBehindDispositionMetrics.CauseRetained/CauseCapacity/CauseOverflow` 分别表示未准入引用数/上限/本进程溢出累计次数，不等于错误消息数、失败 pending 或业务结果。每轮在既有 worker 内有界点读核对失效引用；成功处置、新 attempt 或批次失配、终态回收和 Close 不会把旧证明套给新身份，Close 清空引用并拒绝再保留。进程重启、保留溢出、本地 Unknown 事务未提交、target 没有原 error 时，只能恢复说明，不能重建任意第三方错误的 Go 类型。

`Cause` 只是应用可核验的原错误链，不是 Core 对 SQL 回滚的认证。应用必须核对本次真实尝试和完整身份，缺证明时继续 Resolve/Pause；超时、一次 not found、错误文字或以前一次回滚不能证明后次没有提交。现有 `WriteBehindResult.RetryKeys/DeadKeys` 不携带未提交证明，`WriteBehindNotCommitted` 是应用输出的结论。原错误仍由同步调用返回，不能吞 error 换取排空。v1.9.1 及更早只保证及时准入，排队恢复可能丢原链；详见[增强验收与升级](archive/WRITE_BEHIND_DEFERRED_CAUSE_2026-11-04.md)。

## 决策与恢复

每个 `WriteBehindDecision` 必须绑定原 `ID + Version + Fingerprint`，声明 `Scope=key|group|target`。非法身份、旧版本、缺失/非法决策、回调错误、panic、超时或处理存储失败保留原件并暂停，不回落到无限 target 重试。

| Action | 必需事实和效果 |
| --- | --- |
| `WriteBehindRetry` | 应用确认 `Outcome=WriteBehindNotCommitted`，RetryAfter 在最小/最大区间且尚有 target 预算，持久到期后才执行；超时或一次 not found 不证明原请求停止 |
| `WriteBehindResolve` | `Outcome=WriteBehindStillUnknown`，按原身份再次查询，消费独立 handler 预算，不执行 target |
| `WriteBehindPause` | 持久暂停原记录及声明范围，不表示成功或取消 |
| `WriteBehindConfirm` | 应用按原身份核验真实提交，`Outcome=WriteBehindCommitted`；仍按原版本/指纹条件确认，不清除后来新值 |
| `WriteBehindHandoff` | 应用先幂等持久保存原件/独立保全引用，Core 保存回执后结束相应技术 pending，不解除顺序屏障 |
| `WriteBehindRelease` | 仅适用于已交接记录，明确 `Outcome=WriteBehindOrderingReleased` 后解除原身份屏障；不能跳过未交接的失败数据 |

target/handler 预算耗尽分别记为 `target_budget_exhausted / handler_budget_exhausted` 并暂停。重新通知、ForceSync、重启和人工操作不重置预算。通过 `ApplyWriteBehindDecision(ctx, decision)` 请求仍有预算的重试、确认真实提交、接管或继续结果确认；耗尽后的恢复由应用明确接管，不能偷偷补次数。相同持久接管、成功确认和 Release 可幂等重放，冲突回执拒绝。

同组只执行本地持久准入最早未解决版本，后序不进 target；无关组按持久游标轮转，每轮最多 ScanLimit 组、最多 SyncBatchSize 条。完整失败窗口不会永久占住索引前缀预算；不承诺跨 store、跨副本或业务全局序号顺序。应用仍负责事务幂等、业务版本和 chunk 依赖。target 范围决定持久后阻止新准入，不能取消此前已准入或在途的批次。

同 key 新版本不会抹掉旧在途/失败快照；旧决定最多解决原版本，不能 ACK 新值。尚未投递的同 key 版本沿原可合并状态语义替换；不可合并金融事实必须使用独立业务 key。

## 可靠接管与事实区分

回执必须包含原 `DispositionID / Version / Fingerprint`、稳定 ReceiptID、Owner 和应用自己的 DurableReference。原件必须已在应用独立事务中保全，不能仅引用将结束的 Core pending。Core 校验绑定和持久顺序，**不能独立证明任意外部数据库提交**；应用事务、幂等及恢复责任是信任边界。

1. 应用按稳定处置 ID 保存完整事实与恢复状态，提交成功后返回回执。
2. Core 同一事务持久绑定原版本回执、交接状态及技术 pending 的条件完成。
3. 应用已提交但回执丢失时，原 pending 保留并暂停；应用按原身份 Resolve，或在崩溃恢复时复读同一回执，不产生第二次业务效果。
4. Core 保存回执前退出，恢复原身份确认；保存后退出，恢复 handed_off，不重做 target。
5. `HandedOff=true` 与 `IsSynced=true` 分开：接管不标远端同步成功、不进入 ConfirmedKeys、不增加 SyncedItems；索引重建不复活已交接项。同组屏障持续到应用 Release。

未解决原快照、失败历史和交接责任无TTL、不自动删除。已解除Core责任的终态默认不保留完整Item载荷；轻量依赖在诊断宽限及引用解除后有界回收，可显式配置有限额外审计。存量卷会单向转换格式，不能让旧二进制回开；完整合同、运维入口和升级步骤见[终态保留指南](WRITE_BEHIND_TERMINAL_RETENTION_GUIDE.md)。

本地模型副本与上述历史分开：target 的成功 `ConfirmedKeys` 或应用 `WriteBehindConfirm + WriteBehindCommitted` 只有在原版本的本地确认事务真正提交后，才会调度已有 `IsSyncAfterDelete` 异步回收。hook=false 保留副本，后续 true 新版本需重新确认；清理执行时仍复核版本，不清并发更新。接管、暂停、Release 或失效回调不会触发成功清理。清理队列仅在内存中，关闭/重启不承诺补删，旧版成功残留不会自动回收；具体边界见[同步后本地回收](WRITE_BEHIND_SYNC_GUIDE.md#同步后本地回收)。

## 资源、关闭与观测

默认复用原同步 worker，target 仍在原同步互斥下串行批次执行。显式 `UseWriteBehindWithFailureHandlerOptions` 可选择[独立组持续排空](WRITE_BEHIND_INDEPENDENT_GROUP_DRAIN_GUIDE.md)：固定target worker、组首独立调用和确认；零值与旧入口不变。失败回调使用固定 HandlerWorkers 及等容量队列，不逐条起 goroutine，不补充卡住的 worker。handler 次数在准入时预占，HandlerTimeout 包含有限队列等待；过期或容量不足会保留原件并暂停，预占次数不等同函数实际开始次数。短本地事务按 prefix 串行保护元数据，不跨 target/回调持锁，不自动重放带应用副作用的闭包。

超时或取消不证明原代码/远端请求停止。不合作回调占住原槽；即使人工请求 Retry，同组仍等实际退出，无关组继续。Core 无法强杀任意 Go/远端代码，应用 I/O 必须有界并幂等。关闭取消上下文并等待原生命周期；新模式未实际退出时返回 `ErrWriteBehindDispositionCloseTimeout`，即使技术 pending 为零。超时返回不能授权回收仍被业务持有的应用存储。

运行中选批和启动索引修复都分页，内存受 ScanLimit、SyncBatchSize、固定 worker/队列及模型快照大小限制；这些功能测试不证明最佳预算或稳态吞吐。

- `GetSyncMetrics()` 保留原 Attempts/Failures/真实 SyncedItems；应用核验后的真实确认可增加 SyncedItems，不伪造一次 target 尝试。LastSuccessAt 仍指无错误且有确认的同步轮次。
- `GetWriteBehindDispositionMetrics()` / facade `WriteBehindDispositionMetrics()` 区分 ready、retrying、unknown、paused、handed_off、预算耗尽、最老失败时间及 handler 实际/排队/上限。显式扫描未解决索引，内存恒定但耗时随积压增长，不用于高频业务请求；未启用返回错误，不能伪装为零。
- `ListWriteBehindFailures(after, limit)` 是应用受权限保护的本地恢复入口，limit 为 1–1000，不是匿名 API 或管理页面。记录含原数据和错误，禁止日志 dump。
- 轮次日志仅 confirmed、has_error、scan_limit、next_wait_ms、progress/no_progress；next_wait 是控制轮次快照，具体到期以持久 NextAttemptAt 为准。暂停/交接仅记录固定原因和技术状态，不输出 key、用户、订单、payload、SQL、凭据或回执，不增加采样线程。

当前技术 pending 和生命周期记录不是同一集合：pending 可为零而 handed_off 仍大于零，不能相加成业务成功数。全局 Attempts 是同步轮次，原记录 Attempts 才是该版本的 target 预算计数。

## 升级与示例

新模式持久冻结 policy（额外终态审计配置独立于原policy）；前缀须用相同 StoreID、配置和处置器重开。新代码的旧绑定入口拒绝绕过；未实现在线改预算、mode 回退或跨版本混跑。旧二进制不识别这些状态，**禁止用旧 Core 打开已启用新模式的卷**。调整 policy、分组定义或处置语义前须停稳实际回调/target 并制定状态迁移，不能删 mode 标记或 pending。

07 的 `Service.FailurePolicy / FailureHandler` 允许组合根显式注入，零值不启用。`business.OrderFailureReceipts` 演示应用独立 SyncWrites Badger 保存完整订单和 `owned_unresolved` 回执；资源逆序先停 Core 再关闭应用库。立即接管是示例应用明确选择的策略，不是 Core 对 SQL 异常的默认猜测；没有开发业务补偿或异常管理页面。

```bash
rtk proxy go test -race ./pkg/persistence/database/nosql -count=1 -timeout 300s
rtk proxy go test -race ./examples/07-shop-order-scale/order-service/... -count=1 -timeout 300s
```

Core 真实存储、独立进程硬杀和示例资源链通过，不代表消费方真实 MySQL、业务路由、UAT 或容量通过；发布证据及 NOT_RUN 单列。



## 本地确认批提交与公平性

target返回后不再逐条可靠提交。本轮结果在ReliableWriteStore中按固定最多8项、约1MiB编码软预算分块；直接PrefixedBadgerDB无facade时最多32项，瞬时空闲不放大facade块。Badger实际过大则二分；仅真实提交块更新pending、确认和hook。原版本、指纹、attempt及组首核验不变，失效项隔离，未提交块恢复unknown而不盲重放target。

有界ReliableWriteStore复用原BatchCommitter FIFO提交本地元数据；SQL/target/应用回调在外，Close先排空已接受前台，再等待原生命周期，最后关闭提交器。legacy无新接线，无配置/持久格式变化；未解决失败历史与异步业务清理恢复边界不变；终态回收遵守现行终态保留指南。

前台替换尚未投递旧版本时，同一实际组内补新不核验临时空组；跨组等可能变空的组在实际事务末去重，并用底层Prefix限定到目标组。回滚/TooBig拆分不共享失败事务的集合，组标记仍与原件/队列原子提交。无需修改消费方开关、StoreID/policy或卷格式，详见[组核验与本地提交](WRITE_BEHIND_SYNC_GUIDE.md#有界后台本地确认的提交预算)。这里的旧新算法兼容对照均已支持有界处置，不放宽前文对更老、不识别处置状态二进制的回退限制。

Sync新增前台/确认/其余本地事务、排队/锁等待/提交累计及TargetDuration，指标含义和不能相加的边界见[统一预算及观测说明](WRITE_BEHIND_SYNC_GUIDE.md#有界后台本地确认的提交预算)。消费者不加worker、不关可靠刷盘、不清历史；仍用原StoreID/policy开原卷，保留原旧二进制回退限制。


选批范围优化不放宽失败合同：target/group/具体queue的Prefix、target范围结果的事务版本核验及单次InFlight/BatchID写入见[选批与前台等待](WRITE_BEHIND_SYNC_GUIDE.md#选批范围与前台提交等待)。target成员变更只重写既有mode原字节以推进Badger提交版本，不修改冻结policy或任何状态编码；缓存失效不重置attempt/期限。暂停、未知和接管仍保留原组/target屏障，旧确认不能确认新版本。前文“旧二进制”限制指不识别有界状态的旧版；已支持相同格式的版本回退仍需停稳、备份和卷副本验证，不能跨进程同时开同卷。

选批范围与重复写集的修复不等于前后台资源隔离，也不保证Save P99全面改善。v1.6.4多轮持续数据、仍存尾部及既有硬杀恢复失败见[正式报告](archive/WRITE_BEHIND_SELECTION_CONTENTION_2026-10-31.md)，升级无需配置/格式迁移，消费方旧skill链接或复制需同步。

## 同事务新快照复用（v1.11.1）

`ReliableWriteStore.Save/SaveBatch` 的有界前台路径已持有本次实际事务的新 wrapper。框架只对可证明默认 JSON 往返语义的字段构造独立快照，并以标准库编码与本次实际写入的 `pkg/json` 字节逐字核验；相同才省去该新版本的 `txn.Get + JSON Unmarshal`，复用已核验的规范编码计算原指纹/责任 ID。指纹不是改成对任意前台字节直接取 hash；规范编码本身、旧责任读取及责任记录写入编码仍然存在。

自定义 JSON/Text codec、映射、接口、递归、字段冲突、不能证明匿名指针分配或双编码器字节不一致时保持旧回读流程。普通模型字段的指针/切片独立，忽略字段、omitempty、JSON null、UTF-8 和 time 的持久化归一化必须保持；回调不能因后续同 key Save 看到被覆盖的原件。没有跨事务对象缓存、业务特例、新 API、参数或格式。

只优化当前 `ApplyWriteOperations` 构造的新版本；初次业务读取、旧责任/前序/attempt/组/target/指纹核验、启动恢复、导入兼容入口保持。回滚及 `ErrTxnTooBig` 子事务分别重建独立快照，不把失败事务的对象或计数发布出去。FIFO、storageMu、可靠提交后响应及原清理 hook 不变；本优化不消除调度、GC、Badger提交及后台确认竞争，不能承诺任意机器的 Save P99。

升级不需要业务改代码或开关；原 StoreID/policy 和既有卷格式门禁保持。同代卷必须停稳实际在途操作后回退；更早格式的单向迁移限制不变，不得删 mode/pending/history。性能及真实回归见[专项记录](archive/WRITE_BEHIND_TRANSACTION_SNAPSHOT_REUSE_2026-11-11.md)。
