# 首页统计验收数据构造

`scripts/seed-codex-overview-fixture.py` 只操作本次 `serve` 的本机临时工作台。需要 Linux、Python 3.9+ 和 MySQL 客户端。脚本不启动服务，不发起上游请求，也不创建站点、分组、Key 或账单记录。

## 选择工作台

按[手动调试步骤](test-environment.md#手动调试)在仓库根目录运行 `./scripts/test.sh serve`，保持该终端打开。另开终端进入仓库根目录，将下方占位符替换为启动输出中的 **workspace 目录**，不是实例根目录或密码文件。每次重新启动都要更新路径。

```bash
export RELAYGAUGE_TEST_WORKSPACE='<本次 serve 输出的 workspace 目录>'
python3 scripts/seed-codex-overview-fixture.py status
```

也可在每条命令后加 `--config-dir '<本次 serve 输出的 workspace 目录>'`，显式参数优先。两者都没有时脚本拒绝运行。

每条命令都会检查 `workspace/mysql.json` 和 `workspace/node-id`。实例私有根目录下的 `mysql.sock`、`mysqld.pid`、`data` 与 `workspace` 同级。脚本比对 socket 对端 PID 和所属用户，再在同一 MySQL 会话中核对本机主机名、socket、数据目录、`skip_networking=1` 和 `expected_target` 登记的服务器 UUID、库名、授权账号及 `database_id`。库名和用户名必须相同，格式为 `pelican_test_` 加 16 位小写十六进制字符，账号仅限 `@localhost`。配置缺失或身份不符时停止，不切换到其他实例。不要分享配置、凭据或实际路径。

## 写入与核对

```bash
python3 scripts/seed-codex-overview-fixture.py seed
python3 scripts/seed-codex-overview-fixture.py status
```

`status` 依次显示本组总数、`running`、`success`、`error`、`disconnected` 数量。刚写入时应为 `14 1 10 1 2`。默认 `--run-id homepage`，重复 `seed` 会在事务中替换本组请求。并行验收时为每组指定不同的 `--run-id`，例如 `--run-id range-check`，查看和清理时沿用同一标识。

1. 打开 `serve` 提供的临时工作台，刷新首页。首页「当前节点」按工作台启动时的主机名筛选，不按持久化的 `node-id` 筛选。夹具中 13 条使用本机主机名，另 1 条模拟其他节点。该条开始于约 65 分钟前，用「全部历史」对比「所有节点」和「当前节点」。
2. 核对成功、失败、客户端断开、被中断和处理中样本，检查首字和完整耗时阈值、USD/CNY 估算，以及缺报 Token、缺官方价格、缺分组报价、缓存用量异常的明细。
3. 切换「最近 7 天」「全部历史」和自定义范围，结合 8 天前、约 12 年前的记录检查小时、日、月趋势和请求明细。

## 验收正在请求和当前并发

普通 `seed` 会写入一条 `running` 记录，但首页的当前并发和正在请求列表还需要数据库命名锁。需要真实保持活动状态时运行：

```bash
python3 scripts/seed-codex-overview-fixture.py seed --hold-active 300
```

`--hold-active` 仅用于 `seed`，范围为 1 到 3600 秒。看到持锁提示后检查「正在请求」、当前并发和实时刷新。示例保持 300 秒，也可在夹具终端按 `Ctrl+C` 提前释放。释放锁不会删除样本。

## 清理

```bash
python3 scripts/seed-codex-overview-fixture.py clean
python3 scripts/seed-codex-overview-fixture.py status
unset RELAYGAUGE_TEST_WORKSPACE
```

`clean` 仅按本组完整请求 ID 清理关联数据。确认各组计数归零后，在 `serve` 终端按 `Ctrl+C`，等待临时工作台和实例回收。
