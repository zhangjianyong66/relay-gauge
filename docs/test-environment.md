# ECS2 统一测试环境

测试层级、入口职责和框架设计见[测试框架](test-framework.md)。

## 当前结论

2026-12-17 确认，所有分支（含 main）的服务端功能、集成测试、前端页面、Chrome 扩展和真实站点验收默认使用 ECS2 独立 RelayGauge 服务和 MySQL 测试库。纯单元测试可在本机执行。常驻工作台和 Go 只读验收已接通，2026-12-18 确认分组写入和 Go 全仓回归可使用本机独立 MySQL 测试服务，详见 [MySQL 集成测试](mysql-test-environment.md)。

| 项目 | 目标 |
| --- | --- |
| SSH 主机及服务 | `${MODELCHECK_REMOTE_HOST}` · `${MODELCHECK_BROWSER_TEST_SERVICE}` |
| 本机入口 | `http://127.0.0.1:${MODELCHECK_BROWSER_TEST_LOCAL_PORT}/` |
| 远端监听 | `127.0.0.1:${MODELCHECK_BROWSER_TEST_PORT}`，仅通过 SSH 隧道访问 |
| 测试库 | `${MODELCHECK_BROWSER_TEST_DATABASE}` |
| 工作台数据库账号 | `${MODELCHECK_BROWSER_TEST_DB_USER}@localhost` |
| 远端程序和配置 | `${MODELCHECK_BROWSER_TEST_REMOTE_APP_DIR}`、`${MODELCHECK_BROWSER_TEST_REMOTE_CONFIG_DIR}` |
| 本机凭据目录 | `${MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR}`，工作台登录密码文件为 `access-password` |

测试服务独立使用配置、主密钥、节点 ID 和访问密码。禁止使用生产服务或生产数据库进行写入验收。目标身份不符或测试环境不可用时，停止相关操作，记录阻塞原因，禁止回退到生产环境。

需配置业务库名 `MODELCHECK_DATABASE` 以校验隔离，`MODELCHECK_BROWSER_TEST_LOCAL_CONFIG_DIR` 使用绝对路径。验收库名须以 `_test` 结尾，并与业务库不同。数据库名和专用账号可以不同，须与私有配置及登记的目标身份一致。直接运行 Python 夹具前，先在 Bash 中执行 `source deploy/load-config.sh`。

## 本机自动化检查

日常改动使用 `./scripts/test.sh affected`，根据改动只运行相关测试；需要快速编译和前端回归时使用 `./scripts/test.sh quick`。需要真实数据库的完整本机自动化回归使用 `./scripts/test.sh full`，脚本在 tmpfs 上创建独立 MySQL。专项、竞态检查、磁盘对照和跳过项说明见 [MySQL 集成测试](mysql-test-environment.md#本机自动化回归)。本机回归通过后，涉及工作台、浏览器扩展或真实站点的验收仍使用下方 ECS2 环境。

GitHub Actions 运行同一套快速检查和全量回归。工作流只对 `main` 的直接推送和指向 `main` 的 Pull Request 触发：开发分支的直接推送不单独触发，Pull Request 创建或更新仍会执行合并前检查，合并进入 `main` 后由 `push` 再验证主分支。CI 全量任务在 runner 的私有临时目录创建独立 MySQL，并设置 `MODELCHECK_TEST_ALLOW_NON_TMPFS=1`。本机不要设置这个变量来绕过 tmpfs 检查，真实工作台和站点验收不在 CI 中执行。

## 日常普通验收

在仓库根目录运行 `./scripts/accept-ecs2.sh`。需要 Linux、Go、配置文件中指定的 SSH 主机、ss、Python Playwright 和配套 Chromium。脚本仅在当前构建与运行版本一致时继续。确认没有其他验收正在使用测试服务后，可用 `./scripts/accept-ecs2.sh --deploy` 部署当前工作区并验收。

脚本复用经核对的 `${MODELCHECK_BROWSER_TEST_LOCAL_PORT}` 隧道或临时建立隧道，另开仅本次使用的 MySQL socket。它核对数据库身份、工作台 API 与站点数量，在临时 Chromium 配置中加载正式 ZIP，模拟猫肥的分组列表、重复读取和限流。另开工作台页面模拟在途请求事件，检查「正在请求」列表的已用时间 30/60 秒与最近输出 5/10 秒阈值、边界、行底色及收到输出后的重新分级。结束时复核站点、分组和连接计数，关闭本次创建的隧道。不会发起真实官网请求、创建 Key 或保存导入数据。真实官网和写入场景另按验收方案执行。
站点共享出口的合成数据页面验收运行 `./scripts/ecs2-route-fixture.sh test`。脚本核对隔离数据库身份和运行版本，创建一次性站点、分组、路由、假凭据和占位代理，使用独立 Chromium 检查共享路线、探测状态、关闭探测后的路线保留和刷新持久化，最后精确清理并复核站点、分组和连接数量。需要分步复测时可单独运行 `create [绝对路径]` 和 `cleanup [绝对路径]`；夹具 JSON 含清理 ID，权限为当前用户可读写，勿提交或分享。ECS2 `.invalid` 夹具不提供真实测速样本。

## 部署与访问

在仓库根目录核对分支、提交及未提交改动。部署脚本构建当前工作区并重启测试服务，先确认没有其他验收任务正在使用它。仅复核已部署版本时执行一次 `--check` 即可。

```bash
git status --short --branch
git rev-parse HEAD
./deploy/deploy-ecs2-browser-test.sh --check
./deploy/deploy-ecs2-browser-test.sh --deploy
./deploy/deploy-ecs2-browser-test.sh --check
```

检查覆盖服务单元、数据库身份、运行进程、监听端口和登录页。检查还比对候选程序和运行进程的 SHA-256。退出码 3 表示版本不一致。部署前核对磁盘空间和回滚文件，版本相同时跳过重启。更新失败后检查回滚版本和健康状态，成功更新后保留最近三个备份。`--setup` 仅用于首次初始化。部署失败时检查脚本回滚结果和服务健康状态，不继续对旧版本验收新功能。

复用已核实目标的隧道，或在独立终端运行以下命令并保持连接。

```bash
source deploy/load-config.sh
ssh -NT -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:${MODELCHECK_BROWSER_TEST_LOCAL_PORT}:127.0.0.1:${MODELCHECK_BROWSER_TEST_PORT} \
  "${MODELCHECK_REMOTE_USER:-root}@${MODELCHECK_REMOTE_HOST}"
```

打开本机入口并登录测试工作台。此隧道仅转发 HTTP 服务，不提供 MySQL 连接。

## 首页统计构造数据

需要验收首页实时状态、时段统计、费用覆盖和趋势时，使用 [`docs/codex-overview-fixtures.md`](codex-overview-fixtures.md) 与 `scripts/seed-codex-overview-fixture.py`。脚本仅向 ECS2 浏览器验收库写入带隔离前缀的合成请求，可按前缀清理；不要直接向本机 `${MODELCHECK_LOCAL_PORT}` 工作台或生产库构造数据。

## 执行与收尾

1. 记录测试前的数据基线和本次任务标记。普通读写使用常驻测试库，只操作本次测试数据。建删库、账号变更和破坏性迁移使用独立测试实例。ECS2 临时库须先具备受控权限和清理机制，涉及实例管理权限的测试禁止连接常驻测试实例。
2. 按改动运行单元测试、相关集成用例及页面实测。核对正常结果、失败处理、重复操作、刷新后持久化和相邻功能回归。扩展按[导入验收方案](browser-extension-import-acceptance.md)执行。
3. 对照请求、数据库结果和服务日志。可用 `ssh "${MODELCHECK_REMOTE_USER:-root}@${MODELCHECK_REMOTE_HOST}" journalctl -u "$MODELCHECK_BROWSER_TEST_SERVICE" --since "'15 minutes ago'" --no-pager` 排查，按操作时间和编号筛选。报告中不保存密码、Cookie、Token、Key 原文或完整连接串。
4. 按任务标记和对象 ID 清理本次临时数据，复核基线。保留常驻测试库、服务、凭据及既有数据。清理失败时停止后续写入，记录残留对象与位置。
5. 报告列出版本和工作区差异、环境核验、命令、各场景预期与实际结果、清理情况。分别标注通过、失败、跳过和未覆盖，注明阻塞原因。可参考[扩展实测记录](browser-extension-import-acceptance-report.md)。
