# Digitalway Core 设计专题与运维契约文档导航

本目录保存 `github.com/digitalwayhk/core` 的现行运维契约、兼容矩阵、能力边界指南与历史专项归档。
日常 AI/后端开发规范请以唯一权威源 [docs/ai/core-skill/SKILL.md](../ai/core-skill/SKILL.md) 为准，本目录下的现行指南与其互补。

## 现行权威契约与兼容基线

| 文档 | 用途 |
| :--- | :--- |
| [API_COMPATIBILITY_SURFACE.md](./API_COMPATIBILITY_SURFACE.md) | 各公开包与加性扩展接口的稳定级别及发布兼容要求 |
| [CONFIG_RUNTIME_CAPABILITY_MATRIX.md](./CONFIG_RUNTIME_CAPABILITY_MATRIX.md) | `ServerConfig` 各配置字段到运行时实际能力的映射矩阵 |
| [CI_QUALITY_GATE_MATRIX.md](./CI_QUALITY_GATE_MATRIX.md) | `scripts/ci.sh` 与 GitHub Actions 阻断/观察/定时门禁契约 |
| [CONSUMER_COMPATIBILITY_MATRIX.md](./CONSUMER_COMPATIBILITY_MATRIX.md) | 下游消费方支持范围与按版本发布的验证结果登记 |
| [DEPRECATION_REGISTER.md](./DEPRECATION_REGISTER.md) | 已废弃公开 API 的替代入口、最早移除版本与迁移登记 |
| [BREAKING_CHANGE_APPROVAL.md](./BREAKING_CHANGE_APPROVAL.md) | 破坏性变更审批记录 |

## 架构、存储与运维长期指南

| 文档 | 主题 |
| :--- | :--- |
| [FRAMEWORK_USAGE_GUIDE.md](./FRAMEWORK_USAGE_GUIDE.md) | 框架各能力成熟度分级（Stable / Conditional / Experimental）与适用场景 |
| [ROUTERINFO_RUNTIME_GUIDE.md](./ROUTERINFO_RUNTIME_GUIDE.md) | `RouterInfo` 注册冻结、认证域、`WithInternalCallers` 与运行时模型 |
| [LOGGING_AUDIT_AND_STANDARD.md](./LOGGING_AUDIT_AND_STANDARD.md) | `logx` 日志级别、脱敏规则与框架错误归属约定 |
| [CONSUMER_AI_SKILL_SETUP.md](./CONSUMER_AI_SKILL_SETUP.md) | 下游消费方仓库安装与识别 AI Skill 的完整说明 |
| [UPGRADE_FROM_V1_3.md](./UPGRADE_FROM_V1_3.md) | 从早期版本升级到最新稳定版的关键配置与存储迁移清单 |
| [POSTGRESQL_STORAGE_GUIDE.md](./POSTGRESQL_STORAGE_GUIDE.md) | SQLite / MySQL / PostgreSQL 统一存储配置、启动预热与聚合约定 |
| [EXTERNAL_INTEGRATION_GUIDE.md](./EXTERNAL_INTEGRATION_GUIDE.md) | 外部依赖（MySQL / Redis / etcd / NATS / MongoDB）集成与测试规范 |
| [GRPC_TRANSPORT_MIGRATION.md](./GRPC_TRANSPORT_MIGRATION.md) | 内部同步传输 gRPC / mTLS 身份与回滚边界 |
| [CORE_INTERNAL_NOTIFICATION_LIFECYCLE_GUIDE.md](./CORE_INTERNAL_NOTIFICATION_LIFECYCLE_GUIDE.md) | 内部通知广播生命周期与撤销监听标准 |
| [STABLE_INSTANCE_IDENTITY_GUIDE.md](./STABLE_INSTANCE_IDENTITY_GUIDE.md) | `Cluster.IdentityMode=stable` 持久实例身份与独立编号权威 |
| [MQ_MESSAGE_LIFECYCLE_GUIDE.md](./MQ_MESSAGE_LIFECYCLE_GUIDE.md) | MQ 消息生命周期状态机、消费组安全回收与 Provider 扩展规范 |
| [NATS_JETSTREAM_WRITE_PATH_GUIDE.md](./NATS_JETSTREAM_WRITE_PATH_GUIDE.md) | NATS JetStream 可靠写路径与容量策略 |
| [OWNERSHIP_DYNAMIC_KEYS_GUIDE.md](./OWNERSHIP_DYNAMIC_KEYS_GUIDE.md) | 持续归属动态 Key 注册、Gateway 引用同步与恢复边界 |
| [OWNERSHIP_SQL_TASKS_GUIDE.md](./OWNERSHIP_SQL_TASKS_GUIDE.md) | 持久 SQL 任务归属、阻塞诊断与同租约独立组共享锁 |
| [SCOPED_EVENT_OWNERSHIP_GUIDE.md](./SCOPED_EVENT_OWNERSHIP_GUIDE.md) | 跨主题持续事件归属整体架构与接入契约 |
| [WRITE_BEHIND_SYNC_GUIDE.md](./WRITE_BEHIND_SYNC_GUIDE.md) | `PrefixedBadgerDB` / `ReliableWriteStore` 写后同步配置与确认边界 |
| [WRITE_BEHIND_FAILURE_DISPOSITION_GUIDE.md](./WRITE_BEHIND_FAILURE_DISPOSITION_GUIDE.md) | 有界失败处置、未知结果确认与错误链保留 |
| [WRITE_BEHIND_INDEPENDENT_GROUP_DRAIN_GUIDE.md](./WRITE_BEHIND_INDEPENDENT_GROUP_DRAIN_GUIDE.md) | 同库独立顺序组并发排空选项与接入契约 |
| [WRITE_BEHIND_TERMINAL_RETENTION_GUIDE.md](./WRITE_BEHIND_TERMINAL_RETENTION_GUIDE.md) | 终态快照瘦身、压缩与磁盘回收运维边界 |
| [RELIABLE_LOCAL_SCAN_PAGE_GUIDE.md](./RELIABLE_LOCAL_SCAN_PAGE_GUIDE.md) | `ScanLocalPage` 分页恢复与内存有界扫描 |
| [PERFORMANCE_SLO_BASELINE.md](./PERFORMANCE_SLO_BASELINE.md) | 性能基线与监控指标口径 |

## 子目录与历史归档

- [cases/](./cases/)：历史线上问题或容量失败复盘案例（如连接池放大与全局串行瓶颈）。
- [bench-configs/](./bench-configs/)：压测使用的数据库参数参考配置。
- [plans/](./plans/)：早期架构治理拆分后的专题实施计划记录。
- [evidence/](./evidence/)：历史版本验收保留的原始命令与日志证据目录。
- `archive/`：历史版本（`v1.4`～`v1.17`）专项诊断报告、单次发布验收记录与审查 Prompt 归档，仅供追溯历史演进，不代表当前推荐配置或默认行为。
