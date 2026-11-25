# CI 质量门禁矩阵

本文是 `scripts/ci.sh`、本地开发与 GitHub Actions 的门禁契约。状态为“已启用”的 gate 必须能在干净检出中直接运行；“观察”或“定时”不等于通过，失败时仍需保留日志并指向 owner。

| Gate | 状态 | 阻断 | 触发 | 预算 | 命令 | 外部依赖 | Owner | 提升条件 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `required/quick` | 已启用 | 是 | PR、push | 5 分钟 | `./scripts/test.sh quick` | 无 | core | 快速包与 server vet 稳定通过 |
| `required/contracts` | 已启用 | 是 | PR、push | 8 分钟 | `./scripts/test.sh release-contract` | 无 | release tooling | API、安全、配置与发布候选契约全绿 |
| `required/ai-skill` | 已启用 | 是 | PR、push | 2 分钟 | `./scripts/check-ai-skill.sh` | 无 | docs/ai | 权威 skill 目录与各代理指针文件保持闭合 |
| `required/web-dist-sync` | 已启用 | 是 | PR、push | 1 分钟 | `./scripts/check-web-dist-sync.sh` | 无 | web/admin | 已提交的 `pkg/server/run/dist/build-info.json` 的 `frontend_commit` 与 `git ls-tree HEAD web/admin` 的子模块指针一致；只读校验，不联网、不需要 node/yarn、不触发前端构建，本机约 1 秒 |
| `required/server-manage` | 已启用 | 是 | PR、push | 10 分钟 | `go test ./pkg/server/... ./service/manage/... -count=1 -timeout=10m` | 无 | server/manage | 默认测试不连接外部服务 |
| `required/simple-shop` | 已启用 | 是 | PR、push | 5 分钟 | `go test ./examples/integration/01-simple-shop -count=1 -timeout=10m` | 无 | examples/server | 守 WebSocket 认证边界等端到端回归；本机测试约 28 秒、含构建约 80 秒，不连接外部服务 |
| `required/race` | 已启用 | 是 | PR、push | 12 分钟 | `./scripts/test.sh concurrency-race` | 无 | server/manage | 单轮 race 分片无已知不稳定项 |
| `observational/persistence` | 观察（本地与 Docker 已通过） | 否 | PR、push | 10 分钟 | `./scripts/test.sh persistence-unit` | 无 | persistence | 连续 CI 稳定后评估提升，不因一次本机通过直接升级 required |
| `observational/casdoor-rbac` | 观察（本地已通过） | 否 | PR、push | 10 分钟 | `./scripts/test.sh integration-casdoor-rbac` | 无 | examples/auth | 覆盖示例 05 的 Casdoor 双域登录、Webhook 与 Manage RBAC；本机热缓存约 29 秒、冷构建含依赖下载约 123 秒，连续稳定后评估提升 required |
| `observational/shop-microservices` | 观察（固定串行） | 否 | 手工、发布候选 | 20 分钟 | `./scripts/test.sh integration-shop-microservices` | Redis | examples/server | `-p 1` 串行运行示例 06 unit、同进程与三进程集成；验证 Manage owner、requestID、SupplierOrder、mTLS 身份及 Order 不暴露端口 |
| `scheduled/stress` | 定时 | 否 | nightly、手工 | 30 分钟 | `./scripts/test.sh concurrency-stress` | 无 | server lifecycle | 20 轮压力长期稳定后评估提升 |
| `scheduled/integration` | 定时（真实 driver 契约已通过） | 否 | nightly、手工 | 20 分钟 | `./scripts/test.sh integration-persistence` | Docker Compose | persistence | MySQL/MongoDB/ClickHouse 与清理已通过；连续 scheduled 稳定后评估提升 |

## 发布候选的消费方验收

- 旧 Go 后端 `digitalwayhk/futures` 已退役，原固定提交 `203ff8eda53a9691d9409d3ee32aa5868fa1d61f` 的 smoke 作为历史记录保留。Core 的 `web/admin` 内嵌产物检查继续执行。
- 当前受支持的 Bitzoom 按发布范围在其仓库执行验收，并在[消费方兼容性矩阵](CONSUMER_COMPATIBILITY_MATRIX.md)登记精确源码、Core 候选和结果。Core 正式模式验证发布契约。Bitzoom 候选源码真库验证、正式模块接入与实际部署分别记录。

## 外部能力状态

- etcd、Consul、Redis Streams、NATS JetStream 已有真实 Compose 集成命令，但不进入 PR required。
- Kafka 仅有基础设施 profile，Core 无内建 Provider，不登记虚假绿色 gate。

## Action 供应链锁定

| Action | 上游版本 | 完整提交 SHA | 用途 |
| --- | --- | --- | --- |
| `actions/checkout` | v4.2.2 | `11bd71901bbe5b1630ceea73d27597364c9af683` | 只读检出，禁用凭据持久化 |
| `actions/setup-go` | v5.5.0 | `d35c59abb061a4a6fb18e82ac0862c26744d6ab5` | 按根 `go.mod` 安装 Go 并缓存依赖 |
| `actions/upload-artifact` | v4.6.2 | `ea165f8d65b6e75b540449e92b4886f43607fa02` | 无论成功失败上传 gate 日志 |

升级 Action 时必须从官方仓库验证 tag 对应 SHA，并同时更新 workflow、本表和静态契约；不得只改注释版本或使用浮动 tag。

## 运行约束

- CI 与本地统一调用 `./scripts/ci.sh <gate>`，YAML 不复制测试包清单。
- `required/contracts` 先跑 `scripts/test-ci-contract.sh` 再跑发布候选检查；新增或删除 gate 必须同步 `scripts/ci.sh` 与本表，否则该门禁直接失败。
- `required/*` 不使用 Docker、外部服务、`rtk`、基线更新、tag、push 或隐式 `CORE_TEST_*` 环境变量。
- `required/web-dist-sync` 校验的是**真实已提交产物**：`scripts/test-build-web-admin.sh`（由 `./scripts/test.sh web-contract` 调用）只用合成 fixture 验证 `build-web-admin.sh` 的脚本行为，并明确断言真实 dist 不被改动，因此看不到仓库里 dist 与子模块指针的脱节。子模块指针必须取 `git ls-tree HEAD web/admin`，不能取子模块工作区 HEAD——后者会被本地 checkout 改动而放过已提交的漂移。升级前端时，`web/admin` 指针与重建后的 `pkg/server/run/dist` 必须在同一个提交里同时更新。
- `required/contracts` 中的文档契约锁定 `WithInternalCallers`、`x-internal-callers`、mTLS SAN、`SupplierOrder` 和 `requestID`；实现改变时必须同步当前指南和 skill，不能只更新历史计划。
- 调用方通过 `CI_ARTIFACT_DIR` 指定持久化日志目录；未指定时脚本使用并清理临时目录。
- 每次执行输出 gate、commit、Go 版本、耗时和退出码，不输出环境变量或凭据。
- 未知 gate 返回 2；测试子命令失败时保留原退出码，不吞错。
- `required/quick` 与 `required/server-manage` 有意重叠少量 manage 快速测试：前者提供开发反馈，后者验证完整 server/manage 边界；当前耗时预算允许该重叠。

## PostgreSQL 与三库透明验收

持久化门禁增加 PostgreSQL integration 构建标记测试、跨进程结构初始化和三库统一 StatSpec。integration-persistence 必须实际启动 postgres，测试依赖缺失不能算通过。发布仍要求 config-contract、api-compat、public-api、release-contract 和相关 race；07 多进程及09 HTTP结果另附验收证据。
