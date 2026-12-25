# MySQL 集成测试环境

按[本机隔离测试约定](test-environment.md#当前结论)，每轮数据库测试只使用本轮创建的私有临时 MySQL。**默认优先 tmpfs，不可用时自动改用私有磁盘临时目录；`disk` 直接选择磁盘。** 改变的只是存储介质，不是实例归属。两种方式都不连接系统 MySQL，不加载旧账号文件，不再使用常驻账号配置脚本。

## 本机自动化回归

在仓库根目录以普通用户执行 `./scripts/test.sh <模式>`。普通需求本机默认运行 `affected`；选测通过且覆盖改动风险时无需重复运行 `full`，由 PR CI 执行完整 Node、Go 和 MySQL 回归。测试编排/基础设施、跨领域大改、数据库或并发核心逻辑，或选测范围无法确认时，本机追加 `full`。浏览器验收与全仓回归分别选取。

| 模式 | 检查范围 | 数据库 |
| --- | --- | --- |
| `quick` | 前端与扩展 Node 测试、无需数据库和外部验收条件的 Go 用例，允许 Go 复用结果缓存 | 不启动 MySQL |
| `affected` | 按改动选择 Node、Go 包或专项；浏览器相关改动自动追加整套 `accept` | 按需启动私有临时实例 |
| `billing` | Go 费用、价格、估算、账单、报价、排名、缓存与请求详情专项 | 私有临时实例 |
| `relay` | Go 站点接入、导入、同步、浏览器协议、路由与排名专项 | 私有临时实例 |
| `route` | Codex 模型路由、渠道健康、Responses 和 Chat Completions 故障切换专项 | 私有临时实例 |
| `full` | 全部 Node 和 Go 包，不运行浏览器 | 私有临时实例 |
| `disk` | 与 `full` 相同，用于磁盘持久化和耗时对照 | 强制使用私有磁盘临时实例 |
| `race` | `internal/relaygauge` 整包运行 Go Race Detector | 私有临时实例 |
| `db-traffic` | [双节点流量计量与配对回放](db-traffic.md)，不复用常驻服务 | 独占私有临时实例，窗口内禁止其他客户端操作 |
| `accept` | 自动运行整套本机浏览器验收 | 临时工作台和私有临时实例 |
| `serve` | 手动调试，按 `Ctrl+C` 清理，详见[操作步骤](test-environment.md#手动调试) | 临时工作台和私有临时实例 |

除 `quick` 外，Go 回归使用 `-count=1`。选中数据库回归时，必须确认建库用例实际执行。非预期跳过、无测试、用例失败或清理异常均应返回非零。单独运行 `go test ./...` 成功不代表数据库用例已运行。历史版本、性能基准、真实 CLI 等条件跳过须单列，不能计入通过。在线价格只按[独立授权流程](test-environment.md#外部访问边界)执行。

### 临时实例存储介质

`full`、专项、`race`、`accept` 和 `serve` 默认优先选择满足执行权限和空间要求的 tmpfs。tmpfs 初始化失败或超时后，脚本会改用本次运行独占的磁盘临时目录。`disk` 始终强制选择磁盘临时目录，用于持久化与耗时对照，不连接常驻 MySQL。两种方式均使用相同的随机账号、Unix socket、实例身份核验和清理流程；没有安全可用的临时目录时直接失败。

### 运行条件和隔离

- 需要 Linux、Python 3.9+、Go 和项目依赖。Node 测试需支持 `node --test`；`race` 还需要 C 编译器和 cgo。数据库测试需要本机 `mysqld`、`mysql` 和可写、可执行、至少剩余 1 GiB 的本地临时目录；备份恢复演练还需要 `mysqldump`。不要求启动系统服务或配置常驻管理员。
- 每轮在私有临时目录初始化独立 InnoDB 实例，禁用 TCP 和 MySQL X，使用独立 Unix socket 和随机管理口令。启动及结束核对实例身份、数据库和账号清单。私有实例不能安全创建或身份不符时直接失败，不切换到已有实例。
- `newTestDatabase` 为每个用例创建随机数据库、授权账号并登记清理。建删库、账号变更、权限撤销和破坏性迁移仅限可丢弃的独占实例。共库演练所需的多个进程只共享本轮测试库，见[复验说明](shared-database-rehearsal.md#复验)。
- 已核查相互独立的测试可并行，Go 用例默认 `--parallel 8`，资源受限时可显式指定 1、2 或 4。多节点竞争、升级回滚及子进程恢复用例仍独立调度。当前工作台按测试进程按需构建一次。只有 `full` 读取显式指定的历史版本、工作台组合、演练备份目录和真实 CLI；`affected` 即使选中全仓回归也不继承这些设置。
- 正常退出、失败或收到中断信号时停止临时实例并回收目录。强制杀进程或机器异常退出时人工复核本轮残留，不按前缀批量清理。内存实例不能验证实际落盘；`disk` 也不等同于断电恢复演练。

### 耗时和结果对照

同一块磁盘上建议逐轮运行 `full`、`disk` 和 `race`，固定相同并行度做介质对照（默认 `--parallel 8`）。多轮并发适合检查实例隔离，但会争用磁盘，耗时不宜用作单轮性能基线。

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

并行度调整的实测依据及同并行度对照见[测试框架基线](test-framework.md#2026-12-24-issue-282-并行度优化验收)。
