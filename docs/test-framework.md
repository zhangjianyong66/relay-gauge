# 测试框架设计与运行模型

## 目标

测试框架要让开发者用一个稳定入口完成分层验证，测试数据与目标环境保持隔离，失败能给出可复核的场景与清理结果。测试范围可以随改动缩小，但无法证明安全的缩小必须退回到更完整的验证。

以下分层按[本机隔离测试迁移约定](test-environment.md#当前结论)说明。常用命令见[测试环境](test-environment.md)，数据库生命周期见[MySQL 集成测试](mysql-test-environment.md)。

## 测试矩阵与覆盖审计

本表区分每个入口的必要覆盖、按条件纳入的覆盖和与其他入口的重叠。测试入口相似不代表可以互相替代：应按风险选入口，而不是把所有命令串行跑一遍。

| 入口 | 必要覆盖与主要风险 | MySQL / 浏览器 / 外部条件 | 与其他入口重叠及适用边界 |
| --- | --- | --- | --- |
| `db-traffic` | [数据库流量基线](db-traffic.md)，独占实例核对应用收发、语句计数、工作量与排空 | 临时 MySQL、双节点 Go handler 与模拟上游，不启动浏览器 | 计量校准随 `full` 执行；长窗配对独立运行，不用功能回归推算降幅 |
| `mysql-repeat` | [单用例隔离诊断](mysql-test-environment.md#单用例隔离诊断)，只选一个顶层测试 | 同一批独占临时 MySQL，一次编译，每轮独立进程、随机库和账号 | 非重型，仅诊断；不用重复运行数百次作为普通回归门槛 |
| `cli-smoke` | [真实 CLI 窄测](codex-cli.md#开发复验)，核对离线开关、模拟请求和后代回收 | 不启动 MySQL 或浏览器；要求显式指定已审核的客户端 | 非重型，仅诊断；不替代 `full` 的完整 CLI 用例 |
| `quick` | 编排器安全/选测自测、全部 Node 用例、全部 Go 包的快速测试；用于尽早发现语法、单元逻辑和常规回归 | 不启动 MySQL；不启动浏览器；Go 测试允许缓存，未配置的 DB/外部条件用例会跳过 | Node 与普通 Go 测试和 `full` 重叠，但不覆盖真实 MySQL 集成，不可代替 `full`；不属于推荐日常主入口，适合需要快速全局反馈时补跑 |
| `affected` | 先跑编排器自测；按依赖选测 Python 专项，检查改动脚本语法；优先按同名 Node/Go 测试文件精确选测，无同名测试时回退到既有领域专项或整包 | 仅当所选用例需要时创建隔离 MySQL；命中浏览器相关路径时追加整套 `accept`；不继承 `full` 专用的真实 CLI、历史二进制等变量；不访问真实站点或模型 | 日常本机默认入口；改测试编排器、`test.sh`、清单时自动升级到全仓 Node/Go 回归、浏览器验收和全部 Python 专项 |
| `delivery` | 编排器自测和全部 Python 交付保障专项 | 不需要 MySQL 或浏览器；[工具要求与报告](test-environment.md#python-交付保障专项) | CI 的 `Security checks` 使用；`quick`、`full`、`accept` 不重复跑这些专项 |
| `full` | 全部 Node 和全部 Go 包；保持全量数据库集成、迁移和跨包边界测试，用于合并前高风险确认 | 每轮独占私有临时 MySQL；不含浏览器；历史二进制、真实 CLI、基准和在线价格等有明确条件的测试按类别跳过，在线价格不得由常规回归触发 | 包含 `quick` 的 Node 和普通 Go 覆盖，并增加 MySQL/全包边界；此重复是必要的覆盖扩展。它不替代独立的浏览器验收 |
| `disk` | 与 `full` 相同的全量 Node/Go 回归，验证磁盘临时 MySQL 上的持久化语义并可作介质对照 | 独占私有磁盘临时 MySQL；不含浏览器；条件跳过与 `full` 相同 | 测试集合与 `full` 重复，变化的是存储介质。只在需验证落盘或做可比介质测量时运行，不作为每次合并前的额外必跑项 |
| `race` | `internal/relaygauge` 整包 Go 测试启用 Race Detector，另挂载[页面回放](db-traffic.md#页面专项)夹具的回归用例 | 独占临时 MySQL（优先 tmpfs，必要时回退私有磁盘）；不启动浏览器；页面采样入口按基准跳过 | 与 `full` 中的 relaygauge 用例重叠，但 Race Detector 提供不同信号；不能替代其他 Go 包、Node、浏览器或完整 `full` |
| `accept` | 独立运行完整浏览器验收：临时工作台、正式扩展包、模拟接口、页面/导入/分组/限流/共享出口及持久化流程 | 需要 Playwright/Chromium 和独占临时 MySQL；真实官网由本地模拟响应，不访问真实站点、在线价格或模型 | 与 `affected` 的浏览器范围以及 CI `browser_accept` 有意重复；它是浏览器核心验收边界，不能因 `full` 通过而删除或拆成只跑 Node |
| `serve` | 启动隔离临时工作台供人手动检查和调试，不构成自动用例通过 | 独占临时 MySQL及本地模拟上游；需人工浏览器操作；不授权外网/真实站点访问 | 是调试入口而非测试套件，不能替代 `accept`；必须按 `Ctrl+C` 正常结束并确认清理 |

### 不应削减的边界覆盖

- **隔离与清理**：数据库测试必须只连接本轮通过身份核验的 Unix socket 实例；每个集成用例使用随机库和账号；启动/结束核对实例、库和账号清单。未启动数据库用例、非预期跳过、失败或清理异常都不能报通过。
- **选测保守性**：`affected` 对无法同名映射、也无法归入既有领域的未知 `internal/relaygauge` 文件，必须回退到带 MySQL 的整包测试；测试编排器、统一入口和 manifest 改动必须触发全仓 Node/Go 回归。路径归属、环境过滤和条件跳过类别需要框架回归守住。
- **精确选测边界**：`affected` 对源码优先使用同名测试文件；Go 仅运行该文件声明的顶层 `Test*`，Node 仅运行同名 `.test.cjs`。没有唯一同名测试时回退到既有领域专项；不能归属的 `internal/relaygauge` 改动仍运行带临时 MySQL 的整包测试。选中 Go 文件仍按测试域要求隔离 MySQL。
- **并发信号**：`race` 保留为独立风险检查；不得以常规 `full` 覆盖了相同用例为由删除 Race Detector 验证。
- **浏览器核心验收**：`accept` 保持完整套件和独立 CI job；浏览器相关的 `affected` 必须追加它。页面与扩展 Node 测试不能替代正式包导入、接口故障注入、限流和浏览器持久化场景。
- **外部条件**：历史二进制、真实 CLI、基准等条件跳过必须分类并与通过数区分。模型请求使用模拟上游；真实站点和在线价格不进入日常回归或 CI，后者仅能按独立授权流程执行。

### 推荐执行分工

- **日常本机**：默认 `./scripts/test.sh affected`。选测通过且覆盖了改动风险时不重复跑 `full`；浏览器改动由该入口自动追加 `accept`。要先确认选择理由可运行 `affected --dry-run`，它只显示范围，不算测试通过。
- **合并前本机**：一般需求由完整 CI 负责全量覆盖；需要本机合并前确认时运行 `full`，若改动涉及浏览器再运行 `accept`（或已由浏览器范围的 `affected` 完整执行）。测试基础设施/编排器、跨领域重大改动、数据库或并发核心逻辑，以及选测风险不明时，本机追加 `full`；落盘风险再选 `disk`，并发风险再选 `race`，不是默认把所有矩阵入口叠加。
- **CI**：推送到 `reg` 后，安全检查通过即并行运行 `quick`、`full` 和 `browser_accept`。`quick` 与 `full` 的 Node/普通 Go 用例重叠，但保留为较早给出快速结果的独立 job；`full` 保证全 Node/Go 与隔离 MySQL，`browser_accept` 保证浏览器关键路径。合并条件见[持续集成](#持续集成)。

临时 MySQL 优先使用 tmpfs，不可用时自动选择本轮私有磁盘临时目录；`disk` 强制私有磁盘。所有模型请求使用模拟上游。真实站点只允许独立授权的手动验收，不进入选测或 CI。

## 单一入口的职责

`scripts/test.sh` 是统一入口，`scripts/run_tests.py` 负责范围选择、隔离环境、子进程编排、结果汇总和退出状态。Node 测试由 `node --test` 执行，Go 测试以 JSON 流读取状态和耗时。Go 测试通过 `newTestDatabase` 管理随机库、账号和清理。

入口按以下顺序工作。

1. `affected` 根据 Git 基线、暂存、未暂存和未跟踪文件确定范围；`--dry-run` 打印目标文件、Go 用例筛选器及回退理由后退出。按实际计划[协调重型回归](test-environment.md#重型回归协调)，取得名额后复核版本和选测。
2. 按选中内容[预检依赖](test-environment.md#环境预检)。失败或指定 `--preflight` 时止于此。否则运行编排器回归，再按范围检查脚本语法、执行 Python 专项和 Node 测试。常规回归环境（包括脚本语法和 Gitleaks 版本检查）不继承数据库连接、部署配置、代理或 `RELAYGAUGE_LIVE_PRICE_TEST`。
3. 按需创建并核验私有临时 MySQL。`full`、`disk` 和全仓 `affected` 先执行[真实实例故障回归](mysql-test-environment.md#真实实例故障回归)，阶段名为 `mysql_fault_tests`；`quick` 不启动真实实例。浏览器验收及手动调试另起本地模拟上游。
4. 执行选中的 Go 测试。`TestLocalWorkspaceMySQL` 在普通回归中只检查临时工作台与夹具；`accept` 或命中浏览器范围的 `affected` 由该用例启动整套浏览器验收，不因已选全仓回归而省略，也不按页面拆跑。
5. 检查非预期跳过、数据库用例是否实际启动、临时库和账号是否清理。
6. 任一检查失败时返回非零状态。

`mysql-repeat` 是独立诊断分支：共用预检、版本观察、MySQL 看护、编译命令、Go 事件解析和报告定稿；预检后直接进入 `go_build`，不重复运行编排器回归。`scripts/mysql_repeat.py` 和 `scripts/test_mysql_repeat.py` 都属于 `FULL_RUNNER_PATHS`，后者由编排器自测通过临时仓库和合成进程验证命令、逐轮证据、退出状态、超时与清理，不连接真实数据库。诊断不占重型名额（`coordination.status` 为 `not_required`），不接受 `--wait-seconds` 或 `--parallel-verification`。诊断报告的 `evidence.valid` 恒为假，不能用 `verify-report` 升格为正式验收。

编排器必需自测包括[失败断言定位](mysql-test-environment.md#单用例隔离诊断)和[限时等待进度](test-environment.md#重型回归协调)：前者核对子用例归属、首个匹配位置和脱敏回退，后者以受控时钟和关联工作树核对周期提示、持有者切换与原始等待预算。

### 跨工作树协调与专项证据

`scripts/test_manifest.py` 的 `heavy_run` 同时供调度和正式核验使用。`scripts/runner_coordination.py` 在 Git 公共目录使用 `relaygauge-heavy.slot` 的 POSIX 进程锁（普通独占、并行验证共享），不传给预检子进程。`relaygauge-heavy` 目录锁只串行化登记；每轮另锁 `<运行编号>.lock` 描述，区分活跃和遗留记录。只清除本轮可确认归属的描述。已解锁的旧描述触发警告，不证明资源已清理。显式等待用单调时钟计时，轮询提交；获准后复核版本、改动文件状态、基线和选测，执行环境只在获准后探测。不能保证捕捉两次检查之间已恢复的瞬时变化。

报告的 `coordination.status` 区分 `not_required`、`acquired`、`busy`、`timeout`、`changed`、`interrupted`（等待中断）和 `error`。`wait_seconds` 是协调耗时；`previous_cleanup_unverified` 是前轮清理警告，与本轮 `cleanup` 分开。`parallel_verification` 标记隔离验证，不是 Go 并行度。正式核验要求与复算范围一致的正常协调证据，缺失不放行。

**#375 专项**：`python3 -B scripts/test_run_tests.py CoordinationTests` 经统一入口在临时 Git 仓库创建五个真实关联工作树，以受控进程和合成工具验证。五轮混合 `full`、`disk` 竞争，仅一轮进入负载，另四轮在预检前拒绝。另测跨模式冲突、局部 MySQL 和独立仓库放行、等待超时与中断、同树换提交、改动与依赖变化；模拟实例停机期间仍拒绝其他重型任务，中断返回 130，目录已清除，后续两轮各自执行。强杀后下一轮能进入且警告，原子进程由测试方回收；异常锁、丢失描述均拒绝，遗留描述不致死锁。两轮显式并行验证单独运行，与普通任务互斥。协调器及独立自测均属 `FULL_RUNNER_PATHS`，编排器校验必需用例。以上不代表真实重型回归、MySQL 或浏览器验收通过。

### 正式证据契约

[运行和核验命令](test-environment.md#正式验收与只读核验)。`scripts/runner_evidence.py` 同时用于正式运行定稿和独立核验，自身改动属于 `FULL_RUNNER_PATHS`。JSON 保留原有字段及 CI 的开发模式，增加以下信息：

- `format_version: 1`、`run_id`、UTC 起止时间、`formal`、`mode`、`parallel`、`shuffle`、`shuffle_seeds`（按 Go 包）、`host_os`、`python_version`、`optional_inputs`（仅已启用的选项名称）及 `preflight` 的实际依赖版本。未选 MySQL 不传入或声明数据库选项。插值和排名写入开关仅值为 `1` 时启用；`ranking_rows` 单列合法规模整数（1000–1000000），不记录任意输入值。`commit` 和 `tree` 为完整对象 ID，`base` 是解析后的 affected 比较提交，`baseline` 是跨版本流量对照提交；不适用时为 `null`。
- `worktree` 为初始状态。`checkpoints` 在选测前、取得执行权后、预检和各主要阶段、测试和清理结束及定稿前记录版本、状态与策略。开发为 `observe`，正式为 `enforce`。检查点之间短暂变化又恢复的情况不保证检出。`status` 是运行结果，`evidence.valid` 和 `evidence.reasons` 单列正式证据有效性和失效原因。开发结果不能事后升级。
- `selection` 保留 affected 路径、理由和精确范围或 delivery 专项清单；`planned_stages` 给出阶段顺序，`stages` 记实际结果、边界和耗时，`not_run` 列出中途失败未启动的计划及原因。核验从原提交与基线的差异、原树中的同名文件和当前清单重新推导选测；不认可缺项、重复、额外阶段或仅有顶层通过状态。规则或源码布局改变导致不能重建旧计划时，不自动放行。
- `orchestrator_passed`、`checked_scripts`、`python_counts`、`node_files` 区分自测、语法检查和实际运行。Node 逐文件执行，`node_results` 记录退出码、非文件占位的 TAP 成功记录数及各项计数；每份文件须非空、无跳过且全部成功，逐文件合计须匹配 `node_counts`。不保存原始 TAP。
- 正式 Go 禁用结果缓存；按原提交中项目约定的 `func Test…(` 顶层声明、包与过滤器核对 `go_started`、`go_packages`、`go_exit`、`go_parallel` 和 `tests`。开发和正式模式均检查异常跳过；按启用条件双向核对 CLI、历史程序、排名、流量窗口及在线价格用例。`quick_mysql` 仅限快速模式中有隔离库缺失提示的数据库测试（`MySQL` 后缀或清单列明，含子项）。正式数据库回归必须核对[实例和清理证据](mysql-test-environment.md)。
- `process_cleanup` 单独记录本轮子进程与后代的回收结果，不能由数据库的 `cleanup` 代替。已退出待收割的后代正常收割；发现活残留时即使已成功回收，本轮仍失败。正式核验要求 `process_cleanup` 为 `pass` 且执行阶段成功。启用[真实 CLI 夹具](codex-cli.md#开发复验)时同样适用，不能仅凭 `go_exit` 为零判定通过。
- `browser.selected`、`browser.status`、`browser.scenarios` 区分未选、选中未执行、失败和成功。命中时除 Chromium 预检外，还核对 `accept`、工作台 Go 用例、工作台与路线两个实际完成信号及其 Chromium、Playwright 版本。`full` 本身不证明浏览器通过。

用合并后的目标提交核验时自动比较文件树。原提交且其他条件一致才直接对应。不同提交同树仍返回 `1`，只证明受版本管理的内容相同；另核对历史、基线、配置和依赖后可作补充依据，不因产生合并提交就一律重跑。树不同不能证明目标版本通过。核验不会改写归属、自动复用或代替合并提交的 CI。普通 JSON 不是签名，不能证明报告未被人为重写。

### 预检结果

[`scripts/runner_preflight.py`](../scripts/runner_preflight.py) 与执行器共用选测和过滤后的环境。该模块属于测试编排器，改动触发全仓回归、浏览器和所有交付专项；`requirements.txt` 变更触发浏览器验收。各项在独立子进程中限时探测（普通项 5 秒、Chromium 15 秒），收割后代进程，失败不回显工具原文。重试不读取上次结果。

`--report` 的 `stages` 包含 `preflight` 阶段，顶层 `preflight` 以探测项为键，记录 `status`、`reason`、`hint`、`duration_seconds` 及适用的版本等信息。未选中的依赖不出现。`preflight_only` 标识独立预检；成功时退出码 0、顶层 `status: preflight_only`，不生成 `orchestrator_passed`；失败时 `status: fail`。`cleanup: not_started` 表示未启动数据库，`preflight.chromium.cleanup` 仅描述探测清理，不能替代实际验收的 `accept`。

**#373 专项实测**：固定 Linux 环境（Python 3.14.4、Git 2.53.0、Node 24.23.0、Go 1.26.4、MySQL 8.4.13、Playwright 1.66.1、Chromium 161.0.8219.4），不指定可选程序，依次执行 `./scripts/test.sh <模式> --preflight --report <新文件>` 各 5 次。外层单调时钟计量从启动到退出，含报告写入。每轮仅有编排器和预检阶段，数据库未启动，临时目录复查无残留。下表目标仅用于对照，不是运行时超时限制。

| 模式 | 中位秒 | 最慢秒 | 目标秒 |
| --- | ---: | ---: | ---: |
| `quick` 普通工具 | 0.493 | 0.526 | ≤3 |
| `full` 含 MySQL 静态检查 | 0.694 | 0.924 | ≤5 |
| `accept` 含真实 Chromium 启动 | 2.074 | 2.306 | ≤10 |

编排器自测以临时仓库和替身验证多项缺失、错误版本、配置组合、浏览器可导入但启动失败、超时后脱离会话的子进程回收和中断清理。以上专项不是 `affected`、`full` 或 `accept` 的实际执行凭证。

## 已完成的框架加固

- 编排器回归覆盖范围选择、归属声明、条件跳过、环境过滤、socket 对端身份和失败时的清理报告。
- 常规测试执行编排器回归，独立诊断 `mysql-repeat`、`cli-smoke` 不执行；`affected --dry-run` 保持只输出选择结果。CI 的 `quick` 与 `full` 同样执行编排器回归，不依赖日常调用次数或本地缓存。
- 2026-12-24 的历史样本中编排器自测为 0.071 秒，`affected` 完整入口为 222.229 秒，约占 0.032%；单独连续五次执行分别为 0.06、0.07、0.07、0.06、0.06 秒。此样本早于进程故障与预检回归，不能推算当前开销。实际执行通过预检后仍运行一次自测，不引入状态缓存或降低 CI 保障。
- 修改测试编排器或 `test.sh` 时，`affected` 自动升级为全量 Node 与 Go 回归。
- 普通源码改动优先映射到同名测试文件；Go 测试文件中没有顶层测试或没有同名文件时回退到原领域规则，不因猜测关联关系而缩小范围。
- 未分类的 `internal/relaygauge` 改动选择完整 relaygauge 包和临时 MySQL，避免数据库用例在 quick 环境里被跳过。
- 对 `scripts/` 下受影响的 Python 和 shell 文件执行解释器编译或 shell 语法检查。
- 将 Go 测试域、专项过滤器和允许的条件跳过项集中到 [`scripts/test_manifest.py`](../scripts/test_manifest.py)，选测编排器从同一份声明读取。
- 新增 `.github/workflows/ci.yml`，在 GitHub Actions 中并行运行快速检查和隔离 MySQL 全量回归，并上传 JSON 测试报告。
- JSON 报告通过 `skip_category` 区分条件跳过原因。`status` 表示整轮结果，`cleanup` 记录临时数据库清理情况；已运行的浏览器验收单列 `accept`。例如手动中断 `serve` 可同时得到 `status: interrupted` 和 `cleanup: pass`，不算验收通过。

数据库报告还记录[环境一致性](mysql-test-environment.md#环境一致性)字段 `mysql_environment`；真实故障注入子进程异常退出时，按[故障阶段和错误码](mysql-test-environment.md#真实实例故障回归)核对 `mysql_fault_failure`，不把重跑成功当作原轮次通过。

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

### 2026-12-24 Issue #282 并行度优化验收

`full` 基线中 Go 阶段占端到端耗时约 97%。工作台构建已复用，`CREATE TABLE` 累计计时包含并行重叠，不能直接当成墙钟耗时。因此只提高 Go 并行测试上限，不合并数据库或删减用例。统一入口默认 `--parallel 8`，可显式指定 1、2、4、8；CI 的 `full` 仍显式指定 4。

在同一主机、同一工作区（基线 `e381df0`）逐轮执行 `full`，每轮使用独占的私有磁盘临时 MySQL。单位为秒，各组分别取三轮中位数。

| 组别 | Go 并行度 | 三轮端到端耗时 | 端到端中位数 | Go 阶段中位数 |
| --- | ---: | --- | ---: | ---: |
| 修改前 | 4 | 196.994、205.992、192.986 | 196.994 | 191.331 |
| 修改后，显式指定原值 | 4 | 184.922、183.081、184.944 | 184.922 | 179.050 |
| 修改后，新并行度 | 8 | 189.097、177.090、177.043 | 177.090 | 171.021 |

从 4 调至 8 后，端到端中位数较原基线减少 19.904 秒（10.1%）。与修改后显式指定 4 的对照组相比，8 的中位数低 4.2%。固定为 4 时调度方式不变，两组 4 的耗时差异不计作优化收益。另三轮并行度 8 的探索结果为 177.058、175.999、222.981 秒，保留慢轮次，未与正式结果混算。

各轮 Node 315 项、Go 872 项通过，Go 用例名、状态和 11 项条件跳过类别一致（真实 CLI 5、历史版本二进制 3、基准 2、在线价格 1），MySQL 清理均通过。独立 `accept` 通过；并行度 8 下 `full --shuffle` 和 `race --shuffle` 分别通过 872 和 462 项 Go 测试，各有 11 项条件跳过。`affected` 对编排器修改仍执行全仓回归并追加浏览器验收，`full` 不启动浏览器。

### 迁移前记录

以下为本机验收迁移前的历史结果，旧环境变量和跳过项不作为当前运行要求。

2026-12-23 在改动框架之前运行 `./scripts/test.sh full --parallel 4`。Node 310 项通过。Go 814 项通过，11 项因 ECS2、真实 CLI、迁移版本、性能基准或在线价格等额外条件跳过。临时 MySQL 的数据库和账号清理复核通过，总用时约 188 秒。跳过项没有计入通过。

本轮新增的编排器测试有 13 项。修改完成后通过 `RELAYGAUGE_TEST_ALLOW_NON_TMPFS=1 ./scripts/test.sh full --parallel 4 --shuffle` 完成全量回归，编排器 13 项、Node 310 项和 Go 814 项通过，Go 有 11 项按外部条件跳过，数据库和账号清理复核通过，总用时约 153 秒。Python 编译、受影响 shell 语法和 `git diff --check` 检查通过。

## 后续设计方向

### 测试归属声明

`affected`（含预览）和 `delivery` 在选测前独立枚举 `scripts/` 下的 `test_*.py`，排除明确归类的编排器自测、清单、生命周期脚本和非交付辅助模块。将其余文件与 [`scripts/test_manifest.py`](../scripts/test_manifest.py) 的 `PYTHON_SUITES` 双向核对；未登记、删除或改名后登记失效都会列出文件并阻塞。新增专项要登记测试路径、源文件、共享夹具和间接依赖；需要 Gitleaks 的专项写入 `GITLEAKS_SUITES`，由总清单统一收录。

- 本机按改动取并集，每个专项只执行一次。改名同时考虑旧、新路径。改测试会选中自身以及依赖它的专项，例如钩子诊断测试提供的夹具也供修复测试和[开工预检](agents/issue-tracker.md#代理开工与交付预检)测试使用。
- 工单检查和共享 `gh` 夹具影响工单、联合交付和开工预检；扫描器、公共规则、例外清单和双钩子影响扫描、诊断、修复和开工预检。无法归类的 `scripts/` 或 `.githooks/` 文件和 CI 工作流改动回退到全部专项。明确无关的辅助脚本保留语法检查及既有浏览器选测，不触发交付专项。

Go 测试域、包和专项过滤器集中在 [`scripts/test_manifest.py`](../scripts/test_manifest.py)。浏览器选测由 [`affected_selection`](../scripts/run_tests.py) 单独判断，覆盖页面、扩展、工作台公共入口、验收脚本、首页夹具、模拟上游和线路探测等改动。`affected` 扩大到全仓范围时也追加整套 `accept`，直接运行 `full` 则不追加。路径与用例改名时同步核对两处规则和编排器回归。

### 跳过项契约

现有 Go 测试通过环境变量决定是否跳过，框架对少数可选测试维护带类别的清单。性能基准、外部服务、真实 CLI 和历史版本等跳过项分开报告。数据库集成用例不得因缺配置而算作成功。[真实 CLI](codex-cli.md#开发复验)通过 `RELAYGAUGE_TEST_CODEX` 指定本机程序运行 `full`；[在线价格](test-environment.md#外部访问边界)只能单独运行指定的 Go 用例。

### 持续集成

`reg` 先集成、后验证，`main` 合并前必须通过验证。区分 GitHub 实际触发条件与本机交付检查：

- **功能 PR → `reg`**：GitHub 不在功能 PR 上运行完整测试，合并或直接推送更新 `reg` 后才触发完整 CI；连续推送取消旧运行，只保留最新提交的运行。红色结果不会自动阻止 GitHub 接受后续合入。代理交付时，正式验收前及合并前按[集成基线检查](issue-check.md#集成基线检查)核对现有 `reg`，非绿先暂停定位；修复红基线需要单次人工确认。基线通过不证明候选提交通过。
- **`reg` → `main`**：PR 不重复运行完整测试，沿用当前 `reg` 提交上的 `Security checks`、`Quick checks`、`Full suite with isolated MySQL` 和 `Browser acceptance with isolated MySQL`。这四项与 `PR source branch is reg` 均为 `main` 的必需检查。严格分支保护要求包含最新 `main`；基线落后时先同步到 `reg` 并推送，等待新提交的检查通过。不能用旧提交的结果替代，合入 `main` 后也不重复跑。

`Security checks` 准备固定版本的 Gitleaks 后，运行 `./scripts/test.sh delivery` 核对[同一份清单](#测试归属声明)。与 `affected` 一样，用 `python3 -I -B scripts/run_python_suite.py` 逐个加载登记模块的 `unittest` 用例；导入模块或调用 `load_tests` 时抛出 `SystemExit`、空跑、任一跳过或失败都将该专项记为失败并停止。工单与联合交付检查共用模拟 `gh`，[敏感信息扫描、钩子诊断和修复](deployment.md#敏感信息检查)使用临时 Git 仓库。专项无需联网或登录，也不修改检出仓库的 Git 配置。

随后检查 `origin/main..本次推送的提交` 的全部提交信息和变更版本，以及当前文件，避免旧运行取消后漏扫中间提交；不加载本机私有规则。若配置 `FEISHU_WEBHOOK_URL`，推送 CI 结束后向飞书发送各项结果和运行链接；取消不发失败通知，通知发送失败不改变 CI 结果。

`full` 和 `browser_accept` 在 runner 上创建各自的私有 mysqld，使用随机库、随机账号、Unix socket、`--skip-networking` 和前后资源清单复核。`full` 成功后用 `python3 -I scripts/check_mysql_faults.py <报告文件>` 复核自测及真实故障阶段、`mysql_faults` 三项清单、收割器生成的 `mysql_fault_evidence` 和清理结果。只返回零退出码、只写场景名、缺项、顺序或介质不符、退出状态异常、超时或清理未确认均不能通过。前两项由看护回收实例，`server_exit` 必须为 `null`；看护强杀时由收割器直接核对实例的强杀退出码。

`Security checks` 调用 `python3 -I scripts/test_manifest.py --traffic-scope`，从 `origin/main` 与当前提交的共同祖先检查累计变更，避免连续推送取消旧运行后漏测。命中数据库计量、回放夹具、相关存储与启动逻辑、Go 依赖、测试编排或 CI 工作流（路径见 `TRAFFIC_PATHS`，与本机选测共用 `FULL_RUNNER_PATHS`），或无法比较时，`full` job 另跑[数据库流量短窗](db-traffic.md#中断恢复与核验)。单独改动 `internal/relaygauge/` 下的 `store.go`、`http.go` 或 `codex_billing.go` 也会触发，分别覆盖连接与租约、HTTP 入口及查账路径。

`--baseline HEAD` 分别从同一提交的归档和检出目录构建，覆盖双构建路径。`check_db_traffic.py --smoke` 要求从头完成 10 个有效窗口，缺少执行、计量、业务或清理证据即失败。仅将核验通过的 Markdown 摘要写入任务汇总，不跑正式长窗或本机混合专项，不按降幅设门槛。

[批量交付](issue-check.md#批量交付)与只读联合检查同属 `scripts/test_delivery_check.py` 专项，模拟回写、异常中止和续跑，不向真实工单写入。

编排器自测不允许跳过。各入口和 CI 都核对 `orchestrator_passed`，它只收录 unittest 实际成功的用例。关键自测缺失即失败；变更这些用例名称时，同步核对 `scripts/check_mysql_faults.py` 中的 `REQUIRED_SELF_TESTS`，保留对应行为覆盖。

`browser_accept` 另建 Python 虚拟环境，安装固定版本的 Playwright 和 Chromium，然后运行完整 `accept`；工作台页面、正式扩展包、模拟分组读取与限流、站点共享出口及配置持久化均由该 job 覆盖。两个全量任务的 JSON 报告作为短期 artifact 保存；浏览器报告必须生成，否则 job 失败。CI 不访问真实站点、在线价格或真实模型，Chromium 的外部域名请求会被验收脚本阻断。

`PR source branch is reg` 独立使用 `pull_request_target`，校验来源为同仓库 `reg` 后，按 PR 的基线和源提交查询共同祖先，确认源提交包含基线。不检出或执行 PR 代码。公开仓库的 Actions 策略仅为 `.github/workflows/main-source-branch.yml` 放行此事件。若来源检查一直显示 `Expected`，先查看 `Main source branch policy` 的启动错误；若因策略限制出现 `startup_failure`，核对放行路径并修复策略，再编辑 PR 描述触发来源复查，无需重新推送或重跑完整回归。

### 测试成本与信号

全量回归目前约 3 分钟，已有每用例耗时及数据库准备、清理计时，可用报告识别慢测试。优化并行度前需先用 shuffle 和 race 检查隔离性，随后在相同环境多轮比较中位数。覆盖率可以辅助发现未覆盖逻辑，但不能代替边界条件、故障注入和持久化断言。

测试矩阵审计结论已落实在上文“测试矩阵与覆盖审计”。后续如要减少重复或调整入口执行频率，应结合阶段耗时并先执行[编排器自测策略](https://github.com/zhangjianyong66/relay-gauge/issues/281)和[全量流程提速](https://github.com/zhangjianyong66/relay-gauge/issues/282)的验收要求；不得用覆盖范围相似作为删减隔离、并发或浏览器关键边界的唯一依据。

## 验收标准

- 所有日常测试经统一入口运行，实际结果与选测理由可追踪。
- 数据库用例只能连接身份核验通过的隔离实例，数据库和账号清理有前后清单复核。
- 任何非预期跳过、未执行数据库用例、子进程失败或清理失败都会导致失败状态。
- 修改范围规则时有针对性回归用例，未知范围采用保守策略。
- 快速测试、全量测试、磁盘测试和浏览器验收的能力差异清楚标示，不把跳过或手动启动服务当作通过。
