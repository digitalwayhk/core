# 10：可靠事件的多实例分键消费

本例用正式 `ServiceContext.SubscribeEvent` 验证跨实例分担（原合同始于 v1.4.4）；当前仅Broker接线需使用 v1.6.0 或之后的正式版本。一个 `event-submit` 发布服务与两个同名 `event-worker` 消费服务运行在三个独立进程；消费者共享同一 subject 和逻辑服务 group，使用 `user:<UserID>` 作为 `ShardKey`。不用应用自建 worker、Redis 锁、独立业务组或 Broadcast。

## 仅经Broker可靠消费（本轮新增）

本例消费端通过原 `ServiceContext.SubscribeEvent` 显式设置 `BrokerOnly:true`：

```go
stop, err := sc.SubscribeEvent(event.Subscription{
    Subject: contract.Subject, EventType: contract.EventType,
    Reliable: true, BrokerOnly: true,
    SharedKeys: true, KeyConcurrency: 1, Prefetch: 8,
    Handler: business.Current.Handle,
})
```

该handler只在外部可靠MQ入站执行，本进程发布阶段不会同步执行；Source等于本服务也照常消费。其他旧订阅的 `BrokerOnly:false` 零值仍保留本地控制交付及外部可靠消费，不需要改动。此选项不提高并发、不改变SharedKeys或生命周期，也不提供跨主题全局顺序。

仅Broker模式要求可靠订阅、有效Subject、逻辑服务组以及接回同一Stream的可靠外部适配器；缺失时Initialize直接返回错误，不能在MQ关闭时悄悄成为本地订阅。同主题新旧模式共用一个实际组订阅，匹配handler全部成功后才允许ACK。取消/关闭时在途handler须实际退出；超时不等于业务已停止。

有持久业务事实的应用仍须在handler内完成原Inbox/业务事务后成功返回。Outbox发布标记只表示Broker接受，不等于投影完成；Broker已接受而Outbox确认前崩溃可能以原身份重发。本例内存进度仍不是持久Inbox。完整边界及Core真实独立进程证据见[接入与验收](../../docs/codex/archive/EVENT_BROKER_ONLY_DELIVERY_2026-10-26.md)。本轮未替任何消费方接入或验证业务容量。

## 运行

要求 Go 及一个**专用于本演示**的 Redis（实际验收 Redis 8.0.3）。不要使用其他项目的 Broker。源码永久位于本目录，运行配置放各自目录。先在 Core 根目录编译：

```bash
go build -o /tmp/core-demo10 ./examples/10-reliable-multi-instance/main
mkdir -p /tmp/core-demo10-producer /tmp/core-demo10-worker1 /tmp/core-demo10-worker2
```

分别在三个终端启动，示例假定专属 Redis 为 `127.0.0.1:16379`；替换为自己的明确地址，三个进程必须使用同一独占前缀：

```bash
cd /tmp/core-demo10-producer
CORE_DEMO10_ROLE=producer CORE_DEMO10_INDEX=3 CORE_DEMO10_REDIS_ADDR=127.0.0.1:16379 CORE_DEMO10_PREFIX=example10-local /tmp/core-demo10 -p 50100 -grpc 51100 -view 0
```

```bash
cd /tmp/core-demo10-worker1
CORE_DEMO10_ROLE=worker CORE_DEMO10_INDEX=1 CORE_DEMO10_REDIS_ADDR=127.0.0.1:16379 CORE_DEMO10_PREFIX=example10-local /tmp/core-demo10 -p 50200 -grpc 51200 -view 0
```

```bash
cd /tmp/core-demo10-worker2
CORE_DEMO10_ROLE=worker CORE_DEMO10_INDEX=2 CORE_DEMO10_REDIS_ADDR=127.0.0.1:16379 CORE_DEMO10_PREFIX=example10-local /tmp/core-demo10 -p 50300 -grpc 51300 -view 0
```

系统端口为上述 `-p`，业务端口分别为 `50101/50201/50301`。实例编号必须唯一；每个运行目录保存自身配置；本例沿用框架默认实例身份模式，不承诺 instanceID 跨重启不变，执行租约 token 也不永久绑定实例。内部 insecure gRPC 仅用于本机演示，生产须采用 mTLS 或可信 mesh。

## 操作与观察

在三个服务的业务端口分别访问 `/api/servermanage/testtoken?userid=101&type=0`，提取返回的用户令牌；再为用户 `202` 各取一次。TestToken 仅用于本地开发，不创建持久管理员；每个服务的令牌独立，不混用 Manage/ServerManage 认证域。

用发布服务的用户 101 令牌请求：

```http
POST http://127.0.0.1:50101/api/event-submit/submit
Authorization: Bearer <发布服务用户101令牌>
Content-Type: application/json

{"requestID":"a-1","sequence":1,"delayMillis":3000}
```

立即用用户 202 的发布令牌提交 `{"requestID":"b-1","sequence":1}`。分别用各消费服务对应的用户令牌调用：

```http
POST http://127.0.0.1:50201/api/event-worker/progress
POST http://127.0.0.1:50301/api/event-worker/progress
```

响应含本进程 `pid`、`instanceID`、当前用户的 `receipts` 和 MQ 快照。每实例 `KeyConcurrency=1`、组级 `Prefetch=8`；A 尚在 running 时，另一 PID 应完成 B。再以 101 提交 `{"requestID":"a-2","sequence":2,"failFirst":true}`，验证它在 A1 完成后处理、首次失败重投后完成。`FailFirst` 是**每副本首次**失败，接管到其他副本可能再次首次失败。

Core 保证同 subject/group/key 的 **Broker 接收顺序**，不会根据本例业务 `sequence` 排序，也不提供跨 subject 的全局用户顺序。副本分配随空闲执行能力变化，不承诺轮询或每个用户永久固定同一实例。

## 演示边界

这里没有数据库模型；不建立空壳 `EnsureStorage`，不引入虚假的业务事务。发布接口直接交给正式 MQBridge，成功只表示 Broker 接收，**不表示业务已完成**。业务数据和投递意图需原子提交的项目，应按自己的持久层使用事务 Outbox；本例不替代该机制。

进度保存在本进程内，最多 256 条，仅淘汰已完成记录；重启会丢失进度，不能当持久 Inbox 或跨副本幂等依据。生产必须自行选择同业务事务的持久幂等方案。相同用户/requestID 生成稳定 EventID，但此例不承诺冲突 payload 检测或永久去重。

生命周期策略由本例明确选择：一个必需组 `event-worker`、至少保留 1 秒、硬上限 10000 条、有限回收预算。它不是 Core 通用默认值；容量满会返回背压，不能改 observe、清消息或删组绕过。单 key 的阻塞消息充满整个预取预算时，后方新 key 仍会受容量背压。

停掉一个消费进程，另一个可以处理其他空闲 key。硬杀后的未完成 key 要等待原生租约过期才能接管（默认约两分钟）；租约过期不证明旧业务代码已停止。完整恢复、连接故障和旧 owner ACK fencing 的独立进程证据见 [修复验收](../../docs/codex/archive/SHARED_KEY_RELIABLE_CONSUMPTION_2026-10-20.md)。

## 自动验收

使用独占 Redis 串行运行，不与全局命令计数测试并发：

```bash
CORE_TEST_REDIS_ADDR=127.0.0.1:16379 go test -p 1 -race ./examples/10-reliable-multi-instance/... ./examples/integration/10-reliable-multi-instance -count=1 -v -timeout=4m
```

测试复用标准进程/HTTP/TestToken 工具，启动三个真实服务，断言两个不同 PID 都处理、慢 key 不阻塞另一个 key、同用户顺序、失败重投、匿名拒绝和用户隔离。没有 Redis 时显式跳过，不将 skip 当通过。

## v1.12.1 轮询成本与升级

本例普通Reliable+SharedKeys消费会话仅复用仍被本地task屏障挡住的已知PEL ID，提示合计≤原W，不确认或跳过消息。前序完成或原项已被ACK后释放提示、按原cursor回绕；缺正文仍在重新取原件时拒绝。原N/W、group、SharedKeys标记和消息保持，不需清理或调参。发生容量stale拒绝的发布进程需要分别升级，不能只靠消费者升级刷新其内存快照；Owned专用reader并不由本例证明性能改善。真实微基准和组件/消费方边界见[专项](../../docs/codex/archive/REDIS_PENDING_CAPACITY_BUDGET_2026-11-14.md)。

## 同key后继间隙排查

普通SharedKeys已知候选正文在原PEL窗口内使用有界pipeline，减少串行往返，无需更改本示例接线或W/N。handler返回到后继开始仍包括owner校验/成功ACK/release、PEL/调度和网络，不能把50ms重试常量直接认定为业务间隙原因。真实三进程、受控网络对照与原生租约恢复见[专项验收](../../docs/codex/archive/REDIS_SHARED_KEY_SUCCESSOR_GAP_2026-11-17.md)，不代表业务UAT或容量通过。

## 可选：原组同键最多4条

消费进程显式设置 `CORE_DEMO10_MAX_BATCH=4` 后使用正式 `SubscribeSharedKeyBatchEvent`；不设置/0仍走上文原单条入口。两个副本仍使用原subject/group/OrderingKey和W8/N1，已有一条立即执行，不等凑满；不转Owned、不建立应用worker。可对上文三个真实进程采用同样运行方式，仅给worker加该环境变量。

`business.Progress.HandleBatch` 仅顺序更新内存演示进度，**不是数据库原子事务或持久Inbox**；前项成功后后项失败，重投可能重新经过前项。生产须把批内业务事实和每个原EventID幂等放进自己的原SQL事务，不根据批次边界生成新身份。真实SQL第三项回滚、旧正式模块混跑与原生租约恢复由[Core专项](../../docs/codex/archive/SHARED_KEY_BATCH_DELIVERY_2026-11-23.md)验证，不能由演示内存进度推导。

本例原生命周期未配置自动DLQ；新批量接口明确拒绝MaxDeliveries>0，不得通过改生命周期来绕过。批量/单条不可在同一进程同subject混用，不同进程滚动可共用原组；停稳实际handler后可退回单条，保留原W和标记。

批量三进程回归命令：`CORE_DEMO10_MAX_BATCH=4 CORE_TEST_REDIS_ADDR=127.0.0.1:16379 go test -p 1 -race ./examples/10-reliable-multi-instance/... ./examples/integration/10-reliable-multi-instance -count=1 -v -timeout=4m`。环境变量是本演示接线，不是Core全局配置。
