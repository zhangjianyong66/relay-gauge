# 本机隔离测试环境

## 当前结论

2026-12-23 确认：所有分支（含 `main`）统一在本机用当前工作区、临时工作台和[私有临时 MySQL](mysql-test-environment.md)验收。无需部署、SSH 隧道或常驻测试账号。工单里遗留的 ECS2/服务器验收字样不构成部署要求；只有验收目标本身要求核实真实服务器入口或配置时，才另行安排获准的服务器操作。禁止把测试指向日常工作台、共享实例或生产库。此前远端验收的[实测报告](browser-extension-import-acceptance-report.md)仅作历史证据。

2026-12-24 确认：后续开发分支先合入本地 `reg` 分支，再以该分支作为本机集成回归基线；`main` 只接受同一仓库 `reg` 分支发起的 Pull Request；具体合并方式按实际变更决定。

## 选择命令

在仓库根目录以普通用户运行。依赖、专项测试与报告选项见 [MySQL 集成测试](mysql-test-environment.md#本机自动化回归)，选测规则与 CI 见[测试框架](test-framework.md)。

| 目的 | 命令 | 浏览器范围 |
| --- | --- | --- |
| 日常开发 | `./scripts/test.sh affected` | 优先运行改动对应的同名 Node/Go 测试；无唯一对应测试时回退到领域测试。命中页面、扩展或其他浏览器验收相关改动时，仍自动运行整套 `accept` |
| 查看选测范围 | `./scripts/test.sh affected --dry-run` | 只看选择结果和原因，不启动服务或浏览器 |
| 仅检查本轮依赖 | `./scripts/test.sh affected --preflight` | 命中浏览器时启动 Chromium 空白页后关闭；不运行测试或启动数据库 |
| [真实 CLI 窄测](codex-cli.md#开发复验) | `./scripts/test.sh cli-smoke` | 指定 `RELAYGAUGE_TEST_CODEX`，只用本机模拟上游，不启动数据库或浏览器 |
| 复现 CI 的全部 Python 交付保障专项 | `./scripts/test.sh delivery` | 不启动数据库或浏览器，不执行 CI 的提交范围扫描 |
| [数据库流量](db-traffic.md) | `./scripts/test.sh db-traffic --smoke` | 工作区短窗只检查流程；另见[失败诊断与低资源复现](db-traffic.md#失败诊断与低资源复现)。去掉 `--smoke` 从冻结提交回放，支持[断点恢复与报告核验](db-traffic.md#中断恢复与核验)；正式总体验收须加 `--formal` 并从头执行 |
| [页面专项](db-traffic.md#页面专项) | `./scripts/test.sh db-traffic --views --smoke --report "$OUT/views-smoke.json"` | 单独配对四个页面场景，按 `--views` 核验，不计入整体加权。`OUT` 指向仓库外私有目录 |
| [单次读取矩阵](db-traffic-reads.md) | `./scripts/test.sh db-traffic --reads --smoke --report "$OUT/reads-smoke.json"` | 当前构建，按 `--reads` 核验，不接受基线或断点。使用新报告名，不替代正式验收 |
| [连接策略对照](db-traffic-pools.md) | `./scripts/test.sh db-traffic --pools --smoke --report "$OUT/pools-smoke.json"` | 当前构建，按 `--pools` 核验；证据完整不等于放行新策略 |
| [单用例隔离诊断](mysql-test-environment.md#单用例隔离诊断) | `./scripts/test.sh mysql-repeat TestDBTrafficMySQL --count 5` | 单包精确名称，默认首次失败即停，`--statistics` 仅在普通失败且隔离完好时继续；不接受 `--formal` |
| 快速反馈 | `./scripts/test.sh quick` | Node 和无需测试库的 Go 用例，不启动浏览器 |
| 本机高风险全量回归 | `./scripts/test.sh full` | Node 和 Go，含 MySQL 集成测试；`full` 不含浏览器验收 |
| 磁盘持久化专项 | `./scripts/test.sh disk` | 与 `full` 相同的 Node/Go 集合，强制私有磁盘临时 MySQL；仅在需要验证落盘语义或介质对照时运行 |
| 并发竞态专项 | `./scripts/test.sh race` | `internal/relaygauge` 整包启用 Go Race Detector，并使用私有临时 MySQL；不替代全仓回归 |
| 单独运行浏览器验收 | `./scripts/test.sh accept` | 自动运行整套本机浏览器场景，结束后清理 |
| 手动检查或调试 | `./scripts/test.sh serve` | 保持临时工作台运行，手动打开页面，不算自动验收通过 |

普通需求本机以 `affected` 为默认；选测通过且覆盖改动风险时，通常无需再运行 `full`。测试编排或基础设施、跨领域大改、数据库或并发核心逻辑，以及选测范围无法确认时，本机再运行 `full`。推送到 `reg` 后由 [CI](test-framework.md#持续集成) 异步执行完整 Node、Go、MySQL 回归和浏览器验收；失败时按失败项本机复现。合入 `main` 前须包含最新基线并通过当前提交的必需检查。

`disk` 和 `race` 是按风险选择的补充入口，不是每次合并前都要附加的重复步骤；各入口覆盖、重叠与不能删减的边界见[测试矩阵审计](test-framework.md#测试矩阵与覆盖审计)。需要在本机同时验证全仓回归和浏览器时，分别运行 `full` 与 `accept`。GitHub Actions 的 `browser_accept` job 使用同样的 `accept` 入口，并单独创建 Python Playwright、Chromium 和 MySQL 环境。若 `affected` 已跑完整套浏览器验收，无需为同一工作区重复运行 `accept`。

## 重型回归协调

同一本机 Git 仓库（含所有关联工作树）的 `full`、`disk`、`race`、`accept`、`db-traffic` 和选中全仓或浏览器的 `affected` 共用一个执行名额。局部 `affected`（包括局部 MySQL）、`billing`、`relay`、`route`、隔离 MySQL 单例诊断、`quick`、`delivery`、`serve`、`--dry-run`、独立 `--preflight` 和只读核验不占名额。独立仓库互不影响；不改变 Go `--parallel` 或 CI 分工。

- 冲突默认立即非零退出，提示持有者模式、运行编号、UTC 开始时间和已运行秒数。需要等待时用 `./scripts/test.sh full --wait-seconds 120`（正整数，最多 86400 秒）。超时或版本、范围变化后请重新发起。取得名额后重新核对提交、工作树及选测，再按本轮条件预检，不复用上一轮结果。重型运行需要可核实的本仓库提交；开发模式仍可带改动调试。
- 限时等待时，开始等待、观察到持有者运行编号变化，以及持续等待每满 30 秒，均在标准错误显示持有者信息、本轮已等待秒数和剩余等待预算。缺少持锁描述时提示暂无法核实，仍按锁状态互斥。切换持有者不会重置预算。名额不保证先到先得，剩余预算不是预计获锁时间。
- 仅在明确安排并发、隔离或清理验证时，给**每个参与的重型命令**加 `--parallel-verification --report <独立新文件>`。只允许这些验证彼此并行，仍与普通重型回归互斥；不能与 `--formal`、预检或预览合用。不得为了少等而启用。
- 锁异常时先核实本地 Git 公共目录、权限和文件系统锁支持，不删除锁文件强行放行。正常、失败或可处理中断均先清理再释放。强杀后内核解锁，旧描述不会独占名额，但会持续提示复核。请按运行编号联系执行者，独立核对进程归属、临时实例和目录清理；无法确认时暂停验收。不得靠 PID、文件年龄或超时判死，也不自动终止别的任务或清理不明资源。确认遗留记录所属任务已退出且资源清理完成后，仅由负责人处理该轮对应的描述，勿动共享名额文件。

等待时限包含锁登记；登记完成时已超时也会释放名额并要求重新发起。编排器在持锁期间接管本轮失去父进程的后代（含独立会话）。遇到残留会停止并回收，清理无法确认时保留警告记录，即使尚未启动数据库也不例外。

主代理指定一名重型回归执行者，交代冻结提交、基线、覆盖目标和报告位置，不重复启动。执行者按入口实际契约核验，遇到指令冲突先报告差异，不为不适用的检查重跑已核实的阶段。实施代理执行单元测试、局部专项及复现，交回脱敏结果并清理自身临时资源。审查代理默认只读，按需做轻量验证，独立核对版本和证据，不自行启动重型回归或删除工作树。

主代理汇总证据，并核对工作树和临时环境的归属。虚拟环境由当前任务独占或使用明确维护的稳定隔离环境，不借用其他任务的临时目录。报告保存在待回收工作树之外。实施树由负责人确认成果已集成且无遗漏后回收；集成树保留至交付结束并确认无未保存成果。代理能力明确不可用时，配置未变化不重复尝试同一路径。

## 正式验收与只读核验

默认是开发模式，即使工作树干净也不会自动切换。可带改动调试，报告可选。`operation`、`conflict`、`dirty`、`unknown` 或 `revision_changed` 提示进行中的 Git 操作、冲突、改动、无法确认状态或提交漂移。开发报告、预览、独立预检、`serve` 和 `--smoke` 不能充当正式验收。

正式验收前自行确认干净提交和比较基线。面向 `reg` 交付时先做[集成基线检查](issue-check.md#集成基线检查)，真实 CLI 夹具或进程清理变化时先做[窄测](codex-cli.md#开发复验)。把 `OUT` 指向已存在的仓库外私有目录，每次使用新文件。示例假定 `BASE` 是明确的本地比较提交，`TARGET` 是要核验的提交，且本次改动应覆盖浏览器：

```bash
./scripts/test.sh affected --formal --base "$BASE" --report "$OUT/affected.json"
./scripts/test.sh verify-report --report "$OUT/affected.json" --commit "$TARGET" --mode affected --base "$BASE" --require-browser
./scripts/test.sh full --formal --parallel 4 --report "$OUT/full.json"
./scripts/test.sh verify-report --report "$OUT/full.json" --commit "$TARGET" --mode full --parallel 4 --require-mysql
```

本机正式报告统一用 `verify-report`，通过时会显示 MySQL 故障凭证是“已核验”还是“未选中”。全仓 `affected` 同样核验故障注入和清理；局部 MySQL 专项不因此变成全仓验收。`scripts/check_mysql_faults.py` 的独立入口仅接收 `full`，不要再对 `affected` 调用。准备合并前用原 `BASE` 和 `TARGET` 做 `--pre-merge` 复查。

`--formal` 不扩大选测。`affected` 必须显式给出可以解析成提交且不同于本次 HEAD 的 `--base`；只有文档等未命中实际检查的改动不可空跑通过。允许干净的 detached HEAD 和正常忽略的缓存、虚拟环境；暂存、跟踪文件变化、未跟踪文件、冲突、合并或变基中、无法可靠读取的版本都不放行，文档和项目知识也无例外。工具不会替你提交、暂存、隐藏或删除改动。发现漂移时停止启动后续测试，保留清理流程；核对残留和版本后重新发起。

`verify-report` 只读本地报告和 Git 对象，无需切到旧提交，不执行报告中的代码或启动回归。除 `--report`、`--commit` 外，按目标补充 `--mode`、`--base`、`--baseline`（流量对照）、`--parallel`、`--shuffle` / `--no-shuffle`、`--require-browser`、`--require-mysql`。未指定条件不代表已覆盖，尤其 `quick` 不能当作 `full`。退出码 `0` 表示报告完整且满足条件，`1` 表示明确不符合，`2` 表示参数、格式、必要字段或本地对象不足以可靠核实。详见[报告契约](test-framework.md#正式证据契约)。

## 环境预检

各模式选定范围后、编排器自测前自动预检，不提供跳过参数。不确定环境是否齐备时，可给同一命令加 `--preflight`，例如 `./scripts/test.sh full --preflight` 或 `./scripts/test.sh affected --base HEAD --preflight`。这与 `affected --dry-run` 互斥：后者只做选测，不要求业务依赖就绪。预检不执行自测、业务用例或数据库初始化，不启动工作台，不安装、下载或替换工具，不访问外部服务。预检成功不是验收，下一次执行仍重新探测。

- 先核对入口使用的 `python3`（Python 3.9+、标准库）和编排器自测用的 Git。纯文档改动无需业务工具。安全专项才检查固定版本的 Gitleaks；`quick` 只额外需要 Node 与 Go。
- Node 需要支持 `--test --test-reporter=tap` 和 `node:test`；Go 必须能在本地满足 `go.mod`，预检关闭工具链下载。`race` 另查 `go env CGO_ENABLED` 和 `go env CC` 指定的 C 编译器能否编译。跨版本 `db-traffic` 核对本地 `--baseline` 提交、指定包的窗口和三个校准测试声明及安全解包支持。
- 需要数据库时按 [MySQL 静态预检](mysql-test-environment.md#静态预检) 排查。常规回归仅 `full` 读取指定的 CLI 和历史程序配置；指定 `RELAYGAUGE_TEST_CODEX` 时须能执行 `--version`，版本不低于 0.179.0。未指定仍按原有条件跳过；独立 `cli-smoke` 则要求显式指定。
- 仅 `accept` 和选中浏览器的 `affected` 要求 Playwright；`full` 和 `serve` 不需要。模块可导入不代表通道可用：核对当前 Python 环境的固定版本、配套 Chromium 及系统库。预检以独立临时配置、无头 `channel="chromium"` 打开空白页，禁用外部解析，关闭后检查进程和目录清理，不探测默认 headless shell。

失败或超时会列出各项原因和修复指引，汇总能独立检查的问题后非零退出。按提示修复再执行原命令。用 `--report <新 JSON 文件>` 保存[逐项结果](test-framework.md#预检结果)，不要把预检报告当作测试通过凭证。

## Python 交付保障专项

`affected` 会按改动选测。先用 `--dry-run` 查看 `python_tests` 和命中原因；清单失效时按提示补齐[专项归属与依赖](test-framework.md#测试归属声明)。预览、单独运行工单或联合交付专项不需要 Gitleaks。改动工单读取逻辑或共享 `gh` 夹具时还会选中开工预检，它使用临时仓库验证钩子，属于安全专项。选中安全专项时，自动和独立预检都要求 `PATH` 中的 `gitleaks version` 返回 `8.30.1`。缺失或版本不符会停止，请按[敏感信息检查](deployment.md#敏感信息检查)核对工具；测试入口不下载、不安装，也不要求当前工作树已安装钩子。

给 `affected` 或 `delivery` 加 `--report <新 JSON 文件>`，从 `selection.python_tests` 查看计划，从 `stages` 按测试文件名查看 `status` 和 `duration_seconds`。专项加载时提前退出（即使退出码为 0）、无用例或有跳过也算失败。首个失败使入口非零退出；计划中没有对应阶段的专项尚未执行。

## 浏览器自动验收

准备 `requirements.txt` 中固定版本的 Python Playwright 和配套 Chromium（CI 使用 `python3 -m playwright install --with-deps chromium`）。Ubuntu 26.04 需使用 Playwright 1.66 或更新版本；Playwright 1.65 起还需系统库 `libatomic1`。`accept` 使用隔离的浏览器配置、合成数据和模拟接口。Chromium 禁用外部域名解析，模拟官网页面和 API 由 Playwright 本地响应；若扩展新标签页在拦截器就绪前发起导航，只对核验过的预期地址重放模拟页面。工作台进程通过本轮[模拟上游](test-upstream.md)读取模型目录。

验收检查工作台 API、页面和正式扩展 ZIP，覆盖分组读取、重复读取与限流、首页在途请求状态、站点共享出口及刷新后的持久化。扩展故障注入和分项标准见[导入验收方案](browser-extension-import-acceptance.md)。缺少依赖或场景未执行时，不得用 Node 通过代替浏览器结果。

`accept` 中的 `scripts/accept-desktop.py` 从临时工作台下载正式扩展 ZIP，使用独立 Chromium 配置和合成事件，模拟通知权限、桌面接收、点击与失败。检查订阅筛选、前台抑制、后台和页面关闭后提醒、异常定位、登录返回评审及撤权。真实系统弹窗和送达须另行授权人工检查，不属于自动验收结果。

`accept-review.py` 用两个登录会话检查评审同步。`TestLocalWorkspaceMySQL/QualityOverride` 单独运行 `accept-quality-override.py`，复用正式扩展与模拟桌面，在双入口验证机器人和补提醒设置、暂停通知、放行及恢复额度。该子测试的模型和飞书请求都由 Go 测试传输层本地响应，不要在日常工作台运行该脚本。核对报告时须看到该子测试通过，不能只看父测试；详见[自动鹈鹕验收清单](pelican-acceptance.md)。

## 手动调试

1. 运行 `./scripts/test.sh serve`，保持终端打开。启动输出提供本次**临时回环地址、workspace 目录和密码文件路径**。只从该文件读取登录密码，不在日志或报告中展示密码。
2. 用独立浏览器配置打开输出的地址。需要扩展时，从本次工作台下载并加载 ZIP，来源须与临时地址一致。可用 CDP 检查页面、请求状态和刷新结果，不复用日常登录态或固定端口。复核首页统计时，按[首页夹具说明](codex-overview-fixtures.md)使用本次 workspace 目录构造并清理数据。
3. 完成后关闭测试页面，在运行 `serve` 的终端按 `Ctrl+C`，等待工作台、临时 MySQL 和 workspace 清理完成。异常退出时复核本轮资源，不按名称前缀批量删除。

## 外部访问边界

- 模型请求一律走[模拟上游](test-upstream.md)。真实 Codex CLI 是本机客户端，不是外部模型授权；仅按[开发复验](codex-cli.md#开发复验)为单次 `cli-smoke` 或 `full` 指定可执行文件。
- 真实站点只能作为独立手动验收，事先明确授权目标、操作和清理范围。`serve` 只提供隔离工作台，不授予访问外站或创建 Key 的权限。无法隔离模型流量时停止该场景。
- 常规回归清除 `RELAYGAUGE_LIVE_PRICE_TEST`，即使父进程已设置也不得触发在线价格请求。只有单独获准核查官方价格时，才运行下面这一条命令；不要全局导出该变量，也不要传给 `test.sh`：

```bash
RELAYGAUGE_LIVE_PRICE_TEST=1 go test -count=1 -v -run '^TestFetchOfficialPricesLive$' ./internal/relaygauge
```

## 执行与收尾

记录工作区版本、命令、场景预期与实测、跳过原因和清理结果。分别标明通过、失败、跳过和未覆盖。清理失败时停止后续写入，核对本轮残留。报告不得包含真实地址、私有路径、密码、Cookie、Token、Key、完整请求响应或浏览器存储。
