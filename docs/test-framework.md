# 测试框架设计与运行模型

## 目标

测试框架要让开发者用一个稳定入口完成分层验证，测试数据与目标环境保持隔离，失败能给出可复核的场景与清理结果。测试范围可以随改动缩小，但无法证明安全的缩小必须退回到更完整的验证。

以下分层按[本机隔离测试迁移约定](test-environment.md#当前结论)说明。常用命令见[测试环境](test-environment.md)，数据库生命周期见[MySQL 集成测试](mysql-test-environment.md)。

## 测试矩阵与覆盖审计

本表区分每个入口的必要覆盖、按条件纳入的覆盖和与其他入口的重叠。测试入口相似不代表可以互相替代：应按风险选入口，而不是把所有命令串行跑一遍。

| 入口 | 必要覆盖与主要风险 | MySQL / 浏览器 / 外部条件 | 与其他入口重叠及适用边界 |
| --- | --- | --- | --- |
| `quick` | 编排器安全/选测自测、全部 Node 用例、全部 Go 包的快速测试；用于尽早发现语法、单元逻辑和常规回归 | 不启动 MySQL；不启动浏览器；Go 测试允许缓存，未配置的 DB/外部条件用例会跳过 | Node 与普通 Go 测试和 `full` 重叠，但不覆盖真实 MySQL 集成，不可代替 `full`；不属于推荐日常主入口，适合需要快速全局反馈时补跑 |
| `affected` | 每次先跑编排器自测，再按改动路径选 Node、Go 包或专项；脚本改动还做解释器/语法检查；未知 `internal/relaygauge` 改动保守扩为该包全测 | 仅当所选用例需要时创建隔离 MySQL；命中浏览器相关路径时追加整套 `accept`；不继承 `full` 专用的真实 CLI、历史二进制等变量；不访问真实站点或模型 | 与 `quick` / `full` 可能重叠，但范围由本次变更决定，属于日常本机默认入口；改测试编排器、`test.sh`、清单时自动升级到全仓 Node/Go 回归 |
| `full` | 全部 Node 和全部 Go 包；保持全量数据库集成、迁移和跨包边界测试，用于合并前高风险确认 | 每轮独占私有临时 MySQL；不含浏览器；历史二进制、真实 CLI、基准和在线价格等有明确条件的测试按类别跳过，在线价格不得由常规回归触发 | 包含 `quick` 的 Node 和普通 Go 覆盖，并增加 MySQL/全包边界；此重复是必要的覆盖扩展。它不替代独立的浏览器验收 |
| `disk` | 与 `full` 相同的全量 Node/Go 回归，验证磁盘临时 MySQL 上的持久化语义并可作介质对照 | 独占私有磁盘临时 MySQL；不含浏览器；条件跳过与 `full` 相同 | 测试集合与 `full` 重复，变化的是存储介质。只在需验证落盘或做可比介质测量时运行，不作为每次合并前的额外必跑项 |
| `race` | `internal/relaygauge` 整包 Go 测试启用 Race Detector，针对并发访问和竞态 | 独占临时 MySQL（优先 tmpfs，必要时回退私有磁盘）；不启动浏览器；外部条件仍按类别跳过 | 与 `full` 中的 relaygauge 用例重叠，但 Race Detector 提供不同信号；不能替代其他 Go 包、Node、浏览器或完整 `full` |
| `accept` | 独立运行完整浏览器验收：临时工作台、正式扩展包、模拟接口、页面/导入/分组/限流/共享出口及持久化流程 | 需要 Playwright/Chromium 和独占临时 MySQL；真实官网由本地模拟响应，不访问真实站点、在线价格或模型 | 与 `affected` 的浏览器范围以及 CI `browser_accept` 有意重复；它是浏览器核心验收边界，不能因 `full` 通过而删除或拆成只跑 Node |
| `serve` | 启动隔离临时工作台供人手动检查和调试，不构成自动用例通过 | 独占临时 MySQL及本地模拟上游；需人工浏览器操作；不授权外网/真实站点访问 | 是调试入口而非测试套件，不能替代 `accept`；必须按 `Ctrl+C` 正常结束并确认清理 |

### 不应削减的边界覆盖

- **隔离与清理**：数据库测试必须只连接本轮通过身份核验的 Unix socket 实例；每个集成用例使用随机库和账号；启动/结束核对实例、库和账号清单。未启动数据库用例、非预期跳过、失败或清理异常都不能报通过。
- **选测保守性**：`affected` 对未知 `internal/relaygauge` 文件必须回退到带 MySQL 的整包测试；测试编排器、统一入口和 manifest 改动必须触发全仓 Node/Go 回归。路径归属、环境过滤和条件跳过类别需要框架回归守住。
- **并发信号**：`race` 保留为独立风险检查；不得以常规 `full` 覆盖了相同用例为由删除 Race Detector 验证。
- **浏览器核心验收**：`accept` 保持完整套件和独立 CI job；浏览器相关的 `affected` 必须追加它。页面与扩展 Node 测试不能替代正式包导入、接口故障注入、限流和浏览器持久化场景。
- **外部条件**：历史二进制、真实 CLI、基准等条件跳过必须分类并与通过数区分。模型请求使用模拟上游；真实站点和在线价格不进入日常回归或 CI，后者仅能按独立授权流程执行。

### 推荐执行分工

- **日常本机**：默认 `./scripts/test.sh affected`。选测通过且覆盖了改动风险时不重复跑 `full`；浏览器改动由该入口自动追加 `accept`。要先确认选择理由可运行 `affected --dry-run`，它只显示范围，不算测试通过。
- **合并前本机**：一般需求由完整 CI 负责全量覆盖；需要本机合并前确认时运行 `full`，若改动涉及浏览器再运行 `accept`（或已由浏览器范围的 `affected` 完整执行）。测试基础设施/编排器、跨领域重大改动、数据库或并发核心逻辑，以及选测风险不明时，本机追加 `full`；落盘风险再选 `disk`，并发风险再选 `race`，不是默认把所有矩阵入口叠加。
- **CI**：PR 包含最新 main 基线后并行运行 `quick`、`full` 和 `browser_accept`，另有独立安全检查。`quick` 与 `full` 的 Node/普通 Go 用例重叠，但保留为较早给出快速结果的独立 job；`full` 保证全 Node/Go 与隔离 MySQL，`browser_accept` 保证浏览器关键路径；过期 PR 上完整测试 job 被跳过不视为通过，更新基线后须等待重跑。

临时 MySQL 优先使用 tmpfs，不可用时自动选择本轮私有磁盘临时目录；`disk` 强制私有磁盘。所有模型请求使用模拟上游。真实站点只允许独立授权的手动验收，不进入选测或 CI。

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

本机执行 `./scripts/test.sh full --parallel 4 --report <新 JSON 文件>`：端到端 191.975 秒，编排器自测 22 项、Node 314 项、Go 869 项通过。Go 有 11 项条件跳过：历史版本二进制 3 项、真实 CLI 5 项、性能基准 2 项、在线价格 1 项。MySQL 清理通过。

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

GitHub Actions 只在目标为 `main` 的 Pull Request 上运行。PR 先检查分支是否包含最新 `main` 基线；过期时仍运行 `Security checks`，但跳过 `quick`、`full` 与 `browser_accept`，提示更新分支，更新产生的 `synchronize` 事件再运行完整检查。合并后的 `main` push 不再重复启动这套 CI，因为合并前的 PR 检查已经作为 `main` 的合并门禁完成。`Security checks` 验证[公共扫描与本地钩子](deployment.md#敏感信息检查)，检查传入提交范围、提交信息及当前文件；不加载本机私有规则。每次 Pull Request 的 CI job 结束后，若仓库 Actions secret `FEISHU_WEBHOOK_URL` 已配置，则向飞书自定义机器人发送分支新鲜度、各 job 结果和运行链接；过期 PR 标为等待更新，不误报为测试失败。来自 fork 的 PR 不会获得仓库 secret，因此跳过飞书通知；通知发送失败不改变 CI 结果。`Security checks`、`Quick checks`、`Full suite with isolated MySQL`、`Browser acceptance with isolated MySQL` 和 `PR source branch is reg` 都是 `main` 的必需检查。`full` 和 `browser_accept` 在 runner 上创建各自的私有 mysqld，使用随机库、随机账号、Unix socket、`--skip-networking` 和前后资源清单复核。`browser_accept` 另建 Python 虚拟环境，安装固定版本的 Playwright 和 Chromium，然后运行完整 `accept`；工作台页面、正式扩展包、模拟分组读取与限流、站点共享出口及配置持久化均由该 job 覆盖。两个全量任务的 JSON 报告作为短期 artifact 保存；浏览器报告必须生成，否则 job 失败。CI 不访问真实站点、在线价格或真实模型，Chromium 的外部域名请求会被验收脚本阻断。

### 测试成本与信号

全量回归目前约 3 分钟，已有每用例耗时及数据库准备、清理计时，可用报告识别慢测试。优化并行度前需先用 shuffle 和 race 检查隔离性，随后在相同环境多轮比较中位数。覆盖率可以辅助发现未覆盖逻辑，但不能代替边界条件、故障注入和持久化断言。

测试矩阵审计结论已落实在上文“测试矩阵与覆盖审计”。后续如要减少重复或调整入口执行频率，应结合阶段耗时并先执行[编排器自测策略](https://github.com/zhangjianyong66/relay-gauge/issues/281)和[全量流程提速](https://github.com/zhangjianyong66/relay-gauge/issues/282)的验收要求；不得用覆盖范围相似作为删减隔离、并发或浏览器关键边界的唯一依据。

## 验收标准

- 所有日常测试经统一入口运行，实际结果与选测理由可追踪。
- 数据库用例只能连接身份核验通过的隔离实例，数据库和账号清理有前后清单复核。
- 任何非预期跳过、未执行数据库用例、子进程失败或清理失败都会导致失败状态。
- 修改范围规则时有针对性回归用例，未知范围采用保守策略。
- 快速测试、全量测试、磁盘测试和浏览器验收的能力差异清楚标示，不把跳过或手动启动服务当作通过。
