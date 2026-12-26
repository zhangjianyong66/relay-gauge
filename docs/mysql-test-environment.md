# MySQL 集成测试环境

按[本机隔离测试约定](test-environment.md#当前结论)，每轮数据库测试只使用本轮创建的私有临时 MySQL。**默认优先 tmpfs，不可用时自动改用私有磁盘临时目录；`disk` 直接选择磁盘。** 改变的只是存储介质，不是实例归属。两种方式都不连接系统 MySQL，不加载旧账号文件，不再使用常驻账号配置脚本。

## 本机自动化回归

在仓库根目录以普通用户执行 `./scripts/test.sh <模式>`。普通需求本机默认运行 `affected`；选测通过且覆盖改动风险时无需重复运行 `full`，由 [`reg` 推送 CI](test-framework.md#持续集成) 执行完整 Node、Go 和 MySQL 回归。测试编排/基础设施、跨领域大改、数据库或并发核心逻辑，或选测范围无法确认时，本机追加 `full`。浏览器验收与全仓回归分别选取。

| 模式 | 检查范围 | 数据库 |
| --- | --- | --- |
| `quick` | 前端与扩展 Node 测试、无需数据库和外部验收条件的 Go 用例，允许 Go 复用结果缓存 | 不启动 MySQL |
| `affected` | 按改动选择 Node、Go 包或 Python/Go 专项；浏览器相关改动自动追加整套 `accept` | 按需启动私有临时实例 |
| `delivery` | 全部 [Python 交付保障专项](test-environment.md#python-交付保障专项) | 不启动 MySQL |
| `billing` | Go 费用、价格、估算、账单、报价、排名、缓存与请求详情专项 | 私有临时实例 |
| `relay` | Go 站点接入、导入、同步、浏览器协议、路由与排名专项 | 私有临时实例 |
| `route` | Codex 模型路由、渠道健康、Responses 和 Chat Completions 故障切换专项 | 私有临时实例 |
| `full` | 全部 Node 和 Go 包，不运行浏览器 | 私有临时实例 |
| `disk` | 与 `full` 相同，用于磁盘持久化和耗时对照 | 强制使用私有磁盘临时实例 |
| `race` | `internal/relaygauge` 整包运行 Go Race Detector | 私有临时实例 |
| `db-traffic` | [双节点流量计量与配对回放](db-traffic.md)，不复用常驻服务 | 独占私有临时实例，窗口内禁止其他客户端操作 |
| `mysql-repeat` | 精确复现 `internal/relaygauge` 的单个顶层 Go 测试 | 一批一个私有临时实例，逐轮复核身份、库和账号 |
| `accept` | 自动运行整套本机浏览器验收 | 临时工作台和私有临时实例 |
| `serve` | 手动调试，按 `Ctrl+C` 清理，详见[操作步骤](test-environment.md#手动调试) | 临时工作台和私有临时实例 |

除 `quick` 外，Go 回归使用 `-count=1`。选中数据库回归时，必须确认建库用例实际执行。非预期跳过、无测试、用例失败或清理异常均应返回非零。单独运行 `go test ./...` 成功不代表数据库用例已运行。历史版本、性能基准、真实 CLI 等条件跳过须单列，不能计入通过。在线价格只按[独立授权流程](test-environment.md#外部访问边界)执行。

### 环境一致性

`scripts/test.sh` 将测试子进程的 `TZ` 固定为 `UTC`，包括隔离 MySQL、Go 和 Node。数据库报告的 `mysql_environment` 记录 `timezone` 和测试夹具的 `default_binding`（默认 `prepared`，`RELAYGAUGE_TEST_INTERPOLATE=1` 为 `interpolated`），程序版本见 `preflight.mysqld.version` 与 `preflight.mysql.version`。正式核验会对照有效选项检查默认模式。子用例可显式覆盖默认值：`TestPelicanUpgradeHistoryOnlyMySQL` 在独立库连接上交叉验证 `+00:00`、`+08:00` 两种会话时区和两种绑定方式，不重复整套回归。

### 单用例隔离诊断

在仓库根目录运行。`OUT` 指向仓库外已有的私有目录，报告必须是新文件。默认只运行一次；`--preflight` 只检查依赖，不编译、不查测试名是否存在，也不启动实例。

```sh
./scripts/test.sh mysql-repeat TestDBTrafficMySQL
./scripts/test.sh mysql-repeat TestDBTrafficMySQL --count 100 --report "$OUT/traffic-100.json"
./scripts/test.sh mysql-repeat TestDBTrafficMySQL --count 10 --statistics --timeout 300 --batch-timeout 3600 --report "$OUT/samples.json"
./scripts/test.sh mysql-repeat TestSharedRelayBrowserLeaseResumeAndKeyRecoveryMySQL --count 12 --statistics --report "$OUT/lease.json"
```

排查间歇失败时保留首轮报告，在改动版本和未修改基线上用相同条件各生成独立诊断报告。工单分别记录首败断言、版本、执行数、失败数与清理结果；单测未复现时保留原并发入口的证据，不能把后续成功当作首轮通过。

- 只接受单个精确测试名，不接受包路径、正则、子用例、额外 Go 参数、工作台、真实 CLI、外部服务、历史程序和基准。使用本地 Go 依赖编译一次，再通过测试二进制列名确认唯一匹配。不参与重型任务互斥，不接受 `--formal`。
- `--count` 为 1–1000。`--timeout` 单轮默认 300 秒，上限 3600；`--batch-timeout` 整批默认 3600 秒，上限 21600，均为正整数。批时限从预检后开始，含编译和启动；到期停止，不为赶时限省略回收。中断退出 130。未确认停机时按下文人工复核，不操作其他实例。
- 各轮串行启动独立进程，使用 `newTestDatabase` 创建随机库和账号，可一轮多库。每轮都对照启动清单核实实例、库和账号，结束再核实整批并回收实例。默认失败即停。`--statistics` 只在正常测试失败且建删证据、隔离及清理可靠时继续；异常退出、跳过、空跑、超时或无法确认均停止。任一次失败整批非零，不重试，不以最后一轮覆盖前面的记录。
- JSON 顶层记录版本、环境、实际介质、阶段、`cleanup` 和最终 `status`。`diagnostic.rounds` 按轮保留编号、UTC 起止、秒数、状态、失败类别、固定脱敏摘要、建库及清理的次数和计时、清单核对结果，不保存输出原文。`instance_removed` 仅指实例回收，不能抵消清单不符。先看 `stop_reason` 和首个异常轮次，再检查 `mysql_identity`、`mysql_inventory` 和 `cleanup`；缺少建库证据时确认用例使用了测试建库夹具。
- 失败轮次可在终端及 `diagnostic.rounds[].assertion_site` 查看断言位置（如 `fixture_test.go:42`）。按 Go 失败事件顺序，保留首个可定位的失败用例（含子用例）的首个匹配位置。仅接受符合 Go 日志首行格式、且能在本包 Git 已跟踪的 `*_test.go` 中匹配到直接断言或简单函数调用的位置。`t.Helper()` 可能指向调用方；不收录目录、断言文本或参数。无法匹配时省略字段；这是定位线索，不改变失败与清理判定。
- 启动交接与回收临界区延后处理超时信号。每轮先核实后代进程回收（`process_cleanup`），发现独立会话等残留即使回收成功也停止。`test_status` 是已经观察到的顶层结束状态；即使此后超时，仍保留该状态、已收到的建删计次及秒数和进程退出码，轮次 `status` 仍为失败。
- `planned` 是计划数，`attempted` 是尝试数，`executed` 仅计收到指定顶层启动事件的轮次，`completed` 计其中收到结束事件的轮次。子用例不另计，纯跳过单列；失败伴随跳过计失败并立即停止。`not_run = planned - executed`；`failure_rate = failed / executed`，未执行时为 `null`。另列通过数、首次失败、最长连续失败、已执行轮次的中位及最大耗时。比较时人工核实提交、文件树、工作树状态、用例、依赖、介质、批量和时限等条件；工具不切换版本、不合并样本。连续通过仅表示本批未观察到失败。

### 静态预检

`./scripts/test.sh full --preflight` 与实际执行共用[预检规则](test-environment.md#环境预检)。仅在选中数据库时核对 MySQL 8+ 的 `mysqld`、`mysql`（只运行 `--no-defaults --version`，禁用登录文件），以及普通用户、`stat`、临时目录权限、执行条件、容量、介质、pidfd、`/proc` 和 Unix socket 对端身份核验能力。不会连接常驻实例，也不创建预检实例。`mysql_storage.storage` 是当时可选的介质，不是最终实际介质；执行时仍须完成隔离启动、身份核验、适用的故障注入和清理。

只有 `full` 接受 `PELICAN_TEST_WORKBENCH_` 前缀的本地程序，建议使用绝对路径。预检只检查文件可读、可执行，不运行历史工作台。`A` 和 `B` 须成对指定；`C`、`PRE_STREAMING`、`PRE_RETIREMENT` 可分别指定。启用 `LEGACY` 的[升级恢复演练](shared-database-rehearsal.md#复验)还需要显式 `A`、`B`、`mysqldump`；`PELICAN_TEST_BACKUP_DIR` 如指定，须是仓库外已有的私有可读写目录（如权限 `0700`），省略则用本轮临时目录。未启用 `LEGACY` 时不要求备份目录和 `mysqldump`。

### 临时实例存储介质

`full`、专项、`race`、`accept` 和 `serve` 默认优先选择满足执行权限和空间要求的 tmpfs。主实例在 tmpfs 初始化失败或超时且确认清理成功后，脚本改用本次运行独占的磁盘临时目录。看护清理超时直接失败，不重试。`disk` 始终强制选择磁盘临时目录，用于持久化与耗时对照，不连接常驻 MySQL。两种方式均使用相同的随机账号、Unix socket、实例身份核验和清理流程；没有安全可用的临时目录时直接失败。

### 运行条件和隔离

- 需要 Linux（支持 pidfd、可读本轮进程的 `/proc`）、Python 3.9+、Go 和项目依赖。Python 未提供 pidfd 接口时使用系统 libc 的同名函数。Node 测试需支持 `node --test`；`race` 还需要 C 编译器和 cgo。数据库测试需要本机 `mysqld`、`mysql` 和可写、可执行、至少剩余 1 GiB 的本地临时目录；备份恢复演练还需要 `mysqldump`。不要求启动系统服务或配置常驻管理员。
- 每轮在私有临时目录初始化独立 InnoDB 实例，禁用 TCP 和 MySQL X，使用独立 Unix socket 和随机管理口令。启动及结束核对实例身份、数据库和账号清单。私有实例不能安全创建或身份不符时直接失败，不切换到已有实例。
- `newTestDatabase` 为每个用例创建随机数据库、授权账号并登记清理。建删库、账号变更、权限撤销和破坏性迁移仅限可丢弃的独占实例。共库演练所需的多个进程只共享本轮测试库，见[复验说明](shared-database-rehearsal.md#复验)。
- 已核查相互独立的测试可并行，Go 用例默认 `--parallel 8`，资源受限时可显式指定 1、2 或 4。多节点竞争、升级回滚及子进程恢复用例仍独立调度。当前工作台按测试进程按需构建一次。在数据库回归中，只有 `full` 读取显式指定的历史版本、工作台组合、演练备份目录和真实 CLI；`affected` 即使选中全仓回归也不继承这些设置。
- 内存实例不能验证实际落盘；`disk` 也不等同于断电恢复演练。

### 临时实例退出与日志保护

- 初始化和正式运行均由 `scripts/exec_test_mysql.py` 单独看护。编排器仍按实际 `mysqld` 的 PID 核验 Unix socket。正常结束或测试失败时先请求正常停机；20 秒未退出则断开控制管道，看护进程强制终止并等待自己的子进程退出，本轮按超时失败处理。启动交接和清理期间延后处理 `SIGINT`、`SIGTERM` 和 `SIGHUP`，避免连续中断跳过回收。
- 编排器被 `SIGKILL` 终止时，看护进程通过管道断开得知编排器退出，不依赖 Python 的退出钩子。仅在确认实例已退出后删除本轮目录；无法确认时保留目录并报错。强杀或机器异常退出后仍需人工复核本轮残留，不按前缀批量清理，不操作系统 MySQL 或其他并行实例。
- 看护进程收到可处理的中断时先回收子进程。编排器在启动交接时核对父子关系，保留指向本轮实例的 pidfd。看护被单独强杀时，编排器在清理阶段通过该句柄终止实例并等待退出，本轮仍报错。看护卡死时，确认实例退出后才强杀并等待看护；没有交接到句柄时只唤醒本轮看护处理断管，不按裸 PID 猜测实例。未确认二者退出时保留目录。交接前看护被强杀或编排器和看护同时被强杀时，不能保证自动回收。
- 错误日志走标准错误管道，看护进程在内存中仅保留末尾 2,000 字节，失败时只提取 MySQL 错误码，不转发原文，不创建持续增长的 `mysqld.log`。删除仍被进程持有的日志不会释放其占用，所以日志保护不依赖目录清理成功。

### 真实实例故障回归

失败先看 `mysql_fault_failure` 的 `phase`、`code`、`elapsed_ms` 及顶层 `mysql_storage`。`IDENTITY_UNVERIFIED`、`INITIALIZE_NOT_REACHED`、`PROCESS_EXITED_EARLY`、`STOP_TIMEOUT`、`RECOVERY_TIMEOUT` 分别区分身份、初始化、提前退出、暂停和回收问题。未分类异常只显示 `UNEXPECTED`，不输出异常原文、配置或路径。错误码不替代成功凭证，不自动重试。

`full`、`disk` 和升级为全仓回归的 `affected` 在 Go 测试前自动运行 `scripts/test_mysql_lifecycle.py`。每个场景另建一个私有实例，介质必须与主实例一致，空间不足不能静默换盘。初始化场景要求真实初始化命令已写入数据；运行场景先核对身份和 `@@log_error=stderr`。三项都要用 pidfd 暂停实例并在 `/proc` 观察到停止态，避免自然退出被误判为回收。前两项强杀编排器，第三项强杀看护并核验 pidfd 回收结果。每次都检查真实 PID 消失，并复查并行主实例身份、库和账号清单。

独立 Linux 子收割进程接管本次注入的孤儿进程。从确认暂停、即将强杀时起计，5 秒内仍有残留则失败，包含等待受测编排器退出的时间。外层编排器在当前场景结束后处理中断，收割器收到中断会先清理。兜底只终止本次收养的子进程，确认全部退出后再删除独占目录、核验目录消失，最后生成逐项凭证。没有有效凭证时，即使主实例已清理，也不能报告 `cleanup: pass`。

每个实际测试入口还会运行替身和负对照，覆盖连续中断、拒绝停机、日志洪泛、初始化自然退出、看护卡死、空跑及异常报告。替身不能替代真实强杀：仅在 `exec` 前设置 `PR_SET_PDEATHSIG` 曾通过替身测试，但真实 `mysqld` 仍可存活。

### 耗时和结果对照

同仓库关联工作树的 `full`、`disk` 和 `race` 等[重型回归默认串行](test-environment.md#重型回归协调)。固定相同 Go 并行度做介质对照（默认 `--parallel 8`）。仅主动验证实例隔离或清理时按协调说明使用 `--parallel-verification`；并发会争用磁盘，耗时不宜用作单轮性能基线。强杀后执行锁释放不代表看护、实例、库、账号及临时目录已清理，须另行复核。

```bash
./scripts/test.sh affected
./scripts/test.sh affected --base origin/main --dry-run
./scripts/test.sh route --parallel 4 --shuffle --report /tmp/relaygauge-route.json
./scripts/test.sh quick
./scripts/test.sh full --parallel 8 --shuffle --report /tmp/relaygauge-run1.json
./scripts/test.sh disk --parallel 8 --shuffle
./scripts/test.sh race --parallel 8 --shuffle
```

`affected` 默认比较 `HEAD`，同时纳入暂存、未暂存和未跟踪文件；`--base` 可指定分支基线，`--dry-run` 只打印选择结果。无法归类的 `internal/relaygauge` 改动用私有临时 MySQL 跑完整包，避免数据库测试静默跳过。

`--shuffle` 随机排列 Go 测试并输出各包种子。`--report` 指向新文件，记录 UTC 阶段起止、阶段墙钟耗时与状态，并保留 Go 用例名称、状态、跳过原因和耗时，以及建库授权、启动存储、构建、子进程启动、删库和删除账号的计时。阶段包括编排器、编排器自测、Node、临时 MySQL 生命周期、MySQL 启动和清理、Go，以及端到端总时长；报告记录本轮并行度和实际临时存储介质。MySQL 生命周期包含 Go 和清理阶段，CREATE TABLE 累计耗时也与启动存储计时重叠。父子测试和并行测试耗时可能重叠，不要累加这些阶段；比较配置时先核对实际存储介质、并行度、用例名和状态，再对比相同环境下多轮耗时中位数。CI 的 `full` artifact 使用相同报告格式。

[正式核验](test-environment.md#正式验收与只读核验)可加 `--require-mysql`。静态预检不是实际建库证明。`mysql_storage` 记录最终介质，`mysql_identity` 表示本次实例的身份检查，`mysql_inventory` 表示结束时实例、库和账号清单与启动时一致。还需核对建库、删库、删账号计时，适用的三项故障凭证及 `cleanup`。`unverified` 不代表已清理，须先复核；报告不写入实例连接参数或清单原文。

并行度调整的实测依据及同并行度对照见[测试框架基线](test-framework.md#2026-12-24-issue-282-并行度优化验收)。
