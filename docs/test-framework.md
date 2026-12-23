# 测试框架设计与运行模型

## 目标

测试框架要让开发者用一个稳定入口完成分层验证，测试数据与目标环境保持隔离，失败能给出可复核的场景与清理结果。测试范围可以随改动缩小，但无法证明安全的缩小必须退回到更完整的验证。

常用入口和环境细节分别见[测试环境](test-environment.md)与[MySQL 集成测试](mysql-test-environment.md)。

## 当前分层

| 层级 | 覆盖内容 | 入口与环境 | 主要用途 |
| --- | --- | --- | --- |
| 编排器回归 | `affected` 选测、MySQL 选择和框架入口行为 | `scripts/test_run_tests.py`，Python 标准库 | 每次测试命令运行前执行 |
| 快速自动化 | 前端、扩展 Node 用例和不依赖测试库的 Go 用例 | `./scripts/test.sh quick` | 快速反馈，允许 Go 测试缓存 |
| 改动范围 | 按文件选择 Node、Go 包或 modelcheck 专项 | `./scripts/test.sh affected` | 日常开发默认入口 |
| 数据库集成 | Go 集成用例，每个用例建立随机库和账号 | `full`、`billing`、`relay`、`route`，默认使用临时 tmpfs MySQL | 验证真实 MySQL 行为和并发 |
| 全仓回归 | 全部 Node 与 Go 包 | `./scripts/test.sh full` | 合并前或重要变更验收 |
| 磁盘语义 | 全仓回归及持久化行为 | `./scripts/test.sh disk`，使用经身份校验的本机独立 MySQL | 检查真实落盘语义 |
| 竞态 | modelcheck 包 Go Race Detector | `./scripts/test.sh race` | 并发逻辑回归 |
| 隔离工作台验收 | ECS2 服务、浏览器扩展、接口与页面流程 | `./scripts/accept-ecs2.sh` 和专项脚本 | 验证服务组合及浏览器行为 |
| 外部条件验收 | 真实 Codex CLI、在线官方价格和旧版迁移等 | 单独设置环境变量的专项测试 | 只在条件齐备时执行，跳过必须单独报告 |

普通业务数据库测试使用一次运行专属的 MySQL 实例，并为每个 Go 测试生成独立随机数据库和账号。常驻 ECS2 库用于受控服务验收，不承担建库、账号或权限管理测试。磁盘服务与 tmpfs 实例互相独立。

## 单一入口的职责

`scripts/test.sh` 是人类调用入口，`scripts/run_tests.py` 负责范围选择、隔离环境、子进程编排、结果汇总和退出状态。Node 测试直接由 `node --test` 执行，Go 测试以 JSON 流读取状态和耗时。Go 测试通过 `newTestDatabase` 与存储真实数据库行为，数据库账号、随机库和清理归测试助手管理。

入口按以下顺序工作。

1. 在非 dry-run 下先运行编排器回归。
2. `affected` 根据 Git 基线、暂存、未暂存和未跟踪文件确定范围。
3. 只要选中数据库测试，就创建并核验隔离 MySQL，或者核验显式选择的磁盘测试库。
4. 执行 Node 和 Go 用例并统计通过、失败、跳过与阶段耗时。
5. 检查非预期跳过、数据库用例是否实际启动、临时库和账号是否清理。
6. 任一检查失败时返回非零状态。

## 已完成的框架加固

- 为测试范围、归属声明和条件跳过增加 13 个 Python 回归用例。
- 每次实际运行测试命令时执行编排器回归，`affected --dry-run` 保持只输出选择结果。
- 修改测试编排器或 `test.sh` 时，`affected` 自动升级为全量 Node 与 Go 回归。
- 未分类的 `internal/modelcheck` 改动选择完整 modelcheck 包和临时 MySQL，避免数据库用例在 quick 环境里被跳过。
- 对 `scripts/` 下受影响的 Python 和 shell 文件执行解释器编译或 shell 语法检查。
- 将 Go 测试域、专项过滤器和允许的条件跳过项集中到 [`scripts/test_manifest.py`](../scripts/test_manifest.py)，选测编排器从同一份声明读取。
- 新增 `.github/workflows/ci.yml`，在 GitHub Actions 中并行运行快速检查和隔离 MySQL 全量回归，并上传 JSON 测试报告。
- 为条件跳过项增加 `benchmark`、`ecs2`、`external_service`、`external_cli` 和 `historical_binary` 类别，JSON 报告会记录 `skip_category`。

## 验证基线

2026-12-23 在改动框架之前运行 `./scripts/test.sh full --parallel 4`。Node 310 项通过。Go 814 项通过，11 项因 ECS2、真实 CLI、迁移版本、性能基准或在线价格等额外条件跳过。临时 MySQL 的数据库和账号清理复核通过，总用时约 188 秒。跳过项没有计入通过。

本轮新增的编排器测试有 13 项。修改完成后通过 `MODELCHECK_TEST_ALLOW_NON_TMPFS=1 ./scripts/test.sh full --parallel 4 --shuffle` 完成全量回归，编排器 13 项、Node 310 项和 Go 814 项通过，Go 有 11 项按外部条件跳过，数据库和账号清理复核通过，总用时约 153 秒。Python 编译、受影响 shell 语法和 `git diff --check` 检查通过。

## 后续设计方向

### 测试归属声明

测试域、路径模式、Go 包和专项过滤器已集中在 [`scripts/test_manifest.py`](../scripts/test_manifest.py)。路径与用例改名仍需同步这份声明，编排器回归会验证主要选择结果。公共入口、共享依赖或归属未知时继续扩大范围。

### 跳过项契约

现有 Go 测试通过环境变量决定是否跳过，框架对少数可选测试维护带类别的清单。报告把条件跳过标为性能基准、ECS2、外部服务、真实 CLI 或历史版本。数据库集成用例不得因缺配置而算作成功。

### 持续集成

GitHub Actions 仅在向 main 推送或向 main 发起、更新 PR 时运行。先执行 Security checks：验证[公共扫描与本地钩子](deployment.md#敏感信息检查)，检查传入提交范围、提交信息及当前文件；不加载本机私有规则。通过后并行执行快速检查和隔离 MySQL 全量回归。全量任务在 runner 上创建私有 mysqld，使用随机库、随机账号、Unix socket、`--skip-networking` 和前后资源清单复核。CI 通过 `MODELCHECK_TEST_ALLOW_NON_TMPFS=1` 允许私有实例使用 runner 的临时文件系统，这只放宽存储介质检查，不连接系统 MySQL、ECS2 或生产库。测试报告作为短期 artifact 保存。外部凭据与真实站点验收继续留在受控环境，不能作为普通 CI 写入任务。

### 测试成本与信号

全量回归目前约 3 分钟，已有每用例耗时及数据库准备、清理计时，可用报告识别慢测试。优化并行度前需先用 shuffle 和 race 检查隔离性，随后在相同环境多轮比较中位数。覆盖率可以辅助发现未覆盖逻辑，但不能代替边界条件、故障注入和持久化断言。

## 验收标准

- 所有日常测试经统一入口运行，实际结果与选测理由可追踪。
- 数据库用例只能连接身份核验通过的隔离实例，数据库和账号清理有前后清单复核。
- 任何非预期跳过、未执行数据库用例、子进程失败或清理失败都会导致失败状态。
- 修改范围规则时有针对性回归用例，未知范围采用保守策略。
- 快速测试、全量测试、磁盘测试和 ECS2 验收的能力差异清楚标示，不把跳过当作通过。
