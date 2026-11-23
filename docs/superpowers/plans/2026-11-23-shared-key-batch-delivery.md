# 原SharedKeys组同键有界批量交付实施计划

基线aaf8ba08/v1.15.0，分支feat/shared-key-batch-delivery；只在既有Core工作区操作，不触碰Bitzoom/Full-E4，不开新Agent/Task/Orca终端。

## 实际根因与最小路线

原runReliableKeyedOwner按key只保存队首task；processSharedReliableMessage在按键lease中调用processReliableMessage，单次handler及fenced XACK均仅一条。不能把原W预取窗口当作批量handler，也不能借Owned换scope/group。

复用原调度/固定N worker、W、PEL恢复、每键随机token及续约：新模式在实际拿到key租约后，以原PEL最前W条为有限范围，验证当前队首并取同键已就绪连续前缀，最多MaxBatch（1..64，应用显式4）。只认原消息ID和原ordering_key；不同键可穿插但同键不可跳过。领取既有项，不读新消息凑批、不复制原件。当前task不在有限前沿时拒绝并背压，不越过超限旧PEL。

新Provider可选接口SharedKeyBatchReliableMQProvider与MQManager.SubscribeSharedKeyBatchReliable：handler形状func(context.Context,string,[]*Message)error。string是Broker原OrderingKey，供桥验证Envelope.ShardKey；不修改Message/Envelope身份或业务字段。Redis内部选项承载回调，不扩大旧公开选项默认行为。NATS等未声明者明确拒绝，建立后仍禁止在线切Provider。

Event层新增显式SharedKeyBatchSubscription、ServiceEventBridge/ServiceContext.SubscribeSharedKeyBatchEvent。仅外部可靠SharedKeys入站，不在本进程发布阶段同步执行；不新增业务worker。Subject、EventType、KeyConcurrency、Prefetch、MaxBatch及batch Handler。复用原externalSubscriptionRef，每subject/group只建一个订阅；相同配置的多个类型/通配handler共同分发，全部匹配handler成功才ACK。单进程同subject单条/批量形状或预算冲突明确失败；跨进程旧单条和新批量仍可使用相同原shared-key-v1:W标记与key token，实测混跑和回退。

## 可靠性与生命周期

- batch仅在原key lease下领取；业务实际退出前继续原续约/占worker。错误、取消、超时/未知不ACK；原key短退避保留，其他key继续。
- 成功后校验context和当前token，Lua先核对所有原ID仍pending，再同命令XACK整个已提交批；不能逐条ACK后中途丢失token产生新批部分提交。原生命周期必需组/W/保留/容量/安全回收不变。
- 新接口不替应用推断是哪条导致失败。首版对Retry.MaxDeliveries>0的自动DLQ策略明确拒绝（单条接口原有限重投/DLQ不变），不能把无辜批成员自动死信或静默关闭策略。阻断型失败继续原退避重投。HandlerTimeout若声明则取消实际callback context，仍等真实退出，不替补worker。需向消费方确认现役policy，不能盲猜。
- ACK已执行但响应未知时原调度复核PEL不重放已ACK项；提交后ACK之前崩溃可能重放，业务必须按原EventID幂等，批次边界不是稳定身份。批内第三项失败的原子回滚由应用同一事务保证。
- Close/单独取消延续原真实退出合同。新桥持有原handlerMu/wg和每订阅context，取消后迟到回调不能产生成功ACK；没有handler时不能以nil冒充消费成功。
- 仅新模式清理readTimes中已离开原PEL前沿的批尾提示，防止ACK多条后留下过期读时钟。原单条调度和跨读取窗口修复保持。

## 验证顺序

1. 在正式旧源码用真实Redis写失败测试：本地测试适配器只在没有新接口时沿原SubscribeReliable传一条；预装4条同键，handler实际收到1而非4形成真实RED，不以缺API编译失败代替。
2. 新模式GREEN：4条连续前缀、不足4不等凑批；A阻塞时B推进；失败/取消/迟到/租约变更不ACK；W/N不增；消息/组/游标不变；未知ACK及ScriptFlush。
3. 真ServiceContext→EventBridge→MQManager→Redis、多个handler/类型/通配/Subject隔离和取消；Provider与非法组合拒绝；Collector固定低基数指标。
4. 真MySQL应用单事务/第三条回滚、幂等原ID，成功提交后才ACK；健康键独立前进。
5. 原v1.15.0模块构建旧进程与候选进程混跑原组；真实SIGKILL前/后提交、原生至少2分钟lease接管、新PID原SQL/PEL恢复，旧代迟到ACK拒绝。不能把同进程两个对象当真实版本/进程。
6. 串行真实依赖mq/event/router/observability普通/race、例10 HTTP/原订阅及生命周期/窗口回归；固定数据/资源单条对4条多轮对照，报告差轮，不承诺Full容量。
7. 更新权威skill、API/兼容/示例10/升级与验收文档，五轴自审，正式发布门禁；新公开能力MINOR，发布前核下个合法tag，官方Proxy/SumDB冷包核对。原始FAIL/SKIP/NOT_RUN及命令/字节/SHA全部保留。

## 实施前自审

- 保序取原PEL最早同键前缀，不靠应用正文宣称key；key lease兼容旧进程，token未知失败关闭。
- 不等待凑批；不扩大W/N、不无限预取；已有超限PEL前沿仍背压，不能承诺任意长热点后方的键无等待。
- 新可选接口及显式桥入口，不改变旧零值；有限DLQ语义无法批内归责时拒绝而非伪装支持。
- 成功业务提交、Broker ACK和应用经济效果是三个边界；重投仍由原幂等收敛，不宣称exactly-once。
- Provider只管技术消息，应用决定原事务/失败及合法业务key；不写金融SQL，不修改消费方。

## 实施中实际修正

先取得原真实RED，再加入独立进程/SQL边界。自审另取得公开Options可比较性RED及混合类型/原控制处理器越序RED，分别使用内部指针和连续类型/唯一处理器分段修正。原SQL有限自动DLQ不猜批内归责，首版明确拒绝MaxDeliveries>0；不能为接入改策略。性能差轮及夹具循环引用失败均保留；最终结果以正式指南与命令证据为准。
