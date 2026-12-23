# MySQL 集成测试环境

## ECS2 接入状态

按 [ECS2 统一测试环境](test-environment.md) 执行服务端功能验收。通过工作台和服务 API 可以验证常驻测试库的读写。普通只读验收已通过 `scripts/accept-ecs2.sh` 接通。脚本只向 `TestECS2Acceptance` 传入临时 `MODELCHECK_ACCEPTANCE_SOCKET`，校验服务器 UUID、数据库、账号和库身份。不要将其传给 `PELICAN_TEST_MYSQL_SOCKET`。ECS2 常驻实例继续排除建删库、账号管理和权限变更用例。

- 普通用例应使用常驻测试库，按任务隔离数据并精确清理。禁止清空常驻库或重置工作台身份。
- 现有 `newTestDatabase` 会创建和删除随机数据库及账号，共库升级用例还会授予和撤销权限。此类用例需在 ECS2 为每次运行分配独立临时库和受限账号，结束后仅回收本次资源。涉及实例级管理权限时需使用可丢弃的独立实例。
- 禁止在常驻测试实例或任何非独占的 MySQL 实例上运行下方管理员配置脚本或给测试账号授予全局管理权限。接入前核对库名中的下划线在 MySQL 授权规则中的匹配范围，确认权限仅覆盖目标库。
- 未适配或隔离条件不满足时，记录对应测试未执行。用 `-count=1 -v` 核对具体用例，整体 `go test ./...` 成功不能证明依赖 MySQL 的用例已执行。

## 本机自动化回归

在仓库根目录执行 `./scripts/test.sh <模式>`。日常开发优先使用 `./scripts/test.sh affected`，它按改动文件选择测试范围；需要手工指定范围时再使用 quick 或专项模式。每次实际运行前都会执行测试编排器自身的 Python 回归用例，覆盖改动选择与隔离决策。编排器或主入口改动会升级为全量 Node 与 Go 回归。无法归入已知子系统的 `internal/modelcheck` 改动会使用临时 MySQL 跑完整包测试，避免数据库用例静默跳过。准备完整验收时直接跑 full，无需先重复跑专项。页面、扩展和真实官网验收继续按 [ECS2 流程](test-environment.md)执行。

| 模式 | 检查范围 | 数据库 |
| --- | --- | --- |
| `quick` | 前端与扩展 Node 测试、无需数据库和外部验收条件的 Go 用例，允许 Go 复用结果缓存 | 清除测试连接环境，报告跳过数量 |
| `affected` | 根据工作区改动自动选择 Node、Go 包和 billing/relay 相关 MySQL 专项；相关子系统合并为一次测试实例 | 仅在选中的范围需要时启动临时 MySQL |
| `billing` | Go 费用、价格、估算、账单、报价、排名、缓存与请求详情专项 | 临时 MySQL |
| `relay` | Go 站点接入、导入、同步、浏览器协议、路由与排名专项 | 临时 MySQL |
| `route` | Codex 模型路由、渠道健康、Responses 和 Chat Completions 故障切换专项 | 临时 MySQL |
| `full` | 前端、扩展 Node 测试及全仓 Go 回归 | 临时 MySQL |
| `disk` | 与 full 相同，保留原有数据库测试调度，供磁盘持久化和回归对照使用 | 本机独立磁盘服务 |
| `race` | `internal/modelcheck` 整包运行 Go Race Detector，覆盖新增并行用例 | 临时 MySQL |

除 quick 外，Go 测试均指定 `-count=1`。脚本要求实际执行建库测试，非预期跳过、无测试、用例失败或清理异常都返回非零。历史版本二进制、第三工作台、真实 Codex CLI、在线价格和 ECS2 只读验收仍需各自的额外条件。报告列出跳过原因，不能把跳过项计入通过。ECS2 只读验收另用 `./scripts/accept-ecs2.sh`。

### 已确认的存储优化方向（待实施）

2026-12-23 用户确认：临时 MySQL 全量回归不应把 tmpfs 作为硬性条件，后续应允许使用 tmpfs 或磁盘空间。无论存储后端如何选择，每轮仍须使用本次运行独占的临时 MySQL 实例和私有数据目录，禁止回退到常驻测试服务或业务库，并验证退出后的实例与资源清理。具体选择方式和执行入口由后续工单确定。当前脚本行为仍以“运行条件和隔离”中的已实现要求为准。

### 运行条件和隔离

- 使用普通用户、Linux、Python 3.9+、Go 和项目依赖。运行 Node 测试需支持 `node --test`。race 需要可用的 C 编译器和 cgo。
- 临时模式使用本机 `mysqld` 和 `mysql`（已验证 MySQL 8.4），本机运行要求 `/tmp` 是可执行的 tmpfs 且至少剩余 1 GiB。GitHub Actions 使用同一私有实例流程，并显式设置 `MODELCHECK_TEST_ALLOW_NON_TMPFS=1` 允许 runner 的临时文件系统。无需为临时实例运行账号配置脚本。条件不满足时直接失败，不连接其他实例。
- 每轮在私有临时目录初始化独立 InnoDB 实例，禁用 TCP 和 MySQL X，使用独立 Unix socket、随机管理口令并锁定临时实例的初始管理账号。保持每个用例独立的数据库、授权和清理。启动及结束核对实例、库和账号清单。正常退出、失败、SIGINT 或 SIGTERM 时停止临时实例并回收目录。强制杀进程或机器异常退出时需人工复核残留。
- 临时模式允许已核查相互独立的测试并行，默认 `--parallel 4`，可选 1、2、4。多节点竞争、升级回滚及子进程恢复用例仍独立调度。当前工作台按测试进程按需构建一次，显式指定的历史版本和双版本组合继续使用各自的二进制。
- 内存实例不用于验证真实落盘和断电恢复。需要磁盘语义时用 disk，破坏性演练继续按各自的独立实例约定执行。

### 耗时和结果对照

```bash
./scripts/test.sh affected
./scripts/test.sh affected --base origin/main --dry-run
./scripts/test.sh route --parallel 4 --shuffle --report /tmp/modelcheck-route.json
./scripts/test.sh quick
./scripts/test.sh full --parallel 4 --shuffle --report /tmp/modelcheck-run1.json
./scripts/test.sh race --shuffle
```

`affected` 默认比较 `HEAD`，同时纳入暂存、未暂存和未跟踪文件；`--base` 可指定分支基线，`--dry-run` 只打印选择结果。页面或扩展改动只跑 Node 测试，费用/排名和站点同步改动分别选择 billing/relay，公共入口改动扩大到 modelcheck 全包。框架选择规则由 `scripts/test_run_tests.py` 验证，未知的 modelcheck 文件使用完整包和临时 MySQL。

`--shuffle` 随机排列 Go 测试并输出各包种子。`--report` 指向新文件，记录 Go 用例名称、状态、跳过原因和耗时，以及建库授权、启动存储、构建、子进程启动、删库和删除账号的计时。临时实例还统计运行期间 MySQL 的 CREATE TABLE 累计耗时。该数字与启动存储计时存在重叠。父子测试和并行测试耗时也可能重叠，端到端用时以脚本最后一行为准。比较不同配置时先核对用例名和状态，再对比相同环境下多轮耗时中位数。

## 本机磁盘 MySQL 写入测试

`./scripts/test.sh disk` 从现有配置加载专用账号，核对 Unix socket 对端进程是否为本机 mysql 服务，并检查库清单。仅在确认的独立测试服务运行，避免同一实例同时执行其他写入测试。测试结束后核对原有资源。手动执行单项测试时也应遵守以下要求。

1. 检查 `systemctl is-active mysql` 和 `~/.config/modelcheck/mysql-test.env`。终端没有环境变量时先检查已有配置。账号可用时无需重新配置。
2. 在独立 shell 中载入环境文件，清除 `MODELCHECK_ACCEPTANCE_SOCKET`。通过配置中的 Unix socket 核对 `@@hostname`、`@@socket`、`@@server_uuid` 和 `CURRENT_USER()`，确认连接本机测试实例。用 `SHOW DATABASES` 和 `SELECT user, host FROM mysql.user ORDER BY user, host` 记录基线。若包含业务数据库、使用转发 socket 或实例身份不明，停止写入。
3. 以普通用户运行测试。每个 `newTestDatabase` 调用创建随机测试库及账号并注册清理函数。测试结束后对照基线检查新增资源，保留运行之前已有的库和账号。不要按前缀批量清理。

Ubuntu 24.04 本机没有 MySQL 服务时，先使用 `sudo apt-get install -y mysql-server` 和 `sudo systemctl enable --now mysql` 安装并启用。确认服务仅监听本机、默认 socket 连接本机实例且只有系统库，再配置测试账号。MySQL 8.0 客户端可使用 `./scripts/test.sh disk`，不需要把 `/tmp` 挂载为 tmpfs。

### 自动配置测试账号

在仓库根目录运行配置脚本：

```bash
bash scripts/configure-mysql-test-user.sh
```

脚本会使用 sudo 连接本机 MySQL，生成随机密码，配置 `modelcheck_test_admin`，验证普通账号连接，并将测试环境变量写入 `~/.config/modelcheck/mysql-test.env`，权限设为仅当前用户可读写。重复运行会轮换该测试账号的密码。

该测试账号需要在隔离的测试 MySQL 实例中创建和删除数据库及临时账号，也需要为临时账号授权，因此拥有该实例的广泛数据库权限。不要在生产数据库上配置或使用它。

### 运行测试

在项目仓库根目录载入脚本生成的环境变量，再以普通用户运行测试：

```bash
source ~/.config/modelcheck/mysql-test.env
go test ./internal/modelcheck \
  -run 'TestCodexRequestProcessingLockMySQL|TestCodexRequestDetailsWriteIsAtomicMySQL' \
  -count=1 -v
```

需要运行其他 MySQL 集成测试时，载入环境文件后调整 `go test` 的包和筛选参数。测试输出出现 `SKIP` 表示没有实际执行，`PASS` 且未出现 `SKIP` 才表示该测试已运行。

测试要求显式设置 `PELICAN_TEST_MYSQL_USER`，不会回退到 MySQL `root`。只有账号配置脚本需要 sudo，`go test` 始终以普通用户运行。
