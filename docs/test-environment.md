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
| 复现 CI 的全部 Python 交付保障专项 | `./scripts/test.sh delivery` | 不启动数据库或浏览器，不执行 CI 的提交范围扫描 |
| [数据库流量](db-traffic.md) | `./scripts/test.sh db-traffic` | 双节点、模拟上游、独占测试库；默认同版交替配对，`--smoke` 只检查流程 |
| 快速反馈 | `./scripts/test.sh quick` | Node 和无需测试库的 Go 用例，不启动浏览器 |
| 本机高风险全量回归 | `./scripts/test.sh full` | Node 和 Go，含 MySQL 集成测试；`full` 不含浏览器验收 |
| 磁盘持久化专项 | `./scripts/test.sh disk` | 与 `full` 相同的 Node/Go 集合，强制私有磁盘临时 MySQL；仅在需要验证落盘语义或介质对照时运行 |
| 并发竞态专项 | `./scripts/test.sh race` | `internal/relaygauge` 整包启用 Go Race Detector，并使用私有临时 MySQL；不替代全仓回归 |
| 单独运行浏览器验收 | `./scripts/test.sh accept` | 自动运行整套本机浏览器场景，结束后清理 |
| 手动检查或调试 | `./scripts/test.sh serve` | 保持临时工作台运行，手动打开页面，不算自动验收通过 |

普通需求本机以 `affected` 为默认；选测通过且覆盖改动风险时，通常无需再运行 `full`。测试编排或基础设施、跨领域大改、数据库或并发核心逻辑，以及选测范围无法确认时，本机再运行 `full`。推送到 `reg` 后由 [CI](test-framework.md#持续集成) 异步执行完整 Node、Go、MySQL 回归和浏览器验收；失败时按失败项本机复现。合入 `main` 前须包含最新基线并通过当前提交的必需检查。

`disk` 和 `race` 是按风险选择的补充入口，不是每次合并前都要附加的重复步骤；各入口覆盖、重叠与不能删减的边界见[测试矩阵审计](test-framework.md#测试矩阵与覆盖审计)。需要在本机同时验证全仓回归和浏览器时，分别运行 `full` 与 `accept`。GitHub Actions 的 `browser_accept` job 使用同样的 `accept` 入口，并单独创建 Python Playwright、Chromium 和 MySQL 环境。若 `affected` 已跑完整套浏览器验收，无需为同一工作区重复运行 `accept`。

## Python 交付保障专项

`affected` 会按改动选测。先用 `--dry-run` 查看 `python_tests` 和命中原因；清单失效时按提示补齐[专项归属与依赖](test-framework.md#测试归属声明)。预览、工单与联合交付专项不需要 Gitleaks。只有实际运行安全专项时，才要求 `PATH` 中的 `gitleaks version` 返回 `8.30.1`。缺失或版本不符会停止，请按[敏感信息检查](deployment.md#敏感信息检查)核对工具；测试入口不下载、不安装，也不要求当前工作树已安装钩子。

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

- 模型请求一律走[模拟上游](test-upstream.md)。真实 Codex CLI 是本机客户端，不是外部模型授权；仅按[开发复验](codex-cli.md#开发复验)为一次 `full` 指定可执行文件。
- 真实站点只能作为独立手动验收，事先明确授权目标、操作和清理范围。`serve` 只提供隔离工作台，不授予访问外站或创建 Key 的权限。无法隔离模型流量时停止该场景。
- 常规回归清除 `RELAYGAUGE_LIVE_PRICE_TEST`，即使父进程已设置也不得触发在线价格请求。只有单独获准核查官方价格时，才运行下面这一条命令；不要全局导出该变量，也不要传给 `test.sh`：

```bash
RELAYGAUGE_LIVE_PRICE_TEST=1 go test -count=1 -v -run '^TestFetchOfficialPricesLive$' ./internal/relaygauge
```

## 执行与收尾

记录工作区版本、命令、场景预期与实测、跳过原因和清理结果。分别标明通过、失败、跳过和未覆盖。清理失败时停止后续写入，核对本轮残留。报告不得包含真实地址、私有路径、密码、Cookie、Token、Key、完整请求响应或浏览器存储。
