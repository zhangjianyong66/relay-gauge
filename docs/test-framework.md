# 测试框架设计与运行模型

## 目标

测试框架要让开发者用一个稳定入口完成分层验证，测试数据与目标环境保持隔离，失败能给出可复核的场景与清理结果。测试范围可以随改动缩小，但无法证明安全的缩小必须退回到更完整的验证。

以下分层按[本机隔离测试迁移约定](test-environment.md#当前结论)说明。常用命令见[测试环境](test-environment.md)，数据库生命周期见[MySQL 集成测试](mysql-test-environment.md)。

## 当前分层

| 层级 | 覆盖内容 | 入口与环境 | 主要用途 |
| --- | --- | --- | --- |
| 编排器回归 | `affected` 选测、MySQL 选择和框架入口行为 | `scripts/test_run_tests.py`，Python 标准库 | 每次非 dry-run 测试命令运行前执行 |
| 快速自动化 | 前端、扩展 Node 用例和不依赖测试库的 Go 用例 | `./scripts/test.sh quick` | 快速反馈，允许 Go 测试缓存 |
| 改动范围 | 按文件选择 Node、Go 包或专项；浏览器相关改动追加整套 `accept` | `./scripts/test.sh affected` | 日常开发默认入口 |
| 数据库集成 | Go 集成用例，每个用例建立随机库和账号 | `full`、`billing`、`relay`、`route` | 验证真实 MySQL 行为和并发 |
| 全仓回归 | 全部 Node 与 Go 包，不含浏览器 | `./scripts/test.sh full` | 合并前或重要变更验收 |
| 磁盘语义 | 全仓回归及持久化行为 | `./scripts/test.sh disk`，强制私有磁盘临时实例 | 检查真实落盘语义 |
| 竞态 | relaygauge 包 Go Race Detector | `./scripts/test.sh race` | 并发逻辑回归 |
| 浏览器验收 | 临时工作台、正式扩展包、模拟接口与页面流程 | `./scripts/test.sh accept`；CI 的 `browser_accept` job | 独立运行完整浏览器套件 |
| 手动调试 | 输出临时地址、workspace 目录和密码文件路径 | `./scripts/test.sh serve` | 保持服务至 `Ctrl+C` 后清理 |
| 条件回归 | 真实本机 CLI、旧版迁移等 | 为 `full` 显式提供所需可执行文件 | 按条件执行，跳过单列 |

临时 MySQL 优先使用 tmpfs，不可用时自动选择私有磁盘临时目录。`disk` 只改变介质选择，绝不复用常驻服务。所有模型请求使用模拟上游。真实站点只允许独立授权的手动验收，不进入选测或 CI。

## 单一入口的职责

`scripts/test.sh` 是统一入口，`scripts/run_tests.py` 负责范围选择、隔离环境、子进程编排、结果汇总和退出状态。Node 测试由 `node --test` 执行，Go 测试以 JSON 流读取状态和耗时。Go 测试通过 `newTestDatabase` 管理随机库、账号和清理。

入口按以下顺序工作。

1. `affected` 根据 Git 基线、暂存、未暂存和未跟踪文件确定范围；`--dry-run` 打印选择后退出。
2. 运行编排器回归及选中的 Node 测试。常规回归环境不继承数据库连接、部署配置、代理或 `RELAYGAUGE_LIVE_PRICE_TEST`。
3. 按需创建并核验私有临时 MySQL，浏览器验收及手动调试另起本地模拟上游。
4. 执行选中的 Go 测试。`TestLocalWorkspaceMySQL` 在普通回归中只检查临时工作台与夹具；`accept` 或命中浏览器范围的 `affected` 由该用例启动整套浏览器验收，不因已选全仓回归而省略，也不按页面拆跑。
5. 检查非预期跳过、数据库用例是否实际启动、临时库和账号是否清理。
6. 任一检查失败时返回非零状态。

## 已完成的框架加固

- 编排器回归覆盖范围选择、归属声明、条件跳过、环境过滤、socket 对端身份和失败时的清理报告。
- 每次实际运行测试命令时执行编排器回归，`affected --dry-run` 保持只输出选择结果；CI 的 `quick` 与 `full` 入口同样执行它，不依赖日常调用次数或本地缓存。
- 以阶段耗时决定是否降频：2026-12-24 实测中编排器自测为 0.071 秒，`affected` 完整入口为 222.229 秒，约占 0.032%；单独连续五次执行分别为 0.06、0.07、0.07、0.06、0.06 秒。成本对日常反馈可忽略，因此保留每次非 dry-run 入口执行，不引入状态缓存或降低 CI 保障。新增回归测试锁定每次入口均执行一次自测。
- 修改测试编排器或 `test.sh` 时，`affected` 自动升级为全量 Node 与 Go 回归。
- 未分类的 `internal/relaygauge` 改动选择完整 relaygauge 包和临时 MySQL，避免数据库用例在 quick 环境里被跳过。
- 对 `scripts/` 下受影响的 Python 和 shell 文件执行解释器编译或 shell 语法检查。
- 将 Go 测试域、专项过滤器和允许的条件跳过项集中到 [`scripts/test_manifest.py`](../scripts/test_manifest.py)，选测编排器从同一份声明读取。
- 新增 `.github/workflows/ci.yml`，在 GitHub Actions 中并行运行快速检查和隔离 MySQL 全量回归，并上传 JSON 测试报告。
- JSON 报告通过 `skip_category` 区分条件跳过原因。`status` 表示整轮结果，`cleanup` 记录临时数据库清理情况；已运行的浏览器验收单列 `accept`。例如手动中断 `serve` 可同时得到 `status: interrupted` 和 `cleanup: pass`，不算验收通过。

## 验证基线

### 2026-12-24 阶段耗时基线

本机执行 `./scripts/test.sh full --parallel 4 --report <新 JSON 文件>`：端到端 191.975 秒，编排器自测 22 项、Node 314 项、Go 869 项通过。Go 有 11 项条件跳过：历史版本二进制 3 项、真实 CLI 5 项、性能基准 2 项、在线价格 1 项。MySQL 清理通过。该直接 `full` 基线作为对照记录；下面列出 Issue #281 最终 `affected` 验收数据。

| 阶段 | 耗时（秒） | 说明 |
| --- | ---: | --- |
| 编排器（`orchestrator`） | 191.975 | 编排执行的总墙钟跨度，包含下面各子阶段 |
| 编排器自测（`orchestrator_tests`） | 0.072 | 运行测试选择与安全逻辑回归 |
| Node（`node_tests`） | 0.732 | 314 项 |
| MySQL 启动（`mysql_startup`） | 3.572 | 初始化并启动本轮实例 |
| Go（`go_tests`） | 185.922 | 含 Go 子用例 |
| MySQL 清理（`mysql_cleanup`） | 1.582 | 资源回收阶段 |
| 临时 MySQL 生命周期（`mysql_lifecycle`） | 191.171 | 含启动、Go 和清理；与这些子阶段重叠 |
| 端到端（`end_to_end`） | 191.975 | 命令总时长，包含报告收尾 |

Issue #281 的最终实测：`./scripts/test.sh affected --parallel 4 --report <新 JSON 文件>` 因编排器改动自动升级为全量 Node 与 Go 回归，并追加 `accept`。端到端 222.229 秒，编排器自测 24 项、Node 315 项、Go 872 项通过，11 项按既有类别条件跳过；`accept` 通过，MySQL 实例、库和账号清理复核通过。此前直接 `full` 的本机实测为 190.032 秒；两者差异来自 `affected` 自动追加浏览器验收，不能直接作为编排器成本差异。

本机 tmpfs 无法初始化 mysqld，实际回退到私有磁盘实例；并行度为 4。每个阶段都记录 UTC 开始、结束、墙钟秒数和状态。父子阶段有意重叠，比较时不要把阶段秒数相加。JSON 还保留每个 Go 用例状态与耗时、跳过类别、MySQL 清理结果和既有建库/账号/存储计时。CI 的 `full` job 继续上传同一 JSON 格式的 artifact，可直接跨运行比较；artifact 保留 14 天。

本次 `affected` 选中全仓回归并通过整套浏览器验收。`affected` 与 `disk --shuffle` 的 Go 用例名、结果和跳过类别均与 `full` 一致；`race` 的 456 项通过、8 项跳过与 `full` 中的工作台包一致。三轮并发运行，临时实例各自清理通过。

`accept` 单独运行及两轮并行运行均通过，临时环境各自清理完成。`serve` 在 `Ctrl+C` 后记录为中断，清理通过，不计入自动验收。

### 迁移前记录

以下为本机验收迁移前的历史结果，旧环境变量和跳过项不作为当前运行要求。

2026-12-23 在改动框架之前运行 `./scripts/test.sh full --parallel 4`。Node 310 项通过。Go 814 项通过，11 项因 ECS2、真实 CLI、迁移版本、性能基准或在线价格等额外条件跳过。临时 MySQL 的数据库和账号清理复核通过，总用时约 188 秒。跳过项没有计入通过。

本轮新增的编排器测试有 13 项。修改完成后通过 `RELAYGAUGE_TEST_ALLOW_NON_TMPFS=1 ./scripts/test.sh full --parallel 4 --shuffle` 完成全量回归，编排器 13 项、Node 310 项和 Go 814 项通过，Go 有 11 项按外部条件跳过，数据库和账号清理复核通过，总用时约 153 秒。Python 编译、受影响 shell 语法和 `git diff --check` 检查通过。

## 后续设计方向

### 测试归属声明

Go 测试域、包和专项过滤器集中在 [`scripts/test_manifest.py`](../scripts/test_manifest.py)。浏览器选测由 [`affected_selection`](../scripts/run_tests.py) 单独判断，覆盖页面、扩展、工作台公共入口、验收脚本、首页夹具、模拟上游和线路探测等改动。`affected` 扩大到全仓范围时也追加整套 `accept`，直接运行 `full` 则不追加。路径与用例改名时同步核对两处规则和编排器回归。

### 跳过项契约

现有 Go 测试通过环境变量决定是否跳过，框架对少数可选测试维护带类别的清单。性能基准、外部服务、真实 CLI 和历史版本等跳过项分开报告。数据库集成用例不得因缺配置而算作成功。[真实 CLI](codex-cli.md#开发复验)通过 `RELAYGAUGE_TEST_CODEX` 指定本机程序运行 `full`；[在线价格](test-environment.md#外部访问边界)只能单独运行指定的 Go 用例。

### 持续集成

GitHub Actions 仅在向 main 推送或向 main 发起、更新 PR 时运行。PR 先检查分支是否包含事件中的最新 main 基线；过期时仍运行 Security checks，但跳过 `quick`、`full` 与 `browser_accept`，提示更新分支，更新产生的 `synchronize` 事件再运行完整检查。push 不需要该门禁，直接并行执行三套检查。Security checks 验证[公共扫描与本地钩子](deployment.md#敏感信息检查)，检查传入提交范围、提交信息及当前文件；不加载本机私有规则。所有 push 与 pull_request 触发的 CI job 结束后，若仓库 Actions secret `FEISHU_WEBHOOK_URL` 已配置，则向飞书自定义机器人发送分支新鲜度、各 job 结果和运行链接；过期 PR 标为等待更新，不误报为测试失败。来自 fork 的 PR 不会获得仓库 secret，因此跳过飞书通知；通知发送失败不改变 CI 结果。`full` 和 `browser_accept` 在 runner 上创建各自的私有 mysqld，使用随机库、随机账号、Unix socket、`--skip-networking` 和前后资源清单复核。`browser_accept` 另建 Python 虚拟环境，安装固定版本的 Playwright 和 Chromium，然后运行完整 `accept`；工作台页面、正式扩展包、模拟分组读取与限流、站点共享出口及配置持久化均由该 job 覆盖。两个全量任务的 JSON 报告作为短期 artifact 保存；浏览器报告必须生成，否则 job 失败。CI 不访问真实站点、在线价格或真实模型，Chromium 的外部域名请求会被验收脚本阻断。

### 测试成本与信号

全量回归目前约 3 分钟，已有每用例耗时及数据库准备、清理计时，可用报告识别慢测试。优化并行度前需先用 shuffle 和 race 检查隔离性，随后在相同环境多轮比较中位数。覆盖率可以辅助发现未覆盖逻辑，但不能代替边界条件、故障注入和持久化断言。

**当前本机开发流程约定**：普通需求默认运行 `affected`；若选测通过且覆盖改动风险，本机无需重复运行 `full`，分支包含最新 main 基线时，PR CI 负责完整 Node、Go 和 MySQL 回归。测试编排或测试基础设施改动、跨领域大改、数据库或并发核心逻辑，以及无法确认选测范围覆盖风险时，本机追加 `full`。CI 失败时按失败项本机复现；PR 分支过期导致完整 job 跳过时，须更新分支并等待完整检查通过。浏览器验收继续独立于 `full`，浏览器相关的 `affected` 仍追加 `accept`，CI 保留浏览器验收。该约定不削减测试覆盖；阶段耗时、测试矩阵和编排器自测优化仍按证据推进，不凭猜测删除测试。对应工单：[阶段耗时基线](https://github.com/zhangjianyong66/relay-gauge/issues/279)、[测试矩阵审计](https://github.com/zhangjianyong66/relay-gauge/issues/280)、[编排器自测策略](https://github.com/zhangjianyong66/relay-gauge/issues/281)、[全量流程提速](https://github.com/zhangjianyong66/relay-gauge/issues/282)。

## 验收标准

- 所有日常测试经统一入口运行，实际结果与选测理由可追踪。
- 数据库用例只能连接身份核验通过的隔离实例，数据库和账号清理有前后清单复核。
- 任何非预期跳过、未执行数据库用例、子进程失败或清理失败都会导致失败状态。
- 修改范围规则时有针对性回归用例，未知范围采用保守策略。
- 快速测试、全量测试、磁盘测试和浏览器验收的能力差异清楚标示，不把跳过或手动启动服务当作通过。
