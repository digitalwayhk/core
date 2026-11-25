# Core 发布策略

## 版本规则

- 使用 SemVer 标签 `vMAJOR.MINOR.PATCH`，保护已登记公共表面；历史 `v0.x` 版本也不能以未到 1.0 为由静默破坏。
- PATCH：兼容修复；MINOR：加性 API/能力；MAJOR：经批准且附迁移证据的破坏性变更。
- 安全修复允许有意收紧行为，但必须在 changelog 的 Security/Changed 中说明迁移影响。

## 发布前置条件

1. 工作区干净，HEAD 为计划发布提交。
2. `CHANGELOG.md` 的 Unreleased 包含本次变更、迁移和安全影响。
3. `api-compat`、`public-api`、`config-contract`、`security` 全部通过。
4. 公共 API 破坏必须有批准记录、迁移说明和受支持消费方 smoke 证据。消费方的支持范围和按版本验收结果以[消费方兼容性矩阵](codex/CONSUMER_COMPATIBILITY_MATRIX.md)为准，已退役项目仅保留历史记录。
5. 废弃项满足登记窗口，不能提前删除。
6. 发布人显式创建签名或 annotated tag；脚本不得自动 tag、push 或发布。
7. 经批准的直接删除不得进入 PATCH/MINOR；候选版本必须提升 MAJOR，并在消费方矩阵记录受支持消费方的精确提交 smoke。
8. Core 发布使用已提交的 `pkg/server/run/dist`，通过 `go:embed` 嵌入二进制；内嵌产物须通过现有 `check-web-dist-sync` 检查。普通 Go 消费方无需获取前端子模块。子模块精确 SHA 的远端可获取性属于前端源码维护、重建及独立部署检查，不作为使用既有内嵌产物的 Core 发布阻断。

## 发布流程

```bash
./scripts/test.sh release-contract
CORE_RELEASE_VERSION=v1.0.0 ./scripts/release-check.sh --release
git tag -a v1.0.0 -m "core v1.0.0"
git push origin v1.0.0
```

最后两条命令必须由发布负责人人工执行。发布脚本只读检查。

## 回滚

启用了版本专属持久状态时，不能直接用旧二进制打开原卷。例如 v1.5.0 显式 write-behind 失败处置冻结 policy、预算和交接状态，旧版本不识别；应先停止实际在途工作并保持原卷，使用兼容新状态的修复版本恢复，或制定经验证的显式迁移。禁止删 mode/pending 或清业务数据绕过。以下普通代码回滚步骤仅适用于未引入此类状态、或已完成状态兼容验证的部署。

- 代码回滚到上一稳定 tag，并重新运行 `release-contract`。
- 下游将 `go.mod` 锁回上一 tag/精确 commit，执行各自 smoke 后再部署。
- 涉及内部传输切换时，按 `docs/codex/GRPC_TRANSPORT_MIGRATION.md` 同时回滚 Core、配置和启动参数，禁止新旧节点混跑。
- 不移动或重写已发布 tag；错误版本发布新 PATCH 修复并在 changelog 记录。

## 责任边界

- Core owner：兼容基线、changelog、tag 候选和回滚说明。
- 子系统 owner：行为测试、迁移说明和运维影响。
- 消费方 owner：精确版本锁定和本仓库之外的 smoke 结果。
