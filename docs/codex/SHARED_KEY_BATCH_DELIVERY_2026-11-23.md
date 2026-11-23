# 原 SharedKeys 组的同键有界批量交付

## 根因与最小实现

原正式版本 v1.15.0 的 SharedKeys 调度只保留每键最早 task，`processSharedReliableMessage` 在原分键租约内调用单条 `processReliableMessage`、单条 handler 和 fenced ACK。`Prefetch` 是组级 PEL 预算，并不使应用获得批量事务。消费方即使已有批量业务函数，也不能在该入口一次提交同键连续前缀。本文不将消费方完整处理时延归因于 Core，也不引入任何业务目录概念。

显式新入口调用链：`ServiceContext.SubscribeSharedKeyBatchEvent → ServiceEventBridge.SubscribeSharedKeyBatchEvent → MQBridge.SubscribeSharedKeyBatchReliable → MQManager.SubscribeSharedKeyBatchReliable → RedisStreamProvider.SubscribeSharedKeyBatchReliable → 原 runReliableKeyedOwner/processSharedReliableMessage → processSharedReliableBatch`。复用原 worker、PEL 读取、key token、续租和结果循环，不新建业务队列或 Owned scope。

领取时在原租约内核对组标记，最多查看 PEL 最前 W 条原件，取当前 key 的最早连续前缀，至多 MaxBatch 条；穿插的其他 key 不混入批次。同键头不匹配、前沿外旧 PEL 或原件缺失均拒绝，不能越过旧消息。同键已有一条就执行，不等待凑满。handler 真实成功、context 有效并再次续约后，一个 Lua 核对 token、标记及全部原 ID 仍在 PEL，再 XACK；旧 token、错误、取消、超时和未知结果不提前 ACK。原字段、原 ID、消息正文、group、游标及 `shared-key-v1:<W>` 标记不变。

## 正式接入

```go
stop, err := sc.SubscribeSharedKeyBatchEvent(event.SharedKeyBatchSubscription{
    Subject: "jobs.v1", EventType: "job.changed.v1",
    KeyConcurrency: 4, Prefetch: 32, MaxBatch: 4,
    Handler: func(ctx context.Context, rows []*event.Envelope) error {
        // 应用自己的原事务：全部业务更新及每个原 EventID 的幂等事实。
        return models.ApplyOriginalEvents(ctx, rows)
    },
})
```

这是示意应用回调，Core 不提供或猜测 `models.ApplyOriginalEvents`。初始化时传播 err，不另写 worker。只更换所需订阅入口，发布方及原 Envelope/ID/ShardKey 不变。入口隐含可靠、仅 Broker、SharedKeys；本地发布不执行此 handler，Source 为本服务经 Broker 返回仍会执行。注册成功后保存 stop，交由服务正常生命周期关闭。批内顺序是 Broker 同 subject/group/OrderingKey 的接收顺序，不是业务序号，也不是跨主题全局顺序。

MaxBatch 必须 1..64；零或超限、空 handler、非法 subject、负并发/预取明确拒绝。KeyConcurrency 的零值归一为1，Prefetch 继续默认4*N且至少N，再受原 MaxAckPending 约束。MaxBatch 不扩 W/N，实际批次可短于上限，批次边界可在重投和滚动中改变。应用不能按批次生成新幂等身份，也不能以 chan 接收或提交请求发出代替业务持久成功。

一个进程同 subject/group 多个批量 handler 共享一条实际 Broker 订阅，N/W/MaxBatch 必须一致。只有连续同类型、唯一匹配的处理器可收到多条；类型切换分段，多个重叠处理器按原事件顺序逐条执行。存在原 Stream 控制处理器时也交错逐条执行，前序失败后不执行后继。MaxBatch 是上限，应用只对一次实际回调数组建立原事务；不能假定每次恰有4条。Provider 原批的所有分段全部成功才 ACK，失败后已提交分段可能按原ID重投。EventType 空值匹配所有类型；指定类型只取得匹配子集，Subject 隔离。所有匹配处理成功才 ACK；多 handler 之间不提供数据库原子性，已成功的 handler 必须按原 ID 幂等。原低层 Stream 控制 handler 仍运行，其前序失败不会继续执行后续原件；处理器集合按本批进入时的快照确定。取消一个引用只移除该 handler，已有回调 context 被取消并仍等待真实退出。Close 超时不表示业务已停止。

### 能力与失败策略边界

`SharedKeyBatchReliableMQProvider` 和 `SharedKeyBatchExternalSubscriber` 都是可选扩展，不增加旧 Provider 必选方法。Redis 支持；NATS、无 MQ、缺该能力或正在切换的 Provider 明确拒绝，不逐条降级。同进程同 subject 不能混用单条与批量，防止两个独立消费者形状悄悄分流。建立原 SharedKeys 要求后仍禁止在线 SetCurrent/BeginSwitch。

首版只接受阻断型失败策略（`Retry.MaxDeliveries == 0`）；显式自动 DLQ 的 `MaxDeliveries > 0` 返回 `ErrSharedKeyBatchRetryUnsupported`。原因是整批回调失败没有逐条归责，不能猜一个事件进 DLQ、跳过前序或静默关闭原有限重试。原单条入口的有限重试/DLQ 完全保留。消费方已有此策略时不能直接换入口，应继续原接口并确认所需批量失败合同；不要为接入清消息或改 observe。超时、原阻断重投退避、最大 PEL、必需组、保留及安全回收仍走原策略。不宣称新入口为任何应用自动增加了有限业务重试或接管。

W 条全被同一失败 key 占满时，后方新 key 仍受原容量背压。旧 PEL 超 W 的恢复前沿不能直接批量越过，需先用原单条入口恢复到预算内。不会无限预取或扩大队列来寻找健康 key。每实例最多 N 个执行回调和续约任务、原 task/readTimes≤W；批内引用≤min(MaxBatch,W)，原件读取≤W，payload 自身大小沿原限制，并非新增字节配额。

## 原组升级与回退

先升级 Core，保留原发布、subject/group、OrderingKey、有效 W、生命周期、原消息和业务幂等。对目标进程正常停止旧单条订阅并等待实际回调退出，再通过新入口启用；不在同一进程同时建两种入口。其他进程可以继续 v1.15.0 SharedKeys 单条消费，真实旧模块与候选已在同一原组验证；旧副本只交付单条。全部消费者都需保留原跨副本幂等，因为租约到期只 fence Broker ACK，不能强杀任意 SQL/HTTP 业务。

无新持久格式、scope、StoreID、配置 JSON 或发布字段，不需要迁移或重建 Stream/Group/PEL。批量停稳后可恢复原单条入口；回退仍须保留原 SharedKeys 模式及相同 W，不能删标记回退为整主题 owner。v1.15.0 之前各组件自己的持久格式限制不受本功能放宽。Go 升级不会自动安装 skill；消费方须运行 `scripts/link-consumer-skill.sh` 同步权威 skill。

## 观测

复用原读取、发布到读取、调度等待、handler 执行、ACK 耗时和实际并发观测。新增固定低基数 `shared_key_batch_peak_size`，以及 `shared_key_batch_calls_total/messages_total/acked_messages_total/failures_total`。handler 调用按真实Provider工作批次计，消息数单列；该工作批次可能在桥内按类型/处理器再分段，不等于业务SQL事务数或每次应用回调大小；原 `reliable_ack_total` 是成功 ACK 命令数，不能拿它冒充消息数。ACK 回复未知不会猜成功消息计数，PEL 复核后已 ACK 的原件不再交付。没有新增订单、用户、key、EventID 标签或正文/凭据日志。

## 验证与证据

Core 自有隔离 Redis 127.0.0.1:64051、MySQL 127.0.0.1:64052；无 Bitzoom/Full-E4 操作。证据根 `/private/tmp/core-shared-key-batch-20261123/`，每命令 log/json 保留 argv、退出码、耗时、bytes、SHA256，失败不覆盖。

- RED `original-shared-batch-red`：旧正式源码/真实原组已有 A1..4，但 handler 收到1条；原 PEL=6，真实行为断言失败，不是缺符号编译错误。
- GREEN `provider-first-green`、`provider-boundaries-race`：已有4条交付4条；单条不等凑批；失败完整保留、独立键推进；ACK 已执行丢回复不重放；旧 token、取消、超时未实际退出、篡改回调公开 ID、前沿外旧 PEL、ScriptFlush 均覆盖。
- `extra-contract-race`：能力/非法组合/必需组/自动DLQ明确拒绝；同步适配器注册回调不死锁；真实 ServiceContext/Stream 多类型/通配/取消/关闭/Collector。
- `mysql-rollback-race`：正式订阅第三项 SQL 返回错误，A整批事实/回执0条、原 PEL 保留4条，独立B真实提交；解除失败后8条原事实及回执收敛。
- `native-version-process-race-v2`：真实正式 v1.15.0 模块和 candidate `-race` 独立 PID，原组/原 ID/正文/游标保留；SQL 提交后 ACK 前硬杀旧版 PID96997，由97011在119.256秒接管；候选第三项 SQL 后提交前硬杀 PID99726，99728在119.954秒接管。各阶段等待原生至少2分钟 lease 的剩余时间，未缩短 TTL；每阶段8条事实/回执各一次，PEL0。首轮 `native-version-process-race` 是测试包循环引用导致的夹具 FAIL，保留，不当产品 RED。

真实命令与最终门禁汇总见同目录 manifest 及最终验收记录。普通全包不设置显式进程环境时，该长租约测试 SKIP，不将其重复算为通过；上列独立运行提供真实证明。真实 NATS Broker、Redis Cluster、物理断电、消费方接入/现场/UAT/容量均 NOT_RUN。本轮不存在强制 SQL fence 的新合同，沿用原 SharedKeys 业务幂等。

## 同机性能对照

原单条正式入口与新批量入口使用同一候选源码、8个 key、每50ms四条、4秒持续输入、每组320条、N4/W32/GOMAXPROCS1，原事实/回执在同一个真实 MySQL 事务写入。三轮各独立 schema/namespace；所有组完成320、最终PEL0；首版探针暂态错误计数未单独采集，不能由静态errors=0宣称无暂态错误。该实验不是正式旧二进制性能对比，也不是长稳态或消费方容量；旧二进制仅由上列混跑/恢复独立证明。

| 轮次 | 单条事务→批量事务 | 发布至SQL提交 P50（ms） | P95（ms） | P99（ms） | 停输入后排空（ms） |
| --- | --- | --- | --- | --- | --- |
| 1 | 320→80 | 59.671→78.882 | 137.789→707.621 | 149.321→808.416 | 115.490→50.769 |
| 2 | 320→80 | 58.579→58.435 | 138.984→117.575 | 149.519→126.489 | 96.297→25.750 |
| 3 | 320→80 | 55.665→58.475 | 183.025→123.212 | 333.802→130.399 | 105.316→67.052 |

每笔原身份不变，事务数减少75%，平均批大小4；首轮P99明显回退，后两轮改善，不能宣称稳定降低P99。原始 JSON 同时记录平均/最大、handler事务时钟、CPU累计、分配/GC/堆、峰值PEL。发布至SQL提交是每事件壁钟，handler事务是每批壁钟，不相加、不除以4伪造单笔独占时间。CPU含Go测试进程，不包含MySQL容器CPU；设备I/O与CPU限流未采集为null，不能填零。第一批测量与恢复夹具的存活期有重叠，不能将其视作独占宿主性能。后续消费方仍须用自己的原同档数据比较。

官方语义依据：[XPENDING](https://redis.io/docs/latest/commands/xpending/)、[XACK](https://redis.io/docs/latest/commands/xack/)、[Lua执行原子性](https://redis.io/docs/latest/develop/programmability/eval-intro/)。脚本原子执行不等于所有错误自动回滚，因此批量 ACK 前先完成所有验证，不靠错误后的补偿删除。

## 自审发现并修正的两项回归

首次公开API门禁发现内部函数字段使原ReliableSubscribeOptions不可比较，保留gates-static和options-comparable-red；改用内部回调指针后原可比较性及公开API门禁通过，不更新旧基线掩盖破坏。fanout-order-red另固定两个真实断言失败：类型回调把A1/A3排在A2前；真实Redis的批量处理器失败前，原控制处理器已执行后序3项。修正为连续类型/唯一处理器批次，重叠或原控制参与时交错逐条；fanout-order-green-race三轮含真实MySQL通过。均保留失败原件，不把第一次通过当最终完整验收。

五轴审查及已修正问题见[自审记录](SHARED_KEY_BATCH_DELIVERY_REVIEW_2026-11-23.md)。

## 最终源码隔离补测（10秒持续窗口）

最终实现单条/批量各三轮，每轮800条、每50ms四条、N4/W32/GOMAXPROCS1，顺序独占本轮Redis/MySQL，不与本轮故障或其他Broker测试并跑。进程CPU未设cgroup限额；MySQL为2CPU/1GiB容器。不是原消费方1CPU/1GiB宿主性能复跑，也不是长期稳态容量认证。暂态SQL错误已在最终探针实际累计。

| 轮次 | SQL事务 | 发布至SQL提交平均（ms） | P50（ms） | P95（ms） | P99（ms） | 最终错误/PEL |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 800→200 | 69.387→71.073 | 62.755→65.613 | 142.103→133.188 | 160.136→145.010 | 均0/0 |
| 2 | 800→200 | 68.507→71.405 | 63.123→68.961 | 139.665→131.645 | 153.134→136.084 | 均0/0 |
| 3 | 800→202 | 67.514→69.946 | 60.346→66.379 | 139.623→126.428 | 153.701→132.452 | 均0/0 |

事务约减少75%，本轮P99均下降，但平均及中位数略有上升；前述探索差轮继续保留。固定80条/秒输入仅证明在该负载收敛，不能据此宣称饱和吞吐、业务端到端或Full-E4容量通过。原始JSON保留最大值、排空、峰值PEL、每批事务时钟、Go CPU/GC/分配；未采集设备I/O、CPU限流仍为null。

## 修改文件与函数

| 文件 | 责任 |
| --- | --- |
| mq/shared_key_batch.go、manager_shared_batch.go | 可选能力、MaxBatch/Provider/必需组/失败策略校验 |
| mq/mq.go、shared_key_batch_callback.go | 内部批回调指针，保留原公开选项可比较性 |
| mq/provider_redis_shared_batch.go | 原PEL前沿领取、同步真实回调、全部成功后fenced批量ACK |
| mq/provider_redis_shared.go、provider_redis_keyed.go | 复用原按键租约/固定worker；清理已消失批尾提示 |
| mq/provider_redis.go、observability/provider.go | 原处理时钟与固定批次数/消息数观测 |
| event/servicebridge_shared_batch.go、shared_key_batch_subscription.go | 同Stream可靠入站校验、唯一外部引用、连续类型/重叠handler顺序、取消与真实退出 |
| event/mqbridge_shared_batch.go、stream.go | Broker key与原Envelope核验；原控制handler参与时保守交错逐条 |
| router/shared_key_batch_events.go | 正式ServiceContext入口、实例准入及订阅运行图 |
| examples/10-reliable-multi-instance | 保留默认单条，显式环境变量演示批量 |

新可选外部接口继承既有BrokerOnlyReliableExternalSubscriber，正式MQBridge复核同一Stream及可靠连接；旧外桥不被偷偷当批量支持者。stream-binding-red固定接错Stream仍注册成功，修正后三轮真实ServiceContext/race通过。没有增加旧Provider必选方法。

## 最终验证回执

所有下列命令退出码0；命令/bytes/SHA详见归档内同名json。全包的部分外部依赖用例依原环境条件SKIP，单独执行的原生接管、SQL和网络场景不由这些SKIP替代。

- `provider-first-green`：2.993秒，日志299字节，SHA256 `d85a2c6f0e113192cb1bd739a522682f1dbc1af1d1e06ca55ea64c824edde6f6`。
- `provider-boundaries-race`：6.084秒，日志2223字节，SHA256 `60bc4b0f4418a4edbaeedfff54569ac99f185d1a0e1f86324dc55ea7f82ec57d`。
- `extra-contract-race`：27.357秒，日志1481字节，SHA256 `d08515d74856fdcee82ae4fb494a272ea87f507dcbd537697186f415479d8b94`。
- `mysql-rollback-race`：6.902秒，日志1601字节，SHA256 `29015437aad320a448fd100df38fd04bc6b5adfdf70cf87b71f2ed9a57f12f5a`。
- `release-native-version-process-race`：261.135秒，日志4207字节，SHA256 `52572c2f4eec3252c8aa0ea65280670db2056fac17f87eb2b7541b8a5730a94a`。
- `sealed-packages`：83.132秒，日志241字节，SHA256 `68e44af6d0de157604b9567fe92765989a0fbb743de63a4f8ddeac4b109e7889`。
- `sealed-packages-race`：95.397秒，日志241字节，SHA256 `3a2240534df451f2b4ece326c0768532691315e8ac313eac9ca7ad52a7554d4f`。
- `post-review-packages`：54.074秒，日志119字节，SHA256 `46d1aaa3912dc6d002101c661f4a6fc71f0a082dd514cf309ebfe7d4a48a5f53`。
- `post-review-packages-race`：55.683秒，日志119字节，SHA256 `3c8e8c0ead790570ec0df10bd1293c08bdaca620d4e4ff7d2c2db83ecb0435ff`。
- `post-review-example10-batch-race`：59.713秒，日志857字节，SHA256 `4756185d560fb2d855da3b94b9d2ff3cdcd7a2aa764a17e71e9ab6589895767c`。
- `isolated-mysql-sustained-comparison`：67.390秒，日志13480字节，SHA256 `d5467406ba02453a387175dc18eb4a427e08ef5e36b511056eb41c2bcf02149b`。
- `lifecycle-batch-race`：6.215秒，日志432字节，SHA256 `1478559580deb9696df04d19ae001c8197c88b876fa1a6a9ebdbbade615ae953`。
- `batch-network-process-race`：10.786秒，日志317字节，SHA256 `9659c4ce5d974af5f97bcad4b932bc79cd9a0234b2e5e8db02b01b6ea640cb10`。
- `stream-binding-green-race`：23.040秒，日志16009字节，SHA256 `d60279a089fcb68d92056b15ec3d3000a1c63daaac30dec7181c13b1aa6abf0c`。
- `final-bridge-packages`：116.294秒，日志530字节，SHA256 `38248859074225963d8638cade46496c9b0c055245f5d2532b960c23383ddb01`。
- `final-gates`：66.913秒，日志3475字节，SHA256 `eeb07e5a115c8e6966003560c52d08ee055986526c6dcaf31dac46f5a77c7344`。

最终Provider源码原生接管记录：正式旧模块PID40152提交后、ACK前被SIGKILL，PID40194在119.362秒恢复；候选PID43389第三项SQL后、提交前被SIGKILL，PID43390在119.955秒恢复。保留原8条消息/ID/正文/游标；每阶段事实和回执各8且各生效一次、PEL0。末次外桥同Stream启动门禁由单独完整普通/race额外验证；原生场景不使用该误接线。

新增批量网络测试复用既有真实双进程TCP代理，实际断开旧消费者连接、恢复及重入，拒绝旧owner迟到ACK；故障夹具对自己一个失联租约显式加速到10ms，仅用于制造换主，不代表生产接管时间。上列独立硬杀场景仍使用原生至少两分钟租约。生命周期实测：离线必需组未完成时保留8条原件，全部必需组完成且满足本测试声明的保留条件后，才经原正式Reclaim回收；不清消息绕过任何门禁。

已归档原始RED、夹具FAIL和全部实际命令：`docs/codex/evidence/shared-key-batch-20261123/raw-evidence.tar.gz`，90259 bytes，SHA256 `48865fa050b14140436f4146eb339b17c1a1485939dc1115e76234d12e9bb404`；183项完整读回校验，含36个当前Go源码文件指纹。未包含凭据或原生执行二进制；二进制构建sum/sha及模块绑定保留。正式Git/tag/Proxy/SumDB身份以发布后的独立回执为准，本文不预先编造发布结果。
