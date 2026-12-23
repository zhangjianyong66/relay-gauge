# 首页统计验收数据构造

`scripts/seed-codex-overview-fixture.py` 用于在 ECS2 浏览器验收库中写入一组隔离的首页统计数据，覆盖首页常见页面状态。脚本只接受 `${MODELCHECK_BROWSER_TEST_DATABASE}` 数据库、`${MODELCHECK_BROWSER_TEST_DB_USER}@localhost` 账号以及本机配置中记录的 ECS2 MySQL 实例；默认通过 SSH stream-local socket 连接 ECS2，禁止连接生产库。

## 写入、查看和清理

在仓库根目录执行：

```bash
source deploy/load-config.sh
python3 scripts/seed-codex-overview-fixture.py seed
python3 scripts/seed-codex-overview-fixture.py status
python3 scripts/seed-codex-overview-fixture.py clean
```

默认隔离前缀是 `codex-fixture-overview-homepage-`。`seed` 会先清理同一 `--run-id` 的旧数据，因此可以重复执行；`clean` 只删除该前缀的数据，不清空测试库中的站点、分组、连接或其他请求。需要并行保留多套数据时使用不同的标识：

```bash
source deploy/load-config.sh
python3 scripts/seed-codex-overview-fixture.py seed --run-id range-check
python3 scripts/seed-codex-overview-fixture.py clean --run-id range-check
```

脚本会自动读取 ECS2 服务主机名，构造当前节点和另一个节点的请求，动态生成相对当前时间的记录，包含成功、失败、客户端断开、被中断和处理中请求，覆盖首字耗时与完整耗时的绿/黄/红阈值样本、缺报 Token、缺官方价格、缺分组报价、缓存用量异常、USD/CNY 估算、最近 7 天、8 天前和 12 年前趋势数据，可验证小时、日、月粒度及全历史覆盖。

## 验收正在请求和当前并发

普通 `seed` 会写入一条 `running` 记录，但首页的当前并发和正在请求列表还需要数据库命名锁。需要真实保持活动状态时运行：

```bash
source deploy/load-config.sh
python3 scripts/seed-codex-overview-fixture.py seed --hold-active 300
```

命令会保持活动请求锁最多 300 秒。浏览器验收完成后按 `Ctrl-C`，脚本会释放锁并退出；数据仍保留，最后执行 `clean`。如果只需检查历史状态，不要使用 `--hold-active`。

## 推荐验收顺序

1. 先运行 `seed`，打开 ECS2 工作台并刷新首页。
2. 检查「所有节点」和「当前节点」的实时指标、平均耗时、样本明细、趋势、估算费用及四类费用原因下钻。
3. 切换「最近 7 天」「全部历史」和自定义范围，确认趋势桶完整、粒度变化和请求明细范围一致。
4. 使用 `--hold-active` 重新构造并检查「正在请求」、当前并发和实时刷新。
5. 结束后运行 `clean`，再运行 `status` 确认请求数为 0。

脚本不会发起真实上游请求，也不会创建站点、分组、Key 或账单记录。若使用本机独立 socket 验收，可用 `--current-node` 显式指定服务主机名。验收失败时先保留数据和截图，完成排查后再清理。
