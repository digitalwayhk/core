# 同键批量交付五轴自审

本轮由当前 Core 会话自行逐文件审查，未新开 Agent、Task 或 Orca 终端；不冒充独立审计。基线为 aaf8ba08/v1.15.0，正式结论以最后的命令回执为准。

| 轴 | 发现与处理 | 证明及剩余边界 |
| --- | --- | --- |
| 正确性 | 保留每键最早前缀、实际成功后整批 fenced ACK；取消/未知不确认。发现混合类型按处理器聚合会越序，另有原控制handler先执行后序的回归，已先RED再修复 | fanout-order-red 两个真实失败断言；GREEN/race三轮，真实SQL第三项回滚、其他key继续。已提交子段可合法重复，仍依原ID幂等 |
| 可读性 | 将公开合同、Manager、Provider、EventBridge及ServiceContext按责任拆文件；复用已有引用和Close管理 | 生产代码仅一条可选接线，没有业务重试状态机、第二队列或每条goroutine；篇幅主要来自真实Broker/SQL/独立进程测试 |
| 架构与兼容 | 原单条零值、Provider必选方法、原组/W/N/PEL/游标/消息字段不变。自审发现Options函数字段破坏可比较性，改为内部指针 | options-comparable-red→GREEN，原公开API基线未改，public-api接受全部加性变化；旧正式模块同原组真实混跑 |
| 安全与生命周期 | 真实key token、组标记、全部PEL ID先验证，再ACK。callback公开消息被篡改不影响私有原ID；失败、超时和Close不遗弃实际回调 | 旧token、迟到完成、ACK回执丢失、取消和ScriptFlush均真实Redis覆盖；应用跨副本幂等必需，租约不能强杀业务SQL/HTTP。没有记录正文/凭据或新增动态业务指标标签 |
| 性能与资源 | 不扩大W/N；原读取轮中清理批尾已消失时钟，批前沿扫描最多W、实际批最多64，无凑批等待 | N2/W8受控持续输入及关闭证明有界；事务320→80，首轮P99回退原样保留，组件性能不等于消费方容量。多处理器重叠时为保序缩短实际回调 |

首版自动DLQ `MaxDeliveries>0` 明确拒绝，不能猜批内归责、关闭原策略或改observe。无该需求的原阻断型SharedKeys可以显式采用；原单条有限重试保持。未接入/未验证的消费方仍为NOT_RUN，不替消费方裁决其业务失败合同。

没有依赖、业务SQL模型、write-behind/Badger格式、Ownership目录或WS协议变更。NATS真实Broker、Redis Cluster、物理断电、消费方部署/UAT/容量均NOT_RUN。发布需最终普通/race、真实原生接管、示例、兼容及正式发布门禁实际通过后进行，不以本审查文件替代测试。
