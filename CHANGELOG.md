# 变更日志

本文记录 `github.com/digitalwayhk/core` 的重要变更，格式遵循 Keep a Changelog，版本遵循 SemVer。

## [Unreleased]

### Added

- 无。

### Changed

- 无。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 无。

### Security

- 无。

## [v1.18.12] - 2027-01-02

### Added

- 新增 `types.PublicCodeBackpressure`（`50302`）、`types.PublicErrorContract.BreakerExempt`、`types.NewBackpressureError` 与 `(*types.PublicError).WithBreakerExempt()`（仅对 HTTP `503` 生效且返回副本不修改原值）；`router.Response.GetError()` 跨服务往返自动恢复 `50302` 的熔断豁免标记。
- `pkg/server/mq.KafkaProvider` 基于 `ownerRedis` 实现包内 `lifecycleWorkerProvider` 与 `lifecycleWorkerReleaser` 跨实例租约协调及共享容量快照（`ownerRedis == nil` 时优雅降级为本实例执行），并在 `ReclaimLifecycle` 执行与 `DeleteRecords` 前校验租约 fencing。
- `pkg/server/trans/rest` 新增自有 `routeBreakerMiddleware` 接管 go-zero 默认 `BreakerHandler`（保持 `Middlewares.Breaker` 配置语义及默认开启姿态），对显式声明豁免的瞬态背压 `503` 作为中性样本免计熔断（既不触发熔断也不伪造成功掩盖真实 `5xx`），熔断拒绝输出标准 JSON `503`（`PublicCodeUnavailable`）并保留安全响应头；普通 `5xx`、未豁免 `503`（含 `50300`/`50301`/裸 `503`）与 `panic` 仍正常触发熔断。

### Changed

- 无。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修复 `KafkaProvider.EnsureLifecycle` 以 `policy.Retention.MinAge` 覆写 broker topic（含 DLQ）`retention.ms` 的语义冲突：`MinAge` 仅作为 Core 安全回收下限由 `ReclaimLifecycle` 执行。
- 消除 `KafkaProvider.InspectLifecycle` 每轮必调 `ListOffsetsAfterMilli(0)` 的冗余开销：按 `topic + partition + startOffset` 缓存首条消息时间戳并在回收推进后按需失效，同时在已缓存 `oldestTs > cutoffMs` 时跳过 `ReclaimLifecycle` 的冗余 `ListOffsetsAfterMilli(cutoffMs)` 查询。
- 修复 `hmacPublicError` 在 `ErrorKindUnavailable` 且带熔断豁免时丢失豁免标记的问题（仍不透传内部错误原文）。

### Security

- 无。

## [v1.18.11] - 2026-12-31

### Added

- 新增 `manage.IManageTargetResolver[T]` 可选泛型接口，允许分片或按业务键寻址的 Manage 控制器在 `Edit.Validation`、`Remove.Validation` 与 `Submit.Do` 中按业务键/分片键接管目标旧记录定位，替代默认按本地自增 `id` 的跨分片查询。
- 新增 `persistence/types.DefaultMaxPageSize`（`5000`）与 `types.SearchItem.{Truncated, TruncatedMessage}`、`view.TableData.{Truncated, TruncatedMessage}`（JSON 字段 `truncated`/`truncatedMessage` 带 `omitempty`，非截断响应字节不变）：`oltp.load`/`sqlload` 在 `Size > DefaultMaxPageSize` 发生实际截断时自动标记，并在 `manage.Search.Do` / 子表查询中自动透传；同步登记 `docs/codex/API_COMPATIBILITY_SURFACE.md` 并更新 `docs/ai/core-skill/manage.md`。

### Changed

- 无。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 无。

### Security

- 收紧默认按 `ID` 定位目标记录的校验语义：`manage.Edit.Validation`、`manage.Remove.Validation`、`manage.Submit.Do` 与 `entity.ModelList.Update` 改为 `Size=2` 探测；当跨分片/多结果集中同 `id` 命中多条记录时 fail-closed 返回 HTTP `409` / `PublicCodeConflict`（`record target is ambiguous`），杜绝静默取首条跨分片误改或误删。

## [v1.18.10] - 2026-12-30

### Added

- `v1.18.10-rc.2`：`nosql.SyncMetrics` 与 `observability.ReliableWriteMetricsSnapshot` 新增 `DispositionPaused`、`DispositionUnknown`、`DispositionHandedOff`（`ReliableWriteProvider` 按 `disposition_paused`、`disposition_unknown`、`disposition_handed_off` 导出并登记低基数白名单，`Metrics()` 零 Badger 扫描）；`nosql.WriteBehindFailureRecord[T]` 新增可选字段 `PausedAt` 与 `PreviousReason`（`json:",omitempty"`）；新增 `nosql.WriteBehindDispositionEvent` 脱敏技术事件及 `PrefixedBadgerDB[T].SetOnWriteBehindDispositionEvent` / `ReliableWriteStore[T].SetOnWriteBehindDispositionEvent` 回调（在本地事务与存储互斥之外触发并内置 `recover` 隔离 panic）；同步更新 `docs/codex/API_COMPATIBILITY_SURFACE.md`。
- `v1.18.10-rc.3`：新增 `config.KafkaMQConfig.FetchMaxWait` 配置（默认 `500ms`，范围 `[10ms, int32 max ms]`，负数/`<10ms`/超上限拒绝）及 `CORE_MQ_KAFKA_FETCH_MAX_WAIT` 环境变量覆盖；`CORE_MQ_KAFKA_MAX_CONCURRENT_FETCHES` 支持设为 `auto`/`unbounded` 显式切回按活跃 broker 自适应无上限。

### Changed

- `v1.18.10-rc.1`：优化 `nosql.PrefixedBadgerDB` / `ReliableWriteStore` 普通 write-behind 写路径与确认事务开销：普通模式后台确认与前台 `Save`/`SaveBatch` 在 `BatchCommitter` FIFO 内合并提交（含活跃单 actor 200us 搭便车窗口、`fgWritten` 精确冲突保护、错误回滚拆分降级与 3 阶段 `Close` 排空）；新增普通模式批量快路径（连续 `keySlab`/`wrapperSlab`、单 map / `n==1` 无 map、批内去重、新建键跳过冗余 `txn.Get(sqKey)`、单 `batchNow` 与 `>=32` 项并行 `json.Marshal`）；`GetCachedPendingSyncCount` 改为无锁原子镜像、新增 50ms 磁盘大小缓存、`TimeoutLimit` 零分配信号量快路径、响应通道池化及 `BatchCommitter` 切片复用；`ISyncAfterDelete` 读证明跳过冗余 `sha256`、`sqVerified` 跳过冗余 `txn.Get(sqKey)` 并将逐批同步日志降至 `Debugf`（严格保持 `SyncWrites=true`、`DetectConflicts=true`、`CorruptionPolicyFail` 及磁盘键与公开 API 100% 兼容）。
- `v1.18.10-rc.3`：`config.KafkaMQConfig.MaxConcurrentFetches` 默认值由固定 `2` 调整为 `0`（透传 `franz-go` `-1`，每 broker 最多 1 路并发 fetch），避免 3+ broker 集群固定全局上限小于 broker 数导致饥饿；同步更新 `CONFIG_RUNTIME_CAPABILITY_MATRIX.md` 与 `API_COMPATIBILITY_SURFACE.md`。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- `v1.18.10-rc.2`：补齐 `handler_timeout`、`handler_budget_exhausted`、`handler_capacity`、`target_budget_exhausted` 等迁移的 `write_behind_disposition_paused` / `write_behind_disposition_stalled` 脱敏告警日志、启动留存 `write_behind_disposition_paused_retained` 及 60s 限频告警，消除静默暂停/停滞盲区；为串行选批 `selectDispositionRoundAdaptive`、启动恢复 `bootstrapDispositions`、普通同步确认 `batchConfirmSyncedStatusRange` 与 `runPlainConfirmsDirect` 补齐 `badger.ErrTxnTooBig` 自动折半拆批提交，防止调度队列卡死。
- `v1.18.10-rc.3`：修复 3+ broker Kafka/Redpanda 集群下，默认 `MaxConcurrentFetches=2` 叠加 `franz-go` 默认 `FetchMaxWait=5s` 导致低流量 broker 饥饿尾延迟最高达 `5s` 的缺陷：默认透传 `kgo.MaxConcurrentFetches(-1)` 并显式下发 `kgo.FetchMaxWait(500ms)`（可通过配置/环境变量覆盖），补充基于 `franz-go/pkg/kfake` 的 3-broker / 5-broker 单 seed / 显式限流 2 饥饿封顶与环境变量覆盖确定性回归测试（`provider_kafka_fetch_concurrency_test.go`），并将 `kfake` 提升为 `go.mod` 直接依赖以保证 `go mod tidy` 零漂移。

### Security

- 无。

## [v1.18.9] - 2026-12-24

### Added

- 新增 `config.KafkaMQConfig.FetchMaxPartitionBytes`（默认 `1MiB`）与 `MaxConcurrentFetches`（默认 `2`）配置及负数校验，支持 `CORE_MQ_KAFKA_FETCH_MAX_BYTES`、`CORE_MQ_KAFKA_FETCH_MAX_PARTITION_BYTES`、`CORE_MQ_KAFKA_MAX_CONCURRENT_FETCHES` 环境变量覆盖，并同步更新 `CONFIG_RUNTIME_CAPABILITY_MATRIX.md`。
- 新增 `run.EnvShutdownForceQuitTimeout`（`CORE_SHUTDOWN_FORCE_QUIT_TIMEOUT`）与 `WebServer.ShutdownForceQuitTimeout` 停机强杀宽限期配置（默认 `25s`，边界 `[2s, 5m]`，非法或 `<2s` 安全回退 `25s`、`>5m` 夹紧 `5m`），以及 `ServiceContext.SetShutdownBudget`、`ServiceContext.GetPublicRateLimiter` 与无锁幂等 `rest.Server.ShutdownContext`。

### Changed

- 优化 `nosql.PrefixedBadgerDB` write-behind 处置确认与历史压缩热路径（`v1.18.9-rc.2..rc.4`）：引入 `commitDispositionResultBlockWithDelete`（恢复 `8` 项反护航调度量子与 `32` 项确认/压缩块）、单迭代器 leapfrog 清理空组索引、结构化快照深拷贝 `cloneDispositionSnapshot`（不支持类型回退 JSON）、带写感知的增量历史 GC 游标扫描（`beginHistoryGCScan`/`finishHistoryGCScan`/`noteHistoryGCWrite`）、`retireDispositionBatchState` 批量退场与 `sharedBadgerMaxGCRounds=4` 限制，消除历史压缩游标回滚、批量读写放大与压缩饥饿。
- 移除 `oltp/connection.go` 后台巡检中的同步强制 `runtime.GC()`（`performSmartGC` 改为无操作、`logCleanupStats` 不再手动触发 `runtime.GC()`），将 GC 回收交由 Go 运行时与 `GOMEMLIMIT`/`GOGC` 自主调度。
- 重排 `ServiceContext` 五阶段优雅停机顺序：在关闭托管资源与释放 `boot_owner` 之前先并行排空在途 HTTP、gRPC 与 HMAC 鉴权请求，按 `forceQuit - 5s`（默认 `20s`）下发停机预算，并严格保留托管资源关闭失败时不释放 `boot_owner` 的 fail-closed 语义。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修复 `RouteWebSocketHub.Notice` 广播放大问题（`v1.18.9-rc.1`）：当路由实例与消息同时实现 `IRouterHashKey` 时按 `targetHash` 定向投递，未订阅 hash 零发布/零分配返回；优先调用可选 O(1) `HasPeerSubscribedHash`；非定向广播精确区分 `deliverLocal` 与 `forwardPeer`；在 `routeWebSocketPendingNotice` 缓存 `hash` 消除 `handleNoticeEvent` 两次重复 `json.Unmarshal`。
- 修复 `CrossNodeNoticeBroker` 无界 goroutine 与死节点残留问题（`v1.18.9-rc.1`）：将无界 `go sendNoticeToPeer` 改为懒启动有界 worker 池（默认 `16` workers / `4096` 队列，队满非阻塞丢弃+原子计数+5s 限频日志）；新增 `NodeInfo` 短 TTL（`2s`）内存缓存与死节点订阅驱逐；对连续传输失败施加 per-peer 退避与限频日志；新增 O(1) `HasPeerSubscribedHash` 并保证 `DrainAndStop` 并发幂等安全。
- 修复 `MelodyManager.handleBufferFullError` 缓冲满重复日志与重复起关闭协程问题（`v1.18.9-rc.1`）：对同一 session 原子去重 `"buffer_full"`，确保缓冲满日志与 `50ms` 强制关闭协程最多各执行 1 次。
- 修复 `kafkaConsumerRunner` 仅命中 `highMsgs` 常规背压时调用 `PauseFetchTopics` 触发 `franz-go` 丢弃已拉取解压 `bufferedFetches` 造成重拉放大的问题（`v1.18.9-rc.1`）：改为在 `drainCh`/`50ms` ticker 上等待至 `lowMsgs`，保留 `highBytes` 与单分区毒丸隔离暂停。
- 修复冷启动首请求在 `proc.Shutdown()` 持锁排空期间触发 `observability` 指标惰性初始化（`metric.NewCounterVec` -> `proc.AddShutdownListener`）导致 ABBA 死锁的问题（`v1.18.9-rc.5`）：改为在 `pkg/server/observability` 包 `init()` 预注册请求与事件指标向量（保持默认 Prometheus 开关门闩）。
- 修复 `service/manage/view.go` 中 `modelToFiled` 在匿名嵌入结构体字段被外层覆盖时输出重复字段定义的问题：新增包内带匿名嵌入深度的 `walkModelFields`/`walkModelStruct` 与 `canonicalFieldKey`，按精确 Go `PropField` 与不区分大小写的规范 JSON 字段名执行外层覆盖去重并保序（多 `json:"-"` 互不碰撞但可按 `PropField` 遮蔽嵌入字段，`foreignItems` 同步按深度优先），主模型、子模型与 Search schema 一次生效。

### Security

- 无。

## [v1.18.8] - 2026-12-18

### Added

- 无。

### Changed

- 为 `kafkaConsumerRunner`（覆盖 `SubscribeReliable` 与 `SubscribeSharedKeyBatchReliable`）新增 `Prefetch`（`options.Count`）与字节高/低水位背压控制（通过 `PollRecords` 上限与 `PauseFetchTopics`/`ResumeFetchTopics` 控制在途队列）、指数退避递增策略（无 DLQ 时递增至 `30s` 封顶替代固定 `300ms` 循环）、单分区毒丸隔离暂停（`PauseFetchPartitions`/`ResumeFetchPartitions`）以及低基数运行指标（`prefetched_messages`、`queued_work`、`prefetch_capacity`、`consumer_queued_bytes`、`blocked_keys`、`consumer_paused_partitions`、`consumer_backpressure_pauses_total`、`consumer_partition_isolation_pauses_total`），并登记至 `observability` 允许列表。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修复 `SubscribeSharedKeyBatchReliable` / `kafkaConsumerRunner` 忽略 `Prefetch`（`options.Count`）且缺少拉取背压导致内存与 goroutine 无界膨胀的问题。
- 修复无 DLQ 无限重试模式下，单 key 持续失败以 `300ms` 死循环静默钉死整分区连续前缀位点的问题：补齐脱敏结构化告警日志（`mq_kafka_reliable_handler_failed`、`mq_kafka_reliable_poison_key_blocked`、`mq_kafka_reliable_key_recovered`、`mq_kafka_reliable_partition_paused`、`mq_kafka_reliable_partition_resumed`）、批次路径透传 `Backoff` 配置、失败指数退避与单分区隔离及槽位让渡保护健康分区进度。
- 修复 `KafkaProvider.SubscribeReliable` 返回的 `stopFn` 在 `cancel()` 后立即调用 `cl.Close()` 引起的停机竞态问题：`stopFn` 改为等待 `runner.run()` 完成 `cancelAndWaitPartitions()`、`<-commitDone` 与最终同步提交 `flushCommits(true)` 之后再关闭客户端，杜绝尾部位点丢失与重放。
- 修复 `WebServer.failureCallback` 收到运行期致命错误 `<-sc.Failure()` 后仅调用 `own.Stop()` 导致 `WebServer.Start()` 正常返回 `exit 0` 的问题：记录首个运行期致命错误并在全部业务与传输层优雅停机完成后由 `Start()` 传播 `panic`，确保真实进程以非零退出码退出以便编排与排障准确识别（正常 `Stop()` 与外部信号停机仍保持退出码 `0`）。

### Security

- 无。

## [v1.18.7] - 2026-12-14

### Added

- 无。

### Changed

- 无。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 无。

### Security

- 修复 WebSocket Bearer `logon`/`login`/`status` 响应中 `SessionResponse.ApiKey` 原样明文回显 `SessionRequest.Token` 的安全缺陷（Q-050）：Bearer 路径下 `SessionResponse.ApiKey` 固定返回空字符串 `""` 并清除未使用的附加 HMAC 字段，原有 HMAC 鉴权路径的掩码 `ApiKey` 行为与响应字段结构保持不变。

## [v1.18.5] - 2026-12-11

### Added

- 新增 `config.ClusterConfig.KeyedRouteHints`（`map[string]map[string]string`）、`cluster.PinnedConsistentHashBalancer` / `cluster.NewPinnedConsistentHashBalancer` 及 `router.ServiceResolver.SetKeyedRouteHints`：允许按服务为低基数热点 HashKey（如 `trades`/`positions` 的 `market:<id>`）固定健康首选端点以实现确定性均衡，被 pin 实例不健康时零抖动自动回退至 `ConsistentHashBalancer`，并同步更新 `CONFIG_RUNTIME_CAPABILITY_MATRIX.md`。

### Changed

- 优化 `nosql.PrefixedBadgerDB` disposition 写路径：缓存前缀哈希 `dispositionPrefixCached`、复用单次计算的 key/group 哈希并以 `strconv.AppendUint` + `strings.Builder` 替代热路径 `fmt.Sprintf`，保持磁盘键格式与序列化结构 100% 兼容。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修复 `router.ServiceResolver.ensureEntry` 未为 `DiscoveryProvider.Watch` 派生可取消 context、导致关闭/切换时 Consul 阻塞轮询延迟退出的问题。

### Security

- 无。

## [v1.18.4] - 2026-12-10

### Added

- 新增 `config.KafkaMQConfig.OwnedMaxBufferedMessages`（默认 `8192`）与 `OwnedMaxBufferedBytes`（默认 `64 MiB`）有界背压水位配置及负数校验。
- 新增 `KafkaProvider` 归属消费低基数运行时观测指标 `owned_queued_messages`、`owned_queued_bytes`（Gauge）与 `owned_backpressure_pauses_total`（Counter），并注册至 `observability` 允许列表。
- 新增 `manage.IManageServiceName` 可选接口、`ManageService[T].SetServiceName` / `ManageServiceName` 与 `WithManageServiceName`：允许下游独立服务仓库在目录名与服务名不一致时显式声明所属服务名，标准 CRUD 与自定义 `Operation[T]` 按钮统一生成 `/api/manage/<service>/<manage>/<cmd>` 路由。
- 新增 `persistence/types.ISchemaEnsurer` 可选接口与 `oltp.EnsureModels(action, models...)` 启动阶段显式建表预热入口（`Sqlite`/`MySQL`/`Postgres` 事务内禁止调用），并支持可选严格模式（`oltp.SetStrictSchema(true)` / 实例 `StrictSchema`）及 `entity.SetRequireExplicitAdapter(true)` 显式适配器检查。
- 新增 `docs/codex/README.md` 导航索引并建立 `docs/codex/archive/` 归档目录。

### Changed

- 为 `kafkaOwnedReader` 增加高/低水位背压控制：队列消息数或估算字节数触及高水位时通过 `PauseFetchTopics` 暂停 Broker 拉取并在消费释放至低水位后 `ResumeFetchTopics` 恢复（`reopenNeeded`/租约驱逐/关闭时立即退出防止死锁）；同步将 `ownedKeyCursor.queue`、`kafkaPartitionTracker.pending` 与 `kafkaKeyQueue.items` 纳入 `25%` 缩小 / 空切片释放机制。
- 补齐 `examples/01-simple-shop`、`examples/02-shop-payment`、`examples/03-shop-inheritance` 与 `examples/05-shop-casdoor-rbac` 的 `IInitializeService.Initialize()` -> `models.EnsureStorage()`（统一使用 `oltp.EnsureModels`）监听前存储预热接线，并更新 `README.md` 与 `docs/codex/UPGRADE_FROM_V1_3.md`。
- 将 `docs/codex/` 下 100 份历史日期专项报告与一次性审查 Prompt 归档至 `docs/codex/archive/`，同步更新全仓相对链接，并清理 `[Unreleased]` 中与历史版本重复的条目。
- 收敛 `pkg/persistence/database/oltp` 跨驱动公共辅助逻辑（`common_helpers.go`），并将 `sharedbadger.go`、`servicecontext.go`、`mysql.go`、`clickhouse.go` 按职责同包拆分为多个内聚文件，保持包名与公开 API 100% 兼容。
- 通过 `./scripts/update-public-api.sh` 将 `api/public-api/` 公共 API 基线从 `v1.12.0` 对齐至 `v1.18.4`（含 `v1.17.11` 已发布的 `config.RedisStreamMQConfig.Shards` 及本次 `KafkaMQConfig` 背压配置字段）。

### Deprecated

- 无。

### Removed

- 删除零引用历史废包与遗留空壳文件：`pkg/persistence/api`、`pkg/persistence/models`、`pkg/server/trans/quic`、`pkg/dec`、`pkg/fileserver`、`pkg/localization` 及 `pkg/server/safe/verify.go`。
- 彻底清理未调用内部死函数与长期注释掉的废弃代码块：`sharedbadger.syncBatchWithTarget` / `collectConfirmedDeleteCandidates`、`clickhouse` 时间维度物化视图死链路、`oltp.createInBatches`、`entity.ModelList.searchIdAndHash`、`servicebridge.publishOutboxWave`、`provider_kafka.buildRecord`、`provider_kafka_consumer.markDoneRange`、`routerstats` 不可达轮询辅助、`routerinfo.takeCache`、`Statistics.getServiceStatistics`、`buildWebBootstrap` 与 `manage` 遗留空校验辅助等。

### Fixed

- 收口 `service/manage/view.go` 外键推断规则：可空标量指针（如 `*string`、`*int`、`*bool`）按普通字段渲染，普通无 `<Field>ID` 且无关联标签的结构体静默跳过不再误刷外键错误日志；仅显式声明关联标签却缺失字段时记录错误并返回空外键配置。
- 修复 `router.NewRouterInfoWithOptions` 在包路径不含 `api` 段时直接按偏移切片导致的越界 panic，使其配合 `WithServiceName` / `WithPathResolver` 时能够安全降级解析。
- 恢复并对齐 `.github/workflows/ci.yml`（覆盖全部 `CI_QUALITY_GATE_MATRIX.md` `required/*` 门禁）与 `.github/workflows/ci-scheduled.yml`。
- 将 `router.Response` 未导出字段 `rawData` 改为 `*stdjson.RawMessage` 以恢复结构体可比较性，并修复 `TestRedisOwnedIdleAndReferencesRevisionBudget` 在未配置 `CORE_TEST_REDIS_ADDR` 时仅子测试跳过导致外层断言失败的问题。

### Security

- 升级根 `go.mod` 中 `go.opentelemetry.io/otel*` 至 `v1.47.0`、同步对齐 `tools/go.mod`，并在 `TestSecurityPatchedDependencyVersions` 锁定安全版本门禁。

## [v1.18.3] - 2026-12-05

### Added

- 合流 `v1.17.22` 热路径与可靠交付能力及 `v1.18.2` 全量安全/启停契约修复，并在 `routecache` 为带 `IRouterHashKey` 的认证路由提供 O(1) `ScopedHashKey` 缓存键生成，消除 `reflect + json.Marshal + sha256` 退化。

### Changed

- `oltp.MySQL`：`validateMySQLDBName` / `validateMySQLCharset` 改为零分配 ASCII 字节扫描；统一保留 `Clone()` 事务状态重置加固及 `hasTableWithResolved` 缓存命中先行与事务内禁 DDL 守卫。
- `persistence/types.SearchItem`：保留 `searchModelColCache` 列名映射缓存与 `strings.Builder`，将 `ValidateWhere()`/`isValidColumnIdentifier` 融入 `Where()`/`Order()`/`Group()`，使用 `strings.EqualFold` 与 `[]interface{}` 类型断言快路径消除堆分配与反射开销。
- `routecache.BadgerL2`：合并安全路径与锁冲突保护及无压缩紧凑参数配置。
- `router.ServiceContext.serviceAPIPayload`：`TraceID` 改为进程启动随机种子前缀 + `atomic.Uint64` 自增格式化，兼顾零系统调用与无 `stableIdentity` Panic。
- `transport/grpc.GRPCTransport`：在 `health()` 同时保留 3s 上限与 `healthCache` 2s TTL 缓存。

## [v1.18.2] - 2026-11-30

### Fixed

- 修复 `WebServer` 优雅停机顺序：`runServiceGroup` 与 `WebServer.Stop` 现通过 `proc.AddWrapUpListener` 与 `beforeStopService` 在任何传输层调用 `SetRunState(false)` 禁用稳定身份发号器与执行 `ReleaseBoot` 之前先排空所有 `types.IStopService` 业务协程，避免停机窗口触发 `stable generator unavailable: generator is closed` panic 并导致重启遭遇 `identity: boot owner conflict`。

## [v1.18.1] - 2026-11-28

### Added

- 新增可选接口 `types.IPreAuthErrorResponse`（`NewPreAuthErrorResponse(err error) types.IResponse`）：允许实现该接口的服务定制前置 JWT/HMAC 鉴权、Casdoor 撤销检查、Manage RBAC、`OnAuthRequest` 业务授权 Hook 及外部限流中间件阶段的公开错误响应外壳，并由 `rest` 注入 `TraceID` 与 `Host`；未实现该接口的服务继续保留既有默认 `{success:false, code:40100/40300, message:...}` 响应。

## [v1.18.0] - 2026-11-28

### Added

- 新增 `persistence/types.SearchItem.ValidateWhere()`、`SearchItem.ValidateSort()` 与 `WhereItem.Validate()` 查询安全校验方法，对条件字段名、操作符、关系连接词及括号配对执行白名单检查。
- 为 Manage 标准读写路由（`Operation[T]`、`Edit[T]`、`Remove[T]`、`View[T]`、`Search[T]`）新增请求池归还清理钩子 `Clean()`，并在 `resolveManageRouterOwner` 中支持首次 `New(owner)` 就地绑定与池借用实例隔离。

### Changed

- 收紧 OLTP 事务边界与 DDL 安全约束：`MySQL.HasTable` 禁止在活动事务内执行会引起隐式提交的建表/补列 DDL，服务启动阶段与测试夹具须预先调用 `EnsureStorage()`。
- 收紧管理端查询入参边界：`manage.Search.Validation` 前置执行 `ValidateWhere()`/`ValidateSort()` 白名单校验并显式拒绝 `WhereList`/`SortList` 中的 `null` 元素，在进入业务 `Do()` 之前统一返回 `400 ErrorKindValidation`。

### Removed

- 移除仓库根目录遗留的审查草稿、历史 skill 包及临时调试脚本（`COPILOT_TEST_COVERAGE_BUGS_ROUND5.md`、`COPILOT_TEST_COVERAGE_BUGS_ROUND6.md`、`core-backend-api.skill`、`stream_clear.sh`、`pending.sh`、`stream_info.sh`），并归档 `v1.16.1`、`v1.17.0`、`v1.17.1` 发布变更记录。

### Fixed

- 修复 Manage 写操作请求池隔离（`NewOperation`、`Add`、`Edit`、`Remove`、`Submit`、`Release` 及管理端绑定接口为活跃借用分配独立实例，仅未绑定原型就地初始化）与 `Edit`/`Remove`/`Submit` 多层嵌套及未导出匿名嵌入模型拷贝/空值保护；兼容消费方 `NewView(nil)`/`NewSearch(nil)` 包装路由首次 `New(owner)` 就地绑定并保留 `Search.New` 延迟 `ModelList` 加载；修复 `ToSearchItem`/`vsTops` 空过滤排序项空指针崩溃、`ModelList` 空接收者及 `load` 异常恢复二次崩溃、`View` 关联标签大小写解析与 `childSearch` 可信子表元数据绑定，并在 `docs/ai/core-skill/manage.md` 同步更新自定义操作 `New` 模板。
- 修复 OLTP/OLAP/本地存储隐患：`MySQL` `Clone()` 重置事务状态、禁止在活动事务中执行会引发隐式提交的建表/迁表 DDL 或回退 `m.db` 重放、`Raw`/`Exec`/`IsStatistical` 统一绑定活动事务；`Sqlite` 支持固定实例显式绝对路径、修正 `IsStatistical`/`Raw`/`Exec` 事务连接、`Clone()` 保留 `MmapSize`、`Rollback()` 必定复位 `isTansaction`；为 `Postgres` 补齐 `GetTransactionDB()`；修复 `local.GetDbFileInfo` 空指针风险与 `DefaultAdapter` 并发初始化/错误返回问题；修正 `ModelList` 唯一哈希检查传递模型上下文及 `BaseModel` 系列校验映射为标准 `PublicError`（400/422）与 `Response` 对 `41300` 及自定义五位错误码前缀分类。
- 修复路由器、缓存与集群服务发现问题：`serviceAPIPayload` 生成无锁 `TraceID`（避免未初始化 `snow` panic 与消耗业务 ID）；`HTTPTransport.Health` 拒绝 HTTP 5xx 且限制探活超时；`ChannelPool.genericReset` 递归清理值类型与未导出匿名嵌入及嵌套结构体（保留嵌入指针依赖）；`RouteCache` 跳过空 `GetCacheKey()` 防止键冲突并按请求用户隔离无自定义 `GetCacheKey` 的认证路由；`rest.Server` WebSocket 启动不再篡改共享 `Config.Timeout`；`RedisProvider` 补全节点发现指纹；`EtcdProvider.Deregister` 删除节点键而非写入永久离线脏键。
- 修复并发与运行时边界问题：`Melody` 空会话/空请求防护与 `SessionSubscriptions` 快照拷贝；`event.Stream` 用指针实体替代 `%p` 字符串取消订阅；`outbox` 退避计时下限钳制与 `RedisStreamProvider` 及时响应取消；`WriteBehind` 零重试间隔忙等与 `ReclaimStorage` 循环关闭检查；`SubscribeOwnedEvents` 在全流程成功后再提交 `ownedMetrics` 状态并避免失败重试时丢失指标 Provider 注册；修正 PromQL `ServiceRequestRateQuery` 运算符优先级括号及 `Aggregator` 缓存返回值切片隔离拷贝。

### Security

- 防护条件查询 SQL 注入：`types.SearchItem` / `WhereItem` 新增白名单校验并 fail-closed 返回 `"1 = 0"`，`manage.Search.Validation` 同步拒绝非法筛选、排序字段与空元素，关联查询 `foreignSearch`/`childSearch` 严格校验类型并锁定声明式外键元数据。
- 加固数据库与存储路径安全：`MySQL` 与 `ClickHouse` 对动态库名/字符集/TTLVolume 进行标识符白名单校验并参数化元信息查询，拒绝 `__unbound_market__` 或空 `IDBName` 回落；`local.GetDbPath` 收紧目录权限 `0o750` 并拒绝目录穿越；`BadgerL2` 校验目录安全性并禁止在文件锁冲突时因 `reset` 策略删库。
- 加固管理控制面鉴权与密钥边界：`AIProvider`（含同源代理 `AILLMChatCompletions`）与 `RuntimeTopology` / `RuntimeService` 启用 `WithAuth(true)`；`aiprovider.MergeProbeInput` 在变更 `BaseURL` 时禁止复用已存 `APIKey`；`QueryConfig` 未授权访问一律返回 `AdminView` 脱敏视图；`TestToken` 显式校验本地访问并禁止 `RemoteAccessManageAPI` 放行远端未授权签发。

## [v1.17.14 - v1.17.22] - 2026-12-01 ~ 2026-12-04

### Changed

- 完整合入 `hotfix/v1.17.14` 至 `hotfix/v1.17.22` 性能热点优化：原生 Redpanda/Kafka MQ（`SubscribeOwnedBatch` 直读分区）、`jsonv2` 快路径、直发批处理、`Badger` 直接删除与紧凑 WriteBehind/无压缩配置、Lock-free OLTP 热路径（`searchModelColCache` 列缓存与跳过 `COUNT` 查询）、分片限流器及本地 IP/XFF/JWT/Topics 缓存。

## [1.17.13] - 2026-12-01

### Fixed

- Redis 生命周期容量快照：standby 发布不再因快照"陈旧"返回 `ErrLifecycleCapacityUnknown`（reason=stale）。快照值新增第 4 段 `observedAtUnixMs`（读取侧仍兼容旧 3 段），键 TTL 放宽为 `4*Interval`，年龄 = 总 TTL − PTTL（单一 Redis 时钟），仍按 `2*Interval` 校验新鲜度，超限则回退直接探测；standby 命中快照后以约 `Interval/4~3/8` 的轻量周期重读（owner 间隔抖动最长约 `1.25*Interval`，叠加后恒小于 `2*Interval`）。不再需要设置 `CORE_MQ_LEGACY_LIFECYCLE_SNAPSHOT=1`（该开关语义保持）。滚动升级期间旧 owner 写的 3 段值仍可被新 standby 解析。
- 积压期 SharedKeys keyed 订阅的 PEL 扫描（`redisSharedPendingScript` 热路径）不再为每个未持有的 PEL 项返回完整消息正文（如 ~3.9KB 的 `funds.settlement.applied`，积压时曾造成单 Redis 268GB 出站）。新增 `redisSharedPendingOrderingScript`：未持有项只返回 `ordering_key` 身份提示，正文在该项成为准入候选时才用既有 `pendingBodies` 取回；fence、至少一次、同 key 顺序和 ACK 语义不变，带 scope 的 ownership 读取保持原脚本。实测每次 32 项扫描出站从约 134KB 降至约 2.9KB。
- ownership 预期流程不再产生 Redis `error_reply`：声明键已被持有（原 `OWNER_BUSY`）、Ready 未公布（`Validate(ready=true)` / `Resolve` 的 `OWNER_NOT_READY`）改为脚本返回码，Go 调用方仍得到 `ownership.ErrBusy` / `ErrNotReady`，不再计入 EVALSHA `failed_calls`。其余 `OWNER_UNKNOWN`/`OWNER_FENCED`/`OWNER_MODE_CONFLICT`/`SHARED_GROUP_MODE_LOST` 等表示真实元数据/模式/fence 异常，保持错误。

### Notes

- 调查 mq-redis-c ~15% EVALSHA failed_calls：热路径来源为 ownership Acquire 竞争（`OWNER_BUSY`）及恢复期 Validate/Resolve（`OWNER_NOT_READY`），已转为返回码；若升级后仍有失败率，请用 `INFO errorstats` 区分剩余类型（`SHARED_GROUP_MODE_LOST`、`OWNER_UNKNOWN` 为需排查的真实异常）。

## [v1.17.12] - 2026-11-30

### Fixed

- 修复多主分片 Redis Streams（`ServerConfig.MQ.RedisStream.Shards`）启用后，服务初始化认证撤销与路由缓存跨节点内部通知失败（`custom MQ provider does not support framework internal notifications`）：
  - `pkg/server/config`: 新增 `RedisStreamMQConfig.ResolveHomeShardConfig()`，在配置 `Shards`（即使顶层 `Addr` 为空）时解析 `DefaultShard` 的地址、DB、前缀与 `ClientName`；
  - `pkg/server/mq`: 导出 `IsBuiltinRedisStreamProvider(MQProvider) bool`，识别 `*RedisStreamProvider` 与内部 `*routedRedisStreamProvider`，同时对自定义注册 factory 保持 fail-closed 拒绝；
  - `pkg/server/router` 与 `internal/controlnotify`: 通过 `IsBuiltinRedisStreamProvider` 和 `ResolveHomeShardConfig()` 将内部广播通知定向连接到 `home` 分片（连接命名追加 `:notify`），并在单元测试与真实多 Redis 分片回归测试中验证跨副本广播与零历史键留存。

## [v1.17.11] - 2026-11-30

### Added

- `ServerConfig.MQ.RedisStream` 新增 `ClientName`、`DefaultShard` 与 `Shards`（`RedisStreamShardConfig`）配置，支持按 `subject` 精确匹配、前缀最长匹配与默认分片回退的 Redis Streams 多主分片路由（`routedRedisStreamProvider`），并在路由指纹冲突、跨分片 DLQ 与 `Ownership` 跨非 home 分片时执行 fail-closed 拒绝；`mq.BuildManager` 对 `redis-stream` 配置错误统一返回 `ErrProviderConfiguration` 并保留原始故障原因。
- `pkg/server/ownership` 新增 `ReferenceRevisionStore` 与 `Options.SubscribeWakeup`，以及 `pkg/server/mq` 新增 `XREAD BLOCK` 轻量唤醒监听，供 `SubscribeOwnedBatch`、`SubscribeReliable`（含 `SharedKeys` 与串行组）在长租约/闲时场景维持低唤醒延迟的同时减少空轮询开销。

### Changed

- 降低 Redis Streams MQ 闲时命令放大：合并 Owned 扫描与观测共享槽（按 `consumerKey` 防重并严格在唤醒/认领/ACK/失败后失效）、用 `ReferenceRevision` 单次 `GET` 门控 `References`、`CloseGateway` Lua 内同步递增值以保证及时收敛、取消冗余 pre-ACK `renewOwner`、Owner 协调写入生命周期容量快照供 Standby 读取（缺失或过期 fail-closed 回退全探测）、节流清理零 pending 长闲置 Consumer，并在 Redis 连接命名中显式区分 `:cmd` 与 `:blk` 角色。均保留 `CORE_MQ_LEGACY_*` 环境变量回退开关。

### Fixed

- 修复 `ownership.Runtime.runKey` 在 `Step` 返回错误后未隔离唤醒通道的问题：进入 `Step` 前排空残留唤醒信号，且在 `err != nil` 错误退避窗口内仅等待 `ctx.Done()` 或 `timer.C`，避免在途消息唤醒旁路退避窗口导致同 key 批次越序重试。

## [v1.17.1] - 2026-11-27

### Added

- 新增显式 `ServiceContext.PrepareGRPCDrain(ctx, handoff)`（及配套 `cluster.RedisProvider.WithdrawOwnedDiscovery`、`LegacyMachineIDLease.WithdrawDiscovery` / `AppliesTo`、`MembershipManager.WithdrawOwnedRedisDiscovery` / `WithLegacyRedisMembership`、`grpc.Server.BeginPreDrain` / `WaitPreDrain`），用于 Redis stable 或 legacy `AutoMachineID` 服务在停止容器前先将 gRPC 健康切换为 `NOT_SERVING` 并定向摘除 Redis 服务发现（保留持久 owner 与编号槽位），等待 `handoff` 窗口后再优雅等待已受理 RPC 排空而不自行退出进程；支持使用原 `handoff` 幂等重试，详见[消费方兼容性矩阵](docs/codex/CONSUMER_COMPATIBILITY_MATRIX.md#v1171grpc-预排空pre-drain)。

## [v1.17.0] - 2026-11-26

### Added

- 新增 `ServiceContext.CallServiceUseApiWithPreSendReselect`，供后台专用只读调用显式启用。首选端点在业务发送前传输预检失败时，最多从同一发现快照再预检一个不同物理端点。健康路径仍只有一次预检和一次业务发送，发送开始后不改投。普通、写入、指定实例与 keyed owner 调用沿用原入口。

### Fixed

- Redis legacy `AutoMachineID` 将编号占位和 RUNNING 公告分离，完成服务初始化及 REST、gRPC 监听就绪后才加入发现。初始化期间收到 SIGTERM 时沿用 go-zero 停机回调，保留执行中的占位并阻止后续公告，退出后释放原实例占位。混版滚动和旧版回退须核对槽位释放或自然过期，详见[消费方兼容性矩阵](docs/codex/CONSUMER_COMPATIBILITY_MATRIX.md#v1170-候选redis-legacy-就绪与只读预检改选)。

## [v1.16.1] - 2026-11-25

### Changed

- 标准 Manage Search 从模型声明取得本次查询的字段和子表元数据。展示选项及语言由 View 请求生成。自定义 Search Hook 如果依赖展示字段标志校验筛选或排序，应在对应 Search Hook 声明查询约束。调用 View/Search 工厂的扩展应使用 `New` 返回的请求实例。

### Fixed

- 隔离标准 Manage View、Search 的池内请求实例与列表，修复并发时结果、分页总数、下拉选项及语言串用。
- 修复标准 Manage Search 首次查询缺少字段转换元数据的问题。查询沿用模型字段别名、精确类型及子表定义，市场目录等展示 Hook 由 View 执行。
- 修复首次并发借用 RouterPool 时的初始化竞态。各路由按需发布有界池，稳态借还沿用原有生命周期，WebSocket 长订阅继续独立创建和释放。

## [v1.16.0] - 2026-11-23

- 新增显式ServiceContext.SubscribeSharedKeyBatchEvent及可选Provider批量合同：原SharedKeys组内取同键已就绪连续前缀，最多MaxBatch、不等凑批，复用原N/W、key token、续约、PEL恢复及全部成功后的fenced ACK。
- 保持原单条入口与Options可比较性；不同类型/重叠处理器保序，MaxBatch为上限。Redis支持，缺能力/自动DLQ组合明确拒绝，原策略不静默降级。无新配置、消息或组持久格式；停稳原回调后启用，原ID幂等及旧/新进程滚动边界见[正式指南与证据](docs/codex/archive/SHARED_KEY_BATCH_DELIVERY_2026-11-23.md)。
- 真Redis/MySQL与正式旧模块独立PID接管、回归及差轮分别记录，事务减少不等于P99或消费方容量通过；未操作Bitzoom/Full-E4。

## [v1.15.0] - 2026-11-18

- 新增显式Options.GroupWork、实例共用GroupWorkBudget及ServiceContext.NewOwnedWorkBudget；同租约内独立SQL组真实完成后推进后继，不等无关慢组，保留同组前序、有限身份/固定worker和真实退出。
- 新增显式SharedFenceTransaction/CheckFenceShared共享锁定当前读；原Step、排他Check/Activate及Ready/恢复/续租/SQL幂等保持。无新配置、Manifest/卷/消息格式；启用需要应用原模型回调及SQL适配。
- 真实Redis/MySQL、普通/race、独立PID原schema/SIGKILL、例11固定/动态/保全迁移/mTLS/双Gateway WS通过。原生三轮8s对照新P99仍514–611ms，首次探索FAIL保留，不宣称消费方功能或容量通过。[接入与验收](docs/codex/archive/OWNERSHIP_SQL_INDEPENDENT_GROUPS_2026-11-18.md)。

## [v1.14.1] - 2026-11-17

### Fixed

- 将Ownership快照已提供的directory_keys及8个目录错误/撤销/恢复counter加入原Collector固定白名单，恢复原有低基数观测链，并补正固定Keys目录长度初始化；类型、单位、已知零与未知缺失边界保留，动态名不放行。无新API、配置、依赖或持久格式，不变更归属或业务调度。升级与验证见[专项报告](docs/codex/archive/OWNERSHIP_METRICS_EXPORT_GAP_2026-11-17.md)。

## [v1.14.0] - 2026-11-17

### Added

- 新增显式 `ownership.Observation.BlockedDue`，表示应用从持久事实核实的 Due 阻挡子集。全来源已知、全部到期项确实阻挡且没有其他工作时，可保持原归属；Due、原件和 LastConfirmed 不伪装为空或进展。SQL持久任务复用现有 OwnershipStore / StartRuntime，不新增队列或绑定原MQ。

### Changed

- 解除阻挡后给可执行工作原有 Stall 资格窗口；Step 错误、未知观测、Execution、续租和 SQL fence 保护保持。旧零值与默认JSON、API入口、Manifest指纹、预算及持久格式不变，无需迁移卷、重建消费组或清消息。相关owner须升级并接应用真实分类；旧实例仍按旧停滞语义。见[接入](docs/codex/OWNERSHIP_SQL_TASKS_GUIDE.md)和[真实验收及边界](docs/codex/archive/OWNERSHIP_BLOCKED_DUE_2026-11-17.md)。

## [v1.13.6] - 2026-11-17

### Fixed

- 普通Redis SharedKeys在原PEL页内用go-redis有界pipeline取回最早可准入候选正文，消除逐条网络往返；原W/N、50ms重试、同key屏障、fence、成功后ACK及Owned单项读取保持。无新API、配置、依赖或持久格式。

### Changed

- 真实8候选8→1往返RED/GREEN、三进程多轮、原生2分钟租约SIGKILL恢复与普通/race验证通过。受控网络下后继间隙下降，但仍有竞争/调度成本；1ms回包代理不等于现场idle PING或主窗RTT，不宣称全部现场延迟或容量已解决。详见[精确结果、失败和升级](docs/codex/archive/REDIS_SHARED_KEY_SUCCESSOR_GAP_2026-11-17.md)。

## [v1.13.5] - 2026-11-16

### Fixed

- 显式 IndependentGroups 的 target 结果不再持执行控制锁等待本地确认；已退出回调的组和槽由既有短内存锁归还。沿原 FIFO 最多合并相邻同 store 的 8 项确认及原字节预算，不跨前台保存或元数据屏障。真实本地提交之后才更新 pending、计数和清理 hook；版本、指纹、attempt、BatchID、未知结果及关闭恢复保护保持。

### Changed

- 无新公开 API、配置、依赖或持久格式；普通 v1.13.4 路径和旧有界零值行为保持，已启用独立组者升级即可。确认事务数约减少 80%，但同机受控延迟目标的 Save P99 有回退，不代表前台长尾或消费方容量通过。04 首轮额外启停竞态和恢复请求 500 未在本专项修复，原始失败与后续通过分别保留。详见[验收、兼容和风险](docs/codex/archive/WRITE_BEHIND_CONFIRMATION_CONVOY_2026-11-16.md)。

## [v1.13.4] - 2026-11-16

### Fixed

- 普通UseWriteBehind复核与本地确认仅在同库、完整key、非零已提交MVCC、原UpdatedAt及实际重读编码SHA256匹配时免除重复完整业务编解码；首次target仍取得真实T，变更/缺证明/非标准封套回退原codec，重复key不重复扣pending。
- 标准技术封套更新保留原Item编码及未知字段，真实本地确认提交后才计数和安排原清理hook；坏原件、CAS、部分未知、tombstone与新PID恢复保护不变。

### Changed

- 无新公开API、配置、依赖或卷格式，无需切有界模式或清理原卷。多轮后台分配下降，Save P99仍有差轮；本轮不含锁/Prefix/yield/compaction调整，不代表消费方SQL、端到端或容量已通过。见[实际验收及升级](docs/codex/archive/PLAIN_WRITE_BEHIND_CONFIRMATION_2026-11-16.md)。

## [v1.13.3] - 2026-11-16

### Fixed

- 独立组write-behind在原预算/cursor内跳过真实target在途组的重复queue Seek；失败handler到期与同组屏障保持。
- 普通SharedKeys按原有限window保留尾PEL身份提示，Owned固定/动态reader按原PendingWindow复用分类；不缓存正文，实际准入仍重取原件并走原fence/成功ACK。
- Owned分类来源限Go进程内私有类型，Broker附加字符串字段不能冒充。无新API、配置、依赖或持久格式，升级不清PEL或重建scope。

### Changed

- 不包含锁专项WIP。真实扫描成本改善与Save P99分开验收，后者未证明改善；消费方功能/UAT/容量为NOT_RUN。详见[验证、资源及升级边界](docs/codex/archive/RELIABLE_PENDING_SCAN_FIX_2026-11-16.md)。

## [v1.13.2] - 2026-11-16

### Fixed

- 补齐零字节memtable回收中断后的首次打开恢复，覆盖共享/独立Badger、authstate与Badger L2；规范命名、单链接普通零文件在同目录独占锁下才可处理，业务原件/索引/非空WAL均不清理。默认生效，无新增业务配置。未验证平台沿原行为，不能把本窗口修复当全部损坏恢复能力。

## [v1.13.1] - 2026-11-16

### Fixed

- 补齐v1.13.0独立组手动排空的通知：应用确认B1或等待期间新Save可立即唤醒B2，而不继续等无关在途A。沿原统一通知入口；手动等待沿原MinRetryInterval有界复查已授权重试的到期资格，无新后台线程、不增worker、不提前确认；默认及存量卷不变。新增受控选批/等待间隙RED→GREEN及普通/race回归，启用新能力请使用此补丁或更高版本。1.13.0 tag保持原提交。

## [v1.13.0] - 2026-11-16

### Added

- 同store显式独立组执行选项与固定target worker；手动/自动共享有界执行池，各组真实确认后可补充后继。
- 失败处置观测增加 TargetActive/TargetQueued/TargetLimit，示例07组合根可显式透传，04/07默认行为不变。

### Changed

- 新模式每次target仅一组首并独立BatchID；短执行互斥保留选批和确认，实际未退出回调保留组/槽。原版本、指纹、attempt、失败处置、确认后hook及终态保留不变。
- 没有新增配置字段、依赖或持久格式；原StoreID/policy和同代卷兼容，停稳后显式启用。小target可能增加调用和确认事务数，不承诺Save P99或消费方容量。见[接入及边界](docs/codex/WRITE_BEHIND_INDEPENDENT_GROUP_DRAIN_GUIDE.md)。

### Fixed

- 显式独立组执行避免健康组因无关慢组尚未返回而无法本地确认和推进后继；默认整批合同不变。不同key哈希条带碰撞不重新串行target，强制本地删除仍排他；真实选批过大有界缩块，不重复消费attempt。

### Security

- 不清pending/历史、不提前确认、不关闭可靠刷盘；无消费方部署授权扩展，组件验证不等于业务UAT/容量通过。

## [v1.12.1] - 2026-11-14

### Fixed

- 修复普通Redis SharedKeys会话重复读取已知PEL正文的放大；ID元数据合计不超过原window，原PEL分页/顺序/fence/ACK保持。生命周期acquire与standby可恢复超时复用原轮次余量补读容量，不放宽stale或硬限。见[验收和角色升级](docs/codex/archive/REDIS_PENDING_CAPACITY_BUDGET_2026-11-14.md)。

### Changed

- 无新增API、配置或卷格式；producer与普通SharedKeys consumer须按实际角色分别升级，Owned reader本轮不带提示。EVALSHA未纳入生产，不承诺消除全部stale或现场异步长尾；原件/fingerprint/SQL fence保持，不清数据。

## [v1.12.0] - 2026-11-13

### Added

- 新增可靠本地读取门面 `ScanLocalPage`：正limit/框架上限、范围绑定cursor、键数/原始字节预算、精确Prefix、取消/关闭和错误不跳过。旧API、配置与卷不变；每页独立快照，不承诺跨页一致。见[正式指南](docs/codex/RELIABLE_LOCAL_SCAN_PAGE_GUIDE.md)。

### Changed

- 无需新配置或迁移；恢复须显式改用新门面，旧ScanLocal非正Limit仍全量。分页限制一次材料化，消费方准入/fence/重放及必要状态折叠另验，不宣称OOM或容量已通过。

## [v1.11.3] - 2026-11-13

### Fixed

- 修复内置生命周期owner完整Inspect超时未独立刷新容量的路径缺口：仅可恢复超时且原整轮有余量时补一次轻量读取；完整错误/计数、回收门禁、4s示例新鲜度和hard容量保持。增加原entry固定原因诊断、9项低基数counter和限频状态日志，无新API/配置/持久格式。见[验收与边界](docs/codex/archive/LIFECYCLE_OWNER_CAPACITY_REFRESH_2026-11-13.md)。

### Changed

- 语义/fence/取消与deadline同时出现时优先保留安全错误，禁止误触发容量降级；legacy自定义Provider不增加轻量读取。容量补读失败保持unknown，真实硬限仍Backpressure。固定逐Subject诊断与Prom聚合分别取证，不承诺全部现场unknown/异步积压已解决。

## [v1.11.2] - 2026-11-12

### Fixed

- 修复 Outbox 在健康满批持续时失败 OrderingKey 的重试饥饿；沿既有 Interval 恢复资格，Notify 同窗口最多提前一次，失败屏障集合有界。保留 earliest-first、发布后确认、同 key 前序及 at-least-once；无新增 API、配置、依赖或卷格式。详见[验证及背压边界](docs/codex/archive/OUTBOX_RETRY_FAIRNESS_2026-11-12.md)。

### Changed

- 消费方原接线无需新参数；Notify 对失败资格的提前恢复限每窗口一次。有限屏障预算、未实现 SkipBlocked 的查询窗口和同批回调等待边界明确保留，不声称解决全部业务延迟或容量问题。

## [v1.11.1] - 2026-11-11

### Fixed

- 有界可靠写的新wrapper在同一实际事务内复用独立快照及已核验规范字节，省去重复完整回读/解码。自定义codec/不支持类型或双JSON字节差异保留原路径；原FP/ID、前序/attempt/组、TooBig/回滚及恢复保护保持。

### Changed

- 无公开API、配置、依赖或卷格式变化，无需消费方开关；可靠刷盘及FIFO不变。持续窗口收益有范围，排空和部分短窗有回退，详见[完整验证](docs/codex/archive/WRITE_BEHIND_TRANSACTION_SNAPSHOT_REUSE_2026-11-11.md)。Core组件结果不代表消费方UAT或容量。

## [v1.11.0] - 2026-11-04

### Added

- 普通用户签名前 Hook 可通过可选 `ITokenUIDMutator.SetTokenUID` 设置展示用 JWT `uid`；原始认证身份由保留字段 `auth_identity_uid` 携带，既有接口不变。

### Security

- 展示编号不改变服务端认证 UID、Casdoor 在线校验、撤销、WS 或秘密 Claim 加密身份；Manage/ServerManage 禁止设置。启用前先升级全部验证端，不能与旧验证端混用，详见 `docs/codex/archive/TOKEN_DISPLAY_UID_2026-11-04.md`。

## [v1.10.0] - 2026-11-04

### Added

- 有界 write-behind 在固定回调背压时，按既有 ScanLimit 有限保留同进程当前尝试的原错误链；现有 disposition metrics 新增 CauseRetained/CauseCapacity/CauseOverflow。

### Changed

- 无需新增配置，policy指纹、StoreID、持久格式、worker/queue、预算及顺序保护保持；溢出或重启缺证明仍保留原件并由应用保守处置，不自动恢复旧paused。v1.9.1同代卷兼容，v1.7.1旧卷的既有迁移边界不变。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 隔离一轮旧Unknown与新target错误，按ID/版本/指纹/target attempt/BatchID核验原错误归属；仅已提交Unknown可保留，旧证明不能用于新attempt或新版本。详见[验收与升级](docs/codex/archive/WRITE_BEHIND_DEFERRED_CAUSE_2026-11-04.md)。

### Security

- 不序列化任意error，不从错误文字反造结果，不输出payload/身份/凭据或改变SQL事实；不提前确认或扩大重试预算。

## [v1.9.1] - 2026-11-03

### Added

- 无。

### Changed

- 无公开API、配置或存储格式变化；v1.9.0部分迁移卷沿用原检查点，原StoreID/policy及应用Group不变。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 有界终态首次导入在组标记已经不存在时免除跨块重复空组Seek和删除墓碑；点读属于当前事务最终写集，有标记仍保留精确范围核验，不弱化顺序、未解决原件、冲突/回滚和恢复保护。详见[修复记录](docs/codex/archive/WRITE_BEHIND_EMPTY_GROUP_MIGRATION_2026-11-03.md)。

### Security

- 未新增外部入口、依赖或日志字段；原可靠刷盘与新旧格式门禁保持。

## [v1.9.0] - 2026-11-03

### Added

- 有界失败模式新增`WriteBehindTerminalRetention`有限额外审计预算，以及`CompactWriteBehindHistory`/`WriteBehindHistoryUsage`正式运维与分类占用入口；独立Admin可有限调用原生GC。

### Changed

- 有界模式终态默认不保留完整Item载荷，轻量身份在诊断宽限及引用解除后回收；未解决原件和业务删除hook保持。存量绑定分页导入并单向转换格式门禁，原StoreID/policy不变，禁止旧二进制直接回开；迁移说明见[指南](docs/codex/WRITE_BEHIND_TERMINAL_RETENTION_GUIDE.md)。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修复completed/superseded成功历史及历次批次永久保留，回收时保留前序、原版本/指纹、批次确认集合和实际回调引用；不跳过未解决责任，不删除业务副本或清pending。

### Security

- 新格式在旧有界绑定入口明确拒绝，禁止删门禁或新旧混开；不新增HTTP入口、输出原件或改变可靠刷盘要求。

## [v1.8.1] - 2026-11-02

### Fixed

- 内部白名单预期拒绝改为类型化Forbidden/HTTP403/40300，保留ErrInternalCallerForbidden的error静态类型及errors.Is；匿名损坏JSON在Parse前拒绝，可信mTLS调用继续可用。

- Gateway引用心跳改用既有服务级同步转发器注册表，启动期取得MQ句柄；关闭取消并等待实际刷新及worker退出后才关闭引用租约，已关闭运行时不能复活引用。
- RegisterOwnedKey/CallServiceOwned和内部Resolver读取使用原生命周期锁快照，停止后新调用明确失败，锁不跨外部操作；未知副作用不自动重试。
- 真实进程验收核对实际退出错误及退出race日志，不再忽略业务断言完成后的清理失败。保留原mTLS、用户隔离、归属fence与WS恢复合同，无新生产API、配置或持久格式。详见[修复记录](docs/codex/archive/OWNERSHIP_WS_SHUTDOWN_RACE_2026-11-02.md)。

## [v1.8.0] - 2026-11-02

### Added

- 显式`Manifest.DynamicKeys`与受信`ServiceContext.RegisterOwnedKey`，已有Runtime分页发现追加key；普通/有界可靠消息、SQL fence、恢复、Ready与原ACK链复用。Provider须声明完整动态能力；不支持者拒绝，不从消息或Gateway输入自动登记。
- 正式`MigrateOwnershipKeys`维护入口保留原Stream/组/PEL/消息ID/游标/sequence/SQL下界，将固定scope迁入动态合同。固定默认JSON/指纹不变，新增持久模式不得新旧混跑或直接降回旧版，详见[动态key指南](docs/codex/OWNERSHIP_DYNAMIC_KEYS_GUIDE.md)。

### Fixed

- 动态目录观察累计计数归属Provider，订阅关闭不回退或丢失历史观测。
- 合法未登记key不再污染无关key的观察；原W与未登记预留U在Redis原子读取中分别计费，动态总PEL有界W+U，耗尽仍明确背压，同OrderingKey不越过未完成前序。
- 已有归属Gateway心跳有界重放当前会话订阅摘要，恢复新进程/同peer标识的正式WS中继索引，保留退订/关闭、同服务mTLS与用户隔离。SQL提交、owner Ready、中继恢复与Notice尽力交付保持不同边界。

## [v1.7.1] - 2026-11-02

### Fixed

- 修复跨进程菜单搜索空表初始化及 UpdateMenu 误用受禁止的 ServerManage RPC 导致500：改走仅内部传输识别的只读菜单快照协议，逐副本校验和失败不落库保持。无数据库格式或新配置；所有被发现节点均须升级，混合旧节点明确失败。

### Security

- 菜单快照仅接受认证服务身份且核对 SourceService/TargetService，不注册 HTTP 路由、不读取业务数据或配置；保留所有既有 ServerManage 拒绝与WS边界。真实双进程 mTLS、无证书/伪造来源拒绝及重启后菜单读取见 [修复记录](docs/codex/archive/INTERNAL_MENU_SNAPSHOT_FIX_2026-11-02.md)。

## [v1.7.0] - 2026-11-01


### Added

- 新增显式 PostgreSQL OLTP 支持、`StorageConfig`/统一工厂和可选中性聚合能力。驱动选择集中在模型组合根；业务、Manage 和统计定义不增加数据库分支。默认数据库选择保持，切库不自动搬迁数据；07 旧 MySQL DSN 与协议选项保留。详见 [存储指南](docs/codex/POSTGRESQL_STORAGE_GUIDE.md)。

### Changed

- 统计执行下沉到持久化层；未知驱动不再按 MySQL 执行，显式方言与实际连接不一致时报错。SQLite 周桶统一 ISO 周年，例如 2021-01-01 从 2021-W00 变为 2020-W53，需核对历史报表与快照。MySQL ManageStore 连接最大生命周期从不限变为30分钟；这些共享行为变化在未启用 PostgreSQL 时也生效。迁移说明见 [v1.7.0 发布说明](docs/codex/archive/RELEASE_V1_7_0_2026-11-01.md)。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 修正跨方言原生查询包装、自定义列名引用和聚合执行；PostgreSQL 唯一冲突映射409、金额新列映射numeric，并在启动初始化表/关联及索引。保留主线 v1.6.4 及之前的连接池恢复和可靠写修复。

### Security

- 无。

## [v1.6.4] - 2026-10-31

### Fixed

- 修正有界write-behind后台选批的target/group/具体queue底层范围；复用绑定既有mode提交版本的target范围结果，绑定前完成冷核验。同轮选中快照在BatchID就绪后只写一次，不变cursor不重复写；保留原FIFO、事务核验、有限预算、失败屏障及v1.6.3空组修复。详见[修复与证据](docs/codex/archive/WRITE_BEHIND_SELECTION_CONTENTION_2026-10-31.md)。

### Changed

- 更新权威skill、正式指南和04/07说明；API/配置/格式/StoreID/policy不变，无新开关或卷迁移。选批工作下降，但整体Save P99没有一致改善；Mac异常轮及既有Badger恢复FAIL全部保留，不宣称全面性能验收。升级、回退与NOT_RUN见[发布说明](docs/codex/archive/RELEASE_V1_6_4_2026-10-31.md)。

## [v1.6.3] - 2026-10-31

### Fixed

- 修复有界 write-behind 前台 Ready 版本替换中的重复空组核验：比较旧新实际组身份，同组补新跳过临时空组核验；跨组在每个实际 Badger 事务最终写集上去重，并用底层 IteratorOptions.Prefix 限定目标组。回滚及过大事务拆分不共享收集集合，保留原件、历史、版本与顺序保护。详见[修复与证据](docs/codex/archive/WRITE_BEHIND_DISPOSITION_GROUP_FIX_2026-10-31.md)。

### Changed

- 更新权威 skill、Badger 参数验证边界及07可选2P资源配置；不改变生产默认、公共API、policy或卷格式，无需应用新增配置。历史场景P99改善不代表所有负载提速；分散跨组负载的取舍、既有偶发恢复失败及消费方升级边界见[发布说明](docs/codex/archive/RELEASE_V1_6_3_2026-10-31.md)。

## [v1.6.2] - 2026-10-31

### Fixed

- 修复有界write-behind后台逐条确认放大可靠本地提交并争用前台的路径：按条数/编码预算分块、实际过大二分，真实提交后才计数/清理；有界ReliableWriteStore复用既有FIFO，确认量子固定8项（直接PrefixedBadgerDB最多32项），瞬时空闲不放大块，组索引维护复用无value预取迭代器；满队列Close唤醒未接收前台，已接受请求继续等待真实提交。保留原版本/指纹、未知结果、有限预算、组屏障、回收及原卷恢复。详见[实施与证据](docs/codex/archive/WRITE_BEHIND_BATCH_CONFIRMATION_2026-10-31.md)。

### Changed

- 有界store自动复用既有FIFO本地提交面，并增加只读事务/等待观测；无需新增配置，不改持久格式。持续P99仍72–76ms，性能未完全验收；升级、回退及NOT_RUN见[发布说明](docs/codex/archive/RELEASE_V1_6_2_2026-10-31.md)。

## [v1.6.1] - 2026-10-30

### Fixed

- 修复有界 write-behind 的 target 成功及应用显式 Confirm 在本地确认提交后遗漏 `IsSyncAfterDelete` 异步清理；复用原版本保护，保留 false、新版本 pending、非成功处置及完整失败历史。内存清理队列的关闭/重启边界不变，旧版已确认残留不会因升级自动回收。详见[修复与验收](docs/codex/archive/WRITE_BEHIND_LOCAL_CLEANUP_2026-10-30.md)。

### Changed

- 有界模式现在与普通模式一致，在真实本地成功确认后调用既有删除 hook；返回 true 才回收原版本。无需新 API 或配置，存量残留与关闭/重启边界见[发布说明](docs/codex/archive/RELEASE_V1_6_1_2026-10-30.md)。

## [v1.6.0] - 2026-10-26

### Added

- EventBridge显式可选`Subscription.BrokerOnly`：仅经正式外部可靠MQ入站消费，包括同服务Source；默认false保留旧本地与外部交付。新增可靠入站/同Stream接线校验，更新skill、示例10及[接入与验收](docs/codex/archive/EVENT_BROKER_ONLY_DELIVERY_2026-10-26.md)。

### Fixed

- 显式仅Broker handler不再进入本地Outbox同步外发；外部同组复用、聚合确认、订阅取消身份和在途关闭等待补齐。保留Broker失败不确认、消费完成后ACK及原有顺序/生命周期；不修改Outbox批次调度或Redis Provider，不声称解释全部现场延迟。

### Changed

- BrokerOnly须显式启用并验证可靠外部接线；零值及旧订阅保持原交付。取消后迟到成功不ACK，Close等待在途可靠handler；迁移及NOT_RUN见[发布说明](docs/codex/archive/RELEASE_V1_6_0_2026-10-26.md)。

## [v1.5.0] - 2026-10-23

### Added

- 显式write-behind有界失败处置：有限target/handler预算、稳定原版本快照与批次范围、应用结果确认/暂停/独立持久接管、组首有界轮转和原身份Release。原UseWriteBehind/零配置不变；新增07应用接管示例与真实ServiceContext资源链、独立进程硬杀/回执丢失/race验收。详见[正式合同](docs/codex/WRITE_BEHIND_FAILURE_DISPOSITION_GUIDE.md)和[发布验收](docs/codex/archive/RELEASE_V1_5_0_2026-10-23.md)。

### Changed

- 新模式须应用显式配置稳定StoreID及有限预算并绑定handler；policy持久冻结，旧pending先确认未知结果。禁止旧二进制回退打开新模式卷、混跑、删标记或清pending迁移。应用接管只结束技术投递，HandedOff与IsSynced/APPLIED分开，顺序屏障需应用明确解除；未知结果、幂等与业务补偿由应用负责。

### Fixed

- 保留v1.4.8部分确认继续drain和真实计数；新模式失败占满窗口时允许无关组继续，同组未解决前序仍阻断。固定回调worker隔离慢处理，旧回调实际退出前不重做同组target；技术pending为零也不隐藏worker关闭超时。确认仍按原版本与指纹核验，旧决定不ACK新值，不自动删除DeadKeys。

## [v1.4.8] - 2026-10-23

### Fixed

- 修复自适应 write-behind 部分成功仍触发全 store 失败退避：按真实本地确认进展继续 drain，零确认仍指数退避；保留原错误与失败 pending。同轮 `Failures` 与 `SyncedItems` 可同时增长，`LastSuccessAt` 保持无错误且有确认的语义；轮次日志区分进展和零进展。未更改配置、确认事务或存储格式，失败占满索引前缀窗口的队头边界仍保留。详见[修复与验收](docs/codex/archive/WRITE_BEHIND_PARTIAL_PROGRESS_2026-10-23.md)。

## [v1.4.7] - 2026-10-22

### Fixed

- 修复v1.4.6普通Public/Private WS被可选归属处理器截断：同服务可信mTLS、SourceService及节点检查后回到已注册正式中继，实际更新对等索引和投递。归属WS保持Ready owner与引用恢复；新增真实双Gateway/mTLS/WS共存回归。详见[升级与验收](docs/codex/archive/RELEASE_V1_4_7_2026-10-22.md)。

### Security

- 已注册两个WS中继的HTTP入口拒绝匿名及用户/管理Token，要求Core可信同服务身份；同服务mTLS不再能直接调用其它ServerManage路径，管理访问仍走原HTTP认证域。原先仅依赖网络ACL的HTTP中继需迁移至既有mTLS gRPC。升级compress v1.18.6至v1.18.7，修复GHSA-259r-337f-4rfw（CVE-2026-63209）S2字典整数溢出/越界风险，增加拒绝字典及最低安全版本门禁。

## [v1.4.6] - 2026-10-21

### Added

- 显式跨主题持续归属：OwnedSubscription、正epoch/实例会话凭据、应用SQL事务fence、真实多输入批次、有限待办与确认进度、Ready owner精确查询/控制及现有WS会话引用恢复。增加示例11的两处理进程、两Gateway、MySQL/mTLS/真实WS验收，更新权威skill和能力矩阵。详见[发布验收](docs/codex/archive/RELEASE_V1_4_6_2026-10-21.md)。

### Changed

- 新入口须显式维护Provision/Bind，保全原shared/W=8、Stream/group/PEL/游标及事件身份；回退Unbind，未知序列不自动补0，正SQL下界维护恢复须停稳实际回调/事务。原订阅零值和Provider必选接口不变；NATS/无MQ、有限次批次DLQ及在线Provider切换明确拒绝。

### Fixed

- 新持续归属按原OrderingKey取最早连续前缀，新读取后重扫PEL，避免并发读取跳过前序；不可执行后序仍计待办。多scope指标有限汇总、handler/ACK独立时钟和旧凭据ACK/Release隔离，保留v1.4.2跨窗口与v1.4.5连接池隔离。

### Security

- 显式归属WS的两个内部gRPC中继只接受同逻辑服务可信mTLS，拒绝匿名HTTP及其他管理域访问；不把业务身份、秘密token或消息正文放入指标/新增trace。

## [v1.4.5] - 2026-10-20

### Added

- Redis Streams 加性连接预算 CommandPoolSize/BlockingReadPoolSize 与 WithConfig 构造器，默认command8/blocking16；真实双池低基数观测及CPU1/2、正式EventBridge链回归。详见[发布与验收](docs/codex/archive/RELEASE_V1_4_5_2026-10-20.md)。

### Changed

- 每Provider隔离阻塞XREADGROUP与控制命令，连接数有界且不依赖CPU；读预算不足仍背压。关闭先打断阻塞I/O再等待handler并释放命令池，Close幂等且终态；重复consumer登记拒绝。

### Deprecated

- 无。

### Removed

- 无。

### Fixed

- 多空闲主题阻塞读取不再占尽owner续租/校验、ACK、发布和生命周期的连接；取消清理订阅登记并消除登记与关闭的WaitGroup竞态。保留跨窗口持续调度、顺序、失败屏障和安全回收，不改跨实例owner。

### Security

- 无。

## [v1.4.4] - 2026-10-20

### Added

- 显式共享可靠消费合同 `Subscription.SharedKeys/Prefetch`、`SharedKeyReliableMQProvider` 与启动校验。Redis 复用原 Stream/group，按 key 执行租约，多个独立进程可共同处理不同 key；保留有限 worker/PEL 预算、同 key 顺序、失败屏障、pending 恢复和成功后 fenced ACK。零值继续旧单 owner，NATS 不支持则拒绝。
- `examples/10-reliable-multi-instance`：一个发布服务与两个消费副本的真实 HTTP 演示，覆盖独立 PID 分担、慢 key、失败重投与用户隔离；配套真实崩溃/断网/迟到 ACK/race 验收，以及 lease/ACK 低基数观测。

### Changed

- 显式共享模式和有效预取预算按组持久冻结；激活前需维护窗口停旧消费者并确认实际 handler 退出，禁止旧新混跑或在线 Provider 切换；不删历史、PEL、组或重置游标。迁移说明见 [v1.4.4 发布说明](docs/codex/archive/RELEASE_V1_4_4_2026-10-20.md)。
- 独立记录 capacity reached 的 retained 容量判定及真实两组回收验证；现场根因证据不足仍未确认，不扩大容量或削弱安全回收。同步能力矩阵及权威 skill。

### Fixed

- 可靠事件显式横向分担时不再被整主题 owner 限在一个副本；保留 v1.4.2 跨读取窗口修复，不重新引入整批等待。租约 fencing 仅保证 Broker ACK/DLQ，业务仍为 at-least-once，跨副本业务副作用须由应用事务幂等保护。

## [v1.4.3] - 2026-10-20

### Security

- `kin-openapi v0.144.0 → v0.149.0`，间接依赖 `jsonschema/v6 v6.0.2 → v6.0.3`。覆盖响应头 content 空指针、OAS 3.1 非有限 YAML 数值、递归组合 schema、缺失 array items 和编码路径鉴权错配五项上游公告；新增实际 RED→GREEN 回归并纳入 `security` 门禁。Core 标准运行链不接入该依赖的请求/响应过滤中间件，本次不改变 Core 的认证域、公开 API 或 Redis 行为。升级及验证边界见 [v1.4.3 发布说明](docs/codex/archive/RELEASE_V1_4_3_2026-10-20.md)。

## [v1.4.2] - 2026-10-20

### Fixed

- Redis 可靠订阅移除跨读取批次的等待屏障，改为 owner 会话级固定 worker。同 key 保留最早失败屏障，独立 key 可跨窗口继续；ACK 响应丢失后先复核 PEL，避免调度器异常重放已 ACK 消息。补充发布、读取、PEL、调度与 handler 观测及真实 Redis/race 回归。

### Changed

- Redis 分 key 模式的 `Count` 同时约束分页和本 owner 的预取预算；默认 `KeyConcurrency*4`，有效下限为并发度，且受较小 `MaxAckPending` 限制。预算满时背压新读取，已有超限 PEL 只分页恢复，不重置消息或消费组。
- Redis 分 key 超时/取消后等待原 handler 真正退出，再重试或结束会话；不合作的 handler 会延迟 `Close`。零值/1 仍使用串行入口，公开 API、消息编码和依赖不变。

### Security

- owner 校验与 Redis 分 key 读取/认领、可靠 ACK/DLQ 分别原子执行；旧 handler 不得重新抢占已丢失租约后 ACK。可靠 handler 必须返回成功后由 provider 确认，原来手动提前调用 `Message.Ack` 的代码需移除该调用。升级边界与未验证项见 [v1.4.2 发布说明](docs/codex/archive/RELEASE_V1_4_2_2026-10-20.md)及[完整修复验收](docs/codex/archive/REDIS_RELIABLE_CROSS_WINDOW_FIX_2026-10-20.md)。

## [v1.4.1] - 2026-10-20

### Fixed

- 补齐 v1.4.0 因全局 `*.json` 忽略规则漏提交的内嵌前端 mock 数据文件，使发布包内容与 `build-info.json` 的产物指纹一致；增加 dist JSON 的忽略例外。未修改前端源码、Go 源码、依赖或业务行为。推荐消费方使用 v1.4.1，说明见[补丁记录](docs/codex/archive/RELEASE_V1_4_1_2026-10-20.md)。

## [v1.4.0] - 2026-10-20

本节仅列相对 `v1.3.0` 的改动。消费方必须先阅读[从 v1.3.0 升级](docs/codex/UPGRADE_FROM_V1_3.md)，尤其是 MQ 缺省、Badger 数据与错误身份、MySQL 池和可选 stable 迁移。

07 启动窗口首单 500 已在 `7b5795b` 修复；固定源码全仓回归与变更范围 race 通过，结果和保留限制见[发布记录](docs/codex/archive/RELEASE_V1_4_0_2026-10-20.md)。Core 使用已提交的内嵌前端产物，普通 Go 构建和运行无需获取前端子模块源码。

### Added

- 可选 `types.IInitializeService.Initialize() error`：标准 WebServer 在任何监听器构造前同步完成资源初始化，失败反向回滚；旧 `IService` 与异步 `IStartService` 契约保留。消费方接入及同签名方法检查见升级指导。
- 显式 `Cluster.IdentityMode=stable`：持久服务实例身份、独立编号权威、Boot 隔离、注册恢复、`/api/ready` 与后台准入入口；新增离线 `cmd/instance-identity` 工具及 06/07 多进程故障恢复测试。默认仍为 legacy；Consul stable 不支持。
- Experimental 可选事务消息工具 `pkg/persistence/message` 与 MySQL/SQLite `ITransactionDB`，供已确认的业务方案组合事务；不强制建 Outbox/Inbox 表，不改变 `IDataAction` 必选接口。
- `SearchItem.Context` 可传递 MySQL/SQLite 查询取消，nil 兼容，JSON 忽略；不扩大为整个写事务取消契约。
- `OutboxRuntimeOptions.BatchSize` 显式批量上限，非正值保持默认 100；新增固定低基数写路径、SQL 池及 Outbox 阶段指标。
- `oltp.Config.InterpolateParams` 为显式、默认关闭的驱动选项，仅支持已验证的 utf8mb4。新增 07 独立原生 go-zero 对照与诊断工具，容量限制继续如实登记。

### Changed

- **MQ 缺省 Mode 从 auto 改为 off**，不再自动探测本机 Redis。已有显式 auto/on 保持；依赖旧缺省的服务须在自己的配置中明确启用。无 MQ 仍保留进程内事件中心和订阅/发布能力。
- Badger 后端 `v3.2103.5 → v4.9.6`，go-zero `v1.10.2 → v1.10.3`。Badger 公开方法签名保持，但底层 sentinel 来自 v4；直接比较 v3 错误的消费方须调整。旧卷升级及保全新增事实的回退须先在副本验证，禁止清 pending/authstate。
- MySQL 共享池按认证、最终库名与实际驱动语义隔离；池键为进程内不透明身份。配置默认化不再回写共享配置，身份编码无损保留原始字节，避免竞争和配置碰撞。
- 无服务上下文的 `InitRequest.NewID()` 不再使用包级备用生成器；元数据枚举不得生成业务主键，真实编号来自已初始化的 `ServiceContext`。
- 07 与原生对照逐次读取权威规则，不再保留永久正向快照；权威读取失败不使用旧值放行。07 的 SQL 插值及空闲连接 20 只属于示例覆盖，Core 全局默认不变；此前缓存版本的性能数据不代表当前实现。

### Deprecated

- 本轮未删除既有废弃入口；07 的 `OrderRuleCache`、构造器与 `Invalidate()` 保留调用兼容，后者已无需手工调用。

### Removed

- 无新增公共 API 删除；历史破坏性删除已包含在上版，不重复视为本轮变化。

### Fixed

- 修复 07 ready 成功但订单 runtime 尚未绑定导致的首单 500：订单建表/存储绑定和用户必要订阅移至监听前初始化，失败拒绝启动并释放资源。
- 修复 09 业务 Manage 演示不完整、系统菜单遗漏角色/权限/管理员页面、`getmenu` 命令关联未加载及自定义角色未使用 explicit 策略。权限树支持回显、增减勾选和事务替换；内部读写接口继续鉴权，后台不生成按钮。
- 修复权限树读取/替换使用默认 500 条查询而遗漏跨页授权：601 条权限取消全部勾选后不再残留 101 条；保存失败回滚全量删除，其他角色保持。
- stable 同进程和 gRPC 内部分发在解析结构化载荷前检查目标准入，避免绕过 HTTP 的检查；内部身份授权仍优先，恢复后可继续调用。
- MySQL 故障恢复区分坏物理连接和整池关闭，修复过期 Clone 引用，保持只读有界恢复、活动事务不换池及写入不重放；SQLite 活动事务不再额外借用池连接。
- SharedBadger 按实际移除的同步队列项扣减 pending，防止幂等重复 ACK 再次扣减；原生对照负数计数拒绝准入，历史不可达 pending 仅在证明远端事实后恢复，原始产生根因仍为 NOT_REPRODUCED。
- 06/07 使用统一事务消息入口；07 Outbox 查询传递实际 ctx，并保留 earliest-first、分页及只读连接恢复。批量确认和事件消费的既有事务、失败屏障及幂等边界保留。

### Security

- 不同 MySQL 凭据不再错误复用首个账号的已认证池；错误账号可能在升级后开始正确报错，须检查自己的权限和池容量。
- stable 内部分发准入和跨页撤权修复已增加失败复现与回归，不以健康检查或界面成功响应代替业务拒绝验证。

## [v1.3.0] - 2026-09-24

以下保留该 tag 中的历史累计记录，包含更早版本已发布的功能；不能当作本次相对 v1.3.0 的新增清单。精确发布差异以 tag 比较为准。

### Added

- 增加标准 WebServer 自动启用的 Manage RoleCode RBAC：Core 在共享 `ManageStore` 保存管理员主体、主体角色、角色和结构化 `service + path + command` 权限；首个真实 Casdoor Manage 用户为 `core.system_admin`，后续用户为 `core.viewer`，TestToken 不占首用户槽位。首位管理员及其引导角色关系不可停用、删除或解绑；启动时严格验证数据库首管理员唯一仲裁约束。Access Token 只携带 RoleCode，所有标准/自定义命令在 Router 前鉴权；外部 IAM 可用 `IManageRoleProvider` 覆盖默认主体映射。新增管理员、角色绑定、角色/权限管理页与 `examples/09-admin-manage-rbac`；第一版保留菜单和按钮可见，无权限操作统一返回安全 403。新配置默认 SQLite `core_manage`，缺少 `ManageStore` 的旧配置继续使用历史 `models` 库；同一进程拒绝绑定不同控制面库。旧无角色 Manage Token 升级后需重新登录。该能力随 v1.3.0 发布。

- 增加 `server.json.ManageStore`，统一选择 SQLite 或共享 MySQL 承载七类 Core Manage 控制面模型；`NewWebServer` 在监听前完成建库建表与内置角色初始化，失败时拒绝启动。业务服务配置不得重复声明，Core 不向消费方暴露控制面 `IDataAction`，SQLite 到 MySQL 的既有数据不自动迁移。

- 增加完整的 Manage Admin UI 示例 `examples/08-admin-manage-ui` 及真实 HTTP 集成测试，覆盖 View schema、标准与自定义命令、搜索模式、关联选择、子表、导入导出和命令请求体；权威 AI skill 同步补充 Manage 继承与 Hook 能力说明。

- Write-behind 增加显式自适应同步配置：按不同 pending 数量或首条收集期限提交，成功积压连续排空，失败/零进展有界退避。新增三字段全零保持旧行为，继续复用 `SyncBatchSize`、可靠 pending 和远端条件确认；业务无需重写同步循环。详见 `docs/codex/WRITE_BEHIND_SYNC_GUIDE.md`。

- MQ 生命周期增加显式 `NoRequiredGroups` 策略及独立 capability：纯保留主题无需虚假消费组即可在保留期到期后有界回收；空列表仍默认拒绝，禁止重试配置与普通/可靠建组订阅，意外组保守阻断。Redis 原子空组校验、NATS 无组前沿与删除前复核；保留旧策略指纹，统一设计文档和权威 skill 同步更新。

- 统一 MQ 消息生命周期：应用通过 `RequireMessageLifecycle` 声明必需逻辑消费组、发布确认、保留、重试/DLQ、容量与有界回收；Redis Streams 使用 fenced Lua 安全前沿和原子 DLQ，NATS JetStream 使用 durable AckFloor、KV 前沿、`NakWithDelay`、DLQ publish ACK 后 Term 与有界 purge。未声明时保持不回收和无限重试，能力不足或状态不确定时 fail closed；新增跨 Provider conformance、真 Broker/race 测试、低基数 Runtime 指标和长期 Provider 扩展标准。
- 可选 Outbox 批量确认：`event.OutboxBatchMarker.MarkPublishedBatch`。框架先按现有同 key 屏障逐条发布成功前缀，再一次事务更新这些 EventID；未实现时保持逐条 `MarkPublished`。崩溃发生在 MQ 发布后、确认前提交只形成 at-least-once 重复。示例 06/07 的 `OutboxStore` 已实现该接口。
- keyed 同步服务调用：新增加性接口 `types.IRequestKeyedServiceCaller`，以及 `Request`、`ServiceContext` 的 `CallServiceWithKey`、`ServiceContext.OwnsServiceKey` 和 `ServiceResolver.ResolveWithKey`。显式提供市场/租户 key 时使用顺序无关、成员变化最小迁移的 rendezvous consistent hash 固定目标实例；服务自身可用同一成员快照判断 owner，空 key fail closed，原 `CallService` 继续轮询。
- 可靠副本广播订阅：`Subscription.Broadcast=true` 使低频、幂等的控制面事件由每个服务副本各消费一次；消费组使用稳定网络端点而非重启即变的进程 UUID。非可靠广播或缺少稳定副本标识时 fail closed；价格、成交等数据面不应启用。
- 仓库根目录增加 Apache License 2.0 标准许可证文本，README 同步标明项目的开源许可方式。
- `types.SearchItem.SkipCount`：业务热路径可显式放弃完整结果总数，使 `IDataAction.Load` 直接执行有界查询，避免点查固定产生 `COUNT(*)` + `SELECT` 两次数据库往返；零值继续保留原分页总数语义。
- 可选分键可靠并发：`UseOutboxWithOptions`、`Subscription.KeyConcurrency` 与 `KeyedReliableMQProvider` 默认均保持并发度 1；显式启用后同 OrderingKey串行、不同 key有界并行，Redis仍保持单 active owner并分页处理 PEL。provider不支持或同 subject配置冲突时 fail closed；新增真 Redis conformance、Runtime低基数指标和 Bitzoom全局串行失败案例。
- 可选 `IHMACAuthProvider`：只有显式实现该接口的服务才为 Auth 用户域增加 HMAC 凭证备选；Bearer 保持默认且始终优先，Manage/ServerManage 不进入 HMAC 分支。REST 与 WebSocket 复用现有可信身份和 `OnAuthRequest` 授权链，Core 不保存 Secret/nonce，也不实现业务签名算法。
- 必过门禁 `required/web-dist-sync`（`scripts/check-web-dist-sync.sh`）：校验已提交的内嵌前端产物 `pkg/server/run/dist/build-info.json` 的 `frontend_commit` 与 `git ls-tree HEAD web/admin` 的子模块指针一致。此前只有 `scripts/test-build-web-admin.sh` 用合成 fixture 验证构建脚本行为，没有任何门禁看真实产物，`web/admin` 指针前进而 dist 未重建时服务会静默内嵌旧前端。校验只读、不联网、不需要 node/yarn，约 1 秒；配套契约测试 `scripts/test-check-web-dist-sync.sh` 与本地入口 `./scripts/test.sh web-dist-sync`。
- 管理后台中英文切换：请求头 `X-Locale`（`zh-CN` / `en-US`，缺省与无法识别一律回退 `zh-CN`）、解析包 `pkg/server/locale`、加性接口 `types.ILocaleTitle`，以及 `DirectoryModel` / `MenuModel` 的 `TitleEN` 列（框架自动补列，无需迁移脚本）。`getmenu` 按当前语言填写 `title`，`View.Do` 的页面标题、标准命令和 `ID`、`CreatedAt` 等框架公共字段也有了中英默认标题。未实现 `ILocaleTitle` 的服务行为不变。详见 `docs/ai/core-skill/manage.md` 与 `docs/ai/core-skill/openapi-and-frontend.md`。
- 声明式业务统计 `pkg/persistence/entity/stats`：`StatSpec`、Store、Dashboard、**StatsEngine**、`CompileClickHouse`；**服务级报表** `ReportDef`（与 Dashboard 分离，多菜单位于服务下）。示例 07：多报表 API + Admin `/report/:service/:code`（图表/表/钻取/跳转 Manage）。
- ServerManage AI 提供商运行时配置：`POST /api/servermanage/aiprovider`、`saveaiprovider`、`testaiprovider`，持久化 `etc/aiprovider.json`。
- PageAgent 同源 LLM 代理：`POST /api/servermanage/aillm/chat/completions`（OpenAI 兼容透传）；`view=runtime` 仅下发代理 baseURL，上游 API Key 不进入浏览器。
- 管理端集成 `page-agent`（可选自然语言 GUI Agent）；优先读服务端 AI 配置并经 `customFetch` 注入 Manage JWT，env 仅作 fallback。
- 消费方 AI skill 安装说明与脚本：`docs/codex/CONSUMER_AI_SKILL_SETUP.md`、`scripts/link-consumer-skill.sh`；README「AI 助手与 Skill」。
- skill / 场景指南登记 **Manage 动态分库** 标准管道：`IDBName` + Where 写回 `searchHook` + MySQL `config.Database=""`；明确禁止 `OnSearchBefore`+`stop=true` 旁路列表。详见 `docs/ai/core-skill/manage.md`。
- 多服务运行与请求聚合监控（Runtime Observability）：go-zero/Prometheus 历史源、Core 调用边与 gRPC 入站低基数指标、ServerManage `runtimetopology`/`runtimeservice`、示例 07 Prometheus scrape，以及 Admin 运行视图。详见 `docs/superpowers/specs/2026-07-27-service-runtime-graph-design.md`。
- `ServerConfig.RuntimeObservability` 查询端配置（`Mode=off|prometheus`）与能力矩阵登记。
- 配置到运行时闭集门禁、公共 API/OpenAPI/路由兼容基线和类型化公共错误契约。
- `PrefixedBadgerDB.UseWriteBehind` 绑定入口、显式损坏恢复策略和可识别的 `PendingSyncError`。
- `ReliableWriteStore` 统一封装本地持久写、批量提交、准入背压、服务/实例目录隔离，以及 Insert/Update/Delete 可靠操作。
- `WriteBehindTarget`、有界 `ForceSyncBatch` 和批次确认协议，支持业务自定义远端幂等汇合。
- Casdoor Auth/Manage 独立客户端、持久撤销权威、可靠 Webhook 控制事件，以及签发/请求/事件三类服务 Hook。
- Redis ClusterProvider、ServiceResolver、可靠 Redis Streams 控制订阅，以及演示三服务协同和两种部署方式的示例 06。
- 默认内部 gRPC 传输：复用 go-zero zrpc Client、标准 gRPC health、独立 ServiceContext 生命周期、TLS/mTLS/mesh 和协议级三进程验证。

### Changed

- Runtime 业务监控聚合统一排除 `/api/manage/*` 与 `/api/servermanage/*` 控制面请求；这些请求仍保留访问日志与原始 Prometheus 指标，但不再污染服务 QPS、错误率、p50/p95/p99、路由排行和同步调用边。

- shared 路由缓存失效、Casdoor 身份通知改由框架专用 Redis Pub/Sub / Core NATS 广播并权威补偿，停止创建无界内部消息历史。缓存失效保护与无订阅 Casdoor WebSocket 周期撤销检查闭环，补充通知健康/失败/缓存补偿指标；业务 MQ 的 ACK、必需组、retention-only、重试和 DLQ 不变。**升级须同逻辑服务维护窗口切换，不保证旧/新内部协议混跑，旧内部 Stream 不自动删除，存量内存不会因此全部释放**；见 `docs/codex/CORE_INTERNAL_NOTIFICATION_LIFECYCLE_GUIDE.md`。

- **菜单同步刷新展示标题**：`syncOneMenu` 过去在权限集合未变时直接返回，存量菜单的标题永远停留在首次落库的值。现在权限比较与展示标题比较分开判断，权限未变但代码里的中英标题变了也会写库；`Sort`、`Icon`、`Description` 仍是用户字段，不被生成结果覆盖。目录同步遵循同一规则。
- **标准命令默认标题按语言生成**：`RouterToCommand` 签名不变，但默认语言下 `add`、`edit`、`remove`、`submit`、`release` 的 `Title` 从 `Add`、`Edit` 等英文类型名变为中文；`Command` 与 `Name` 仍是稳定键，消费方可继续用 `ViewCommandModel` 覆盖。需要显式指定语言时使用新增的 `RouterToLocaleCommand`。
- **UpdateMenu 报表菜单**：不再把 `reports.List` / `reports.View` 扫成 List/View 两行；改为按 `ReportDef` **一个报表一行**（Name=code、Title=菜单名、Url=`/report/{service}/{code}`），并清理历史 API 伪菜单。

- skill 澄清 Manage/`ModelList`、public/private/`IDataAction` 与 04/07 高吞吐写三层数据访问；动态分库与「写死只能 SQLite」脱钩。
- 未分类 HTTP 错误改为 fail-closed 500；TypeError parse/validation/do 使用稳定状态映射。
- Badger 损坏恢复默认保留目录并启动失败；write-behind 要求持久写、冲突检测且禁止 pending TTL。
- 示例 04/07 的订单热路径改用框架 `ReliableWriteStore`；示例 07 每个水平副本使用独立 Badger 路径，并通过共享 MySQL 批量汇合订单与 Outbox。
- Casdoor 回调迁移到 `/api/casdoor/callback`；Access/Refresh Token 强制携带认证提供方、外部 Subject 和撤销世代。
- 路由缓存默认使用 local L1，只有调用 `UseCache` 的 API 会写入；L1 按进程有效内存自动解析共享字节预算，并在所有层统一返回 `json.RawMessage`。
- BREAKING: 内部同步调用默认改为 gRPC，节点发现发布 `GRPCPort`；HTTP 只允许显式发送前 fallback，发送开始后不跨协议重试。迁移说明：`docs/codex/GRPC_TRANSPORT_MIGRATION.md`。
- BREAKING: OpenAPI 改为匿名 `/api/openapi` 外部视图和使用 `ServerManageAuth` 的 `/api/internal/openapi` 内部视图；移除 `/api/servermanage/openapi`。迁移说明：`docs/codex/BREAKING_CHANGE_APPROVAL.md` 的 `openapi-audience-split-v1`。
- BREAKING: REST 认证移除 Logto，仅保留框架 JWT 与 Casdoor 身份生命周期；同步服务发现统一使用 `ServiceResolver`，异步事件统一使用 EventBridge。

### Deprecated

- `smodels.UserPeermissionsModel` 及其构造器仅为源码兼容保留；新代码使用消费方用户-RoleCode 关系和 Core `ManageRolePermissionModel`，不得继续按用户保存菜单权限数据库 ID。最早删除版本登记为 v2.0.0。

- 进程级请求状态、CrossNode 转发和 TestResult 兼容入口，详见 `docs/codex/DEPRECATION_REGISTER.md`。
- 旧 `RouterStats` / `GetAllRouterStats` / 未注册 `Statistics` 统计链路；生产路径不再产生统计，替代为 Runtime Aggregator + Prometheus。删除须进入批准的破坏性版本。
- `PrefixedBadgerDB.SetSyncDB` 与 `EnableWriteBehind`；前者无绑定错误，后者仅为 `ModelList`/`IDataAction` 兼容层，新代码统一使用 `UseWriteBehind(WriteBehindTarget)`。
- `public.Callback`、`public.Casdoor` 类型别名；新代码使用 `CasdoorCallback`、`CasdoorConfig`。
- `RouteCacheL1Config.Limit`；新配置使用 `MaxEntries`，并可通过 `MaxValueBytes` 和 `MaxBytes` 限制序列化缓存数据量。
- 补登此前已在代码标记 Deprecated 但漏登记的表面：`safe.Claims.GetToken` / `ValidateJWTToken`、`RouterInfo` 兼容导出字段、`casdoor` 旧中间件签名、`types.WebSocketNotificationSystem`，以及整包 `pkg/fileserver`、`pkg/dec`、`pkg/localization`。替代入口与迁移证据见 `docs/codex/DEPRECATION_REGISTER.md`。

### Removed

- 旧 Casdoor 回调路由 `/api/callback`；前端从 `/api/casdoor` 响应读取新回调地址。
- 自定义内部 Socket 的两个实现包、`-socket` 参数、Socket 配置/发现/payload 字段、旧 `GRPCTransportConfig.Enable` 及相关公开 Go API。WebSocket 与 Unix socket 不受影响。
- 未使用的实验性 `utils.Publisher`。进程内事件改用 `pkg/server/event.Stream`，服务事件改用 `ServiceContext` 管理的 EventBridge。
- 重复的 `public.OpenAPI` 生成器及 `/api/servermanage/openapi`；内部调用方迁移到 `/api/internal/openapi`。
- Logto 配置、中间件、身份常量及专用 JWT/JWKS 依赖。
- `Service.AttachService`、`SubscribeRouters`、Router Observe/Notify 类型与系统路由，以及动态设置服务地址 API。
- 顶层配置 `RunIp`、`ParentServerIP`、`AttachServices`、`Debug`、`CustomerDataList`；旧 JSON 在读取时幂等删除这些键。
- WebSocket `call` 事件及其 `melody.Call` 常量、`handleCall` 实现和专用请求解析；该事件从未被文档、前端或示例使用，`/ws` 只保留 `sub`、`unsub`、`get`，未识别事件统一返回「不支持的事件类型」。需要调用业务接口的客户端使用 HTTP 路由，需要持续推送的使用 `sub`。

### Fixed

- 修复未分类 `Do()`、数据库和程序错误被 `TypeError` 默认公开为 HTTP 422 / `business rule rejected` 的缺陷：未分类 Do 现在 fail closed 为 500，内层 PublicError 的 Kind、Code、HTTPStatus、Message 不再被 legacy 700/800 阶段码覆盖。标准 Manage 重复记录、缺少 Edit ID、Edit/Remove 不存在改为安全的 409/400/404；GORM、MySQL 1062 和 SQLite 唯一约束统一返回 409 并保留原始 cause，不向响应泄露 SQL、索引、DSN 或驱动原文。该兼容安全修复建议发布为 v1.2.2。

- 修复跨节点 WebSocket 通知只遍历消费节点本地订阅 hash、导致仅存在于对等 Gateway 的用户订阅收不到业务事件的问题；标准 broker 通过加性的远端订阅索引合并本地与对等节点 hash，自定义 forwarder 未实现该能力时保持原兼容语义。

- 修复示例 06/07 Outbox 批量确认静默跳过零主键或缺失记录的问题；先验证完整集合，失败整批回滚。增加确认失败后的发布器重启重试与真实 MySQL 原子性验证。

- NATS 大批次回收为最终校验与 purge 预留时间，扫描达到子预算时只提交已验证前缀，避免短预算下始终扫描超时而无法推进；Redis/NATS 公开直接 Reclaim 调用同样受声明预算约束。

- Redis 生命周期保留边界改用 Broker 时钟；零保留期不再因客户端时钟落后阻断已经全部 ACK 的消息。正保留期需要 Redis ACL 允许 `TIME`，权限缺失仍 fail closed。

- 修复 Redis/NATS 生命周期 worker 在多实例下重复 Inspect 和复用耗尽 context：完整扫描前竞争跨周期租约、启动/周期抖动、100 ms 等声明预算保持整轮上限，standby 轻量刷新容量且不伪造 pending/lag 新鲜度；失败增加固定原因指标。保持 v1.1.1 策略指纹与 metadata 原地兼容，不清数据或重建 Stream；NATS 重启保留已推进的完成前沿并继续拒绝回退。业务 ACK、必需组、pending、DLQ 和原子回收边界不变。

- Redis ClusterProvider 的服务发现唤醒 Stream 统一使用近似 `MAXLEN ~ 10000`，Register、Heartbeat、Deregister 均受同一私有阈值约束。节点 TTL 键及索引仍是状态权威，Watch 周期对账补偿被裁剪通知；不改变业务 MQ/EventBridge Stream，也不要求应用执行 XTRIM。旧超大通知流随后续写入按 Redis 原生裁剪预算逐步收敛，所有发现写入方升级后才能持续保证有界；不新增公共 API 或配置。

- 管理菜单首次查询空表时改为复用 `UpdateMenu` 的原子菜单/权限同步链路，再返回已同步结果；不再由通用默认数据保存逐条写入关联权限，避免 SQLite 首次初始化出现 `permissions_model` 不存在或菜单 ID 冲突。
- LocalProvider 的 MachineID 分配跳过仍在冷却期内的离线槽位，与注册校验保持一致，避免服务快速重启反复选中不可注册的槽位；保留原有冷却时长、耗尽返回值和注册并发裁决。

- 可信内部调用请求包装现在会保留底层 `IRequestKeyedServiceCaller` 能力；Gateway 调用中间服务后，中间服务仍可按同一市场/租户 key 固定下游实例。底层请求不支持该加性能力时继续失败闭合。
- keyed rendezvous hash 改为按稳定服务端点评分，不再按每次启动都随机的 `NodeInfo.ID`；单副本重启不会导致市场/租户 key 全量重映射。

- `UpdateMenu` 不再只扫描管理入口进程的 `router.GetContexts()`：它现在借用同进程业务服务的 `ClusterProvider` 获取运行中的服务全集，本进程直接生成菜单快照，独立容器则按每个运行副本调用固定 `QueryRouters` 路由，校验 Manage 路由、本地化标题与报表定义后统一同步。任一远程副本失败、返回跨服务数据或同服务副本快照不一致时整体失败闭合；`QueryRouters` 默认响应保持不变。
- `SearchItem.SkipCount` 在带 `IScopes` 模型上先应用 Scope 再解析排序字段，避免 CamelCase 字段在 MySQL 中未映射成 snake_case 列名。
- MySQL 活动事务已经绑定连接后不再对基础 `*sql.DB` 额外执行 `Ping`，避免并发事务数等于 `MaxOpenConns` 时所有事务等待下一条连接而无法 Commit/Rollback；事务连接错误继续由 SQL、Commit 或 Rollback 原样返回。
- HMAC OpenAPI 扩展的 `available_inputs` 补回 `signature`，与运行时实际抽取的凭证字段保持一致。
- OpenAPI 零服务生成、配置静默接受、生命周期和并发关闭问题。
- write-behind 同 key 重复写入或待同步 Set 后软删除的 pending 计数漂移，以及损坏同步项被静默跳过的问题。
- write-behind 二次绑定静默成功、手动同步忽略批次上限、部分远端成功确认丢失，以及订单查询被过期本地 pending 覆盖的问题。
- 注销后的已验证 Casdoor 用户可以重新登录，新 Token 使用当前世代，旧 Token 继续失效。
- `NewSessionSubscriptions` 丢弃 `sr` 参数导致会话在首次订阅前持有空 `ServiceRouter`，全新会话发送订阅以外的事件会解引用空指针；`sr` 现在在构造时赋值，随之删除多余的 `setServiceRouter`。
- 恢复 `handleMessage` 中被注释掉的 recover，并为 `handleGet` 补上与 `handleSubscribe`/`handleUnsubscribe` 一致的会话空值检查；WebSocket 读循环中的恐慌不再逃逸，客户端收到「服务器内部错误」而连接保持可用。

### Security

- 升级 OpenTelemetry Go SDK 与 trace exporters 至 v1.45.0，修复 CVE-2026-81870 / GHSA-8wmf-6v46-5gfg 在显式启用高详细度内部日志时可能记录 collector endpoint、Zipkin URL 凭据或查询 token 的条件式信息泄露；升级 `google.golang.org/grpc` 至 v1.83.2，修复 CVE-2026-84445 / GHSA-2v4p-qf9q-27wj 的 xDS 服务端缺失 `:authority`/`Host` 时进程崩溃问题。Core 当前使用普通 `grpc.NewServer` 而非 `xds.NewGRPCServer`，但仍锁定最低安全版本，避免未来路径或消费方依赖回退。

- 升级最低 Go 工具链与示例构建镜像至 1.26.6，纳入 `crypto/tls`、`encoding/asn1`、`html/template`、`net/http`、`net/url` 等标准库安全修复；使用旧工具链构建的二进制不包含这些修复，需要重新构建发布。
- 升级 `google.golang.org/grpc` 至 v1.83.1，修复 CVE-2026-84304 / GHSA-vp52-pcj8-j9qc：远程客户端可通过大量极小 HTTP/2 DATA frame 放大接收缓冲区内存开销，导致 gRPC Server 堆内存耗尽和拒绝服务。同步采用该版本要求的 OpenTelemetry v1.44.0 与 Google Genproto 版本。
- 默认 REST 错误响应不再暴露内部 cause；代理、本地访问、JWT/Casdoor 和 CORS 使用 fail-closed 策略。
- 匿名 OpenAPI 不再暴露内部专用路由和 `x-internal-callers`；内部文档使用独立 ServerManage 认证域并禁止缓存。
- 未同步 Badger 数据不再被损坏自动重建或 TTL 静默删除，关闭积压会返回错误。
- Casdoor Webhook 使用独立 Secret、请求上限、域绑定和幂等持久化；REST/WebSocket 每次认证均校验撤销权威，内部 JWT 失败日志不再转储 Authorization Header。
- 跨主机 gRPC 默认要求 mTLS；`mesh` 仅适用于已有双向身份校验的服务网格，生产禁止 `insecure`。
- 修复 `/ws` 的认证绕过：WebSocket `call` 事件直接用客户端给定的 channel 查询 public/private/manage 三张路由表并执行 `ExecDo`，跳过整条 HTTP 中间件链（JWT、限流、访问日志、指标）。未认证会话可借此读取 Manage 列表数据，并以空 UID 执行 Private 路由。该事件已删除，`/ws` 上唯一执行路由代码的事件是 `sub`，它对 `Auth=true` 与 Private 路由在解析请求前强制校验会话身份。回归测试：`examples/integration/01-simple-shop/websocket_auth_boundary_test.go`。
- `/ws` 的 `sub` 事件改为按路由所属认证域验签，与 REST 侧 `resolveRouteAuthPolicy` 同构：Manage 路由用 `ManageAuth`、ServerManage 路由用 `ServerManageAuth`，其余仍用 `Auth`。此前 `authorizeAuthenticatedSubscription` 把密钥与 AuthType 都写死为用户域，而 `routeRequiresWebSocketAuth` 只判断 `Auth || PrivateType`、Manage 路由又显式 `WithAuth(true)`，因此普通用户 Token 能通过 Manage 与 ServerManage 路由的验签；跨域订阅当时未真正建立，靠的是验签之后几道与认证无关的护栏（Manage 路由未实现 `IWebSocketUserIdentity`、`RouteWebSocketHub` 的服务归属校验），隔离不由认证层保证。回归测试：`pkg/server/trans/websocket/melody/auth_boundary_test.go` 的 `TestAuthenticatedSubscriptionSelectsAuthDomainPerRoute`（含两域密钥被配成同一个时仍须按 AuthType 拒绝），以及 `examples/integration/01-simple-shop/websocket_auth_boundary_test.go` 的 `TestWebSocketSubscribeEnforcesAuthDomain`。
- 升级 `github.com/getkin/kin-openapi` 至 v0.144.0、`google.golang.org/grpc` 至 v1.82.1，处理三条依赖公告。本仓库只使用 kin-openapi 的 `openapi3` 与 `openapi3gen`，未使用 `openapi3filter` 和 `ValidationHandler`，因此 GHSA-r277-6w6q-xmqw（认证 fail-open，CVSS 9.1）与 GHSA-jpcw-4wr7-c3vq（请求校验空指针）在当前代码中不可达；GHSA-hrxh-6v49-42gf 中真正相关的是 HTTP/2 Rapid Reset 缓解绕过导致的拒绝服务，其 xDS RBAC 部分不适用（未使用 xDS）。

## [v1.2.0] - 2026-09-11

本节仅列相对 v1.1.2 的发布内容；上方历史 Unreleased 记录不重复视为本版新功能。

- 可选 Outbox 批量确认：同 key 逐条发布，成功前缀一次事务确认；旧 store 继续逐条确认。缺失/无效记录 fail closed，确认失败允许 EventID 幂等重试。
- Write-behind 显式自适应 Group Commit：数量门槛或收集期限触发，成功积压连续排空，失败有界退避；新增配置全零兼容旧行为，无需清空 pending。
- 同步更新权威 AI skill、兼容矩阵、设计与验证文档。未改业务 MQ 生命周期及后台产物。
- 迁移和测试边界见 `docs/codex/archive/OUTBOX_BATCH_CONFIRMATION_REVIEW.md`；低流量缩短等待可能增加事务数，不承诺 fsync 普遍下降。

[Unreleased]: https://github.com/digitalwayhk/core/compare/v1.4.7...HEAD
[v1.4.5]: https://github.com/digitalwayhk/core/compare/v1.4.4...v1.4.5
[v1.4.1]: https://github.com/digitalwayhk/core/compare/v1.4.0...v1.4.1
[v1.4.0]: https://github.com/digitalwayhk/core/compare/v1.3.0...v1.4.0
[v1.3.0]: https://github.com/digitalwayhk/core/compare/v1.2.3...v1.3.0
[v1.2.0]: https://github.com/digitalwayhk/core/compare/v1.1.2...v1.2.0
