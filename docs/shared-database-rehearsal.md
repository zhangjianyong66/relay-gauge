# 共库升级与回退演练

演练使用独立 MySQL、测试上游、合成凭据和回环监听地址。本文保留早期采用数据库备份和恢复的历史验收过程。本次账单升级已确认不做数据库备份或恢复，实际执行请按[账单升级操作手册](billing-upgrade.md)。

## 验证构建与数据库

- 切换前使用旧版单实例构建。该版本支持库身份只读核对，运行期间持有整库工作锁。二进制 SHA-256 为 `1dc712f8918276c0a38994060fea373a68692e98d9bc775c6eba486a65f187ca`。
- 2026-12-10 的本机双进程演练中，A、B 均使用 SHA-256 为 `2a94bd541626a648663e0081bc01d3ea4580a97750a5476386668c3cd6f2d4eb` 的拟部署构建。替换一端时，重新核对两端组合的验收记录。
- 本机演练使用 MySQL 8.4.13。数据库结构指纹按表引擎与排序规则、列类型与约束、索引列顺序计算，独立于库名和行数据。

| 检查点 | 数据库结构 SHA-256 | 备份开始时间（UTC） | SQL 备份 SHA-256 |
| --- | --- | --- | --- |
| 切换前 | `c2777686c8c3028de161f4c5dd17860161884bbef2492092e50f636f4f7a760d` | 2026-12-10 07:59:54 | `1fb981e32553a25255fc1adc7be585e42332c6745e786290cbd460b4d006bf09` |
| 切换后 | `a083ae563482ee1ba78756d852796de70b9c5cde1de5dbd6c2d47cabd37df8b9` | 2026-12-10 07:59:54 | `4226cd686a11fcec8abc31cfbd12686c7e3d2e576468d593e6c58f7484050023` |

## 升级与回退检查

| 阶段 | 核对结果 |
| --- | --- |
| 停写与排空 | 两次停写均暂停新生成、同步和渠道切换。已受理的生成完成，数据库未完成生成计数归零。已领取的同步任务通过原入口回报结果，核对批次完成、活动站点归零、浏览器任务清空。测试 New API 客户端完成已受理的渠道切换后，通过 TLS 测试接口回读渠道 7 处于启用状态，切换前后模型分别为 `gpt-5` 与 `gpt-5-mini`，测试上游核对了凭据和写入次数。 |
| 停止旧服务 | 确认进程退出、整库锁释放且旧账户零会话。旧服务由测试进程直接启动，退出后没有自动重启。 |
| 切换前备份 | 在停写后保存一致的 SQL 备份。主密钥、MySQL 配置和访问密码另存于独立的私有目录。 |
| 单入口升级与第二入口接入 | A 通过库身份核对后执行升级。B 使用错误密钥时核对失败，A 仍可预览历史作品。B 改用原密钥后接入并预览同一作品。两端可读取共享渠道设置，升级前后的库身份密文、分组凭据密文及渠道管理令牌密文一致。新生成向测试上游发送了预期分组凭据。 |
| 退役旧账户 | 保留查询权限，撤销建表、插入和更新权限。新版运行时和新版两端退出后，旧版的只读预检均通过，启动在建表权限检查处失败，直接更新站点的 SQL 也被拒绝。 |
| 新版快照 | 第二次停写排空后，先停 B，A 仍能读取新增作品，再停 A 并备份。将快照恢复至独立库，新版可预览切换前后的作品并读取切换后的默认模型设置。 |
| 完整回退 | 将升级前快照恢复至另一独立库。旧版使用恢复库的身份配置和原主密钥启动，可预览升级前作品并继续生成。回退库可用数据截止于升级前备份，切换后新增作品及配置完整保留在新版快照中。 |

MySQL 撤回库级授权后，既有连接可能继续持有该授权，直到重新选库或重新建立连接。演练在撤权前核对旧账户会话归零，再通过新连接验证失效。SQL 快照、主密钥及凭据配置存放在仓库之外的私有目录。

同一对构建通过双入口生成验收。并发提交同组共用编号，只由首次受理的入口请求上游。两端共用四个执行名额，排队项按受理顺序取得名额。正常停机、强制退出和 MySQL 工作会话中断均释放受影响实例的任务及名额，另一端继续工作。幸存入口可继续生成并重试失败任务，迟到结果无法覆盖已失败的历史。

## 隔离节点实机复验

两台主机各运行一份上述拟部署构建，分别核对二进制 SHA-256。远端验收节点在独立数据目录启动禁用 TCP 的 MySQL 8.4.11。先启动远端验收节点测试入口，再由本机通过 SSH 转发的私有 Unix socket 核对库身份及主密钥并接入。该库的结构指纹为 `a083ae563482ee1ba78756d852796de70b9c5cde1de5dbd6c2d47cabd37df8b9`。所有账号、站点、凭据和上游都是测试数据。

| 操作 | 实测结果 |
| --- | --- |
| 两端同时提交生成 | 两端均收到任务 `3`，仅远端验收节点上游收到一次请求；两个入口均能预览作品。终态后从本地提交得到任务 `4`，仅本地上游收到一次请求。 |
| 已打开的工作台查看更新 | Chromium 145.0.7632.6 加载扩展 1.7.8，分别在隔离测试工作台的受信首页建立独立登录。测试浏览器将这两个首页的请求分别送到本机和远端验收节点的隔离后端，将官网请求送到已登录测试账号的 TLS 模拟站点。 |
| 关闭发起页并跨端接续 | 本机发起批次 `48867ee362d7492d172050e0`，远端验收节点页面自动显示 1/2。关闭本机页后，远端验收节点显示「继续更新」。点击后原批次达到 2/2，先完成的站点保留原结果。模拟官网的完整目录确认旧分组已移除，数据库将其标记为不可用。 |
| Codex 选组与客户端凭据 | 在一个入口切换分组后，两端的模型目录均从测试模型 A 变为 B；轮换后两端接受新 Key、拒绝旧 Key，撤销后两端都拒绝新请求。同一构建还在两台主机各自的隔离网络访问 TLS 模拟上游，实测新请求携带所选组对应的专用 Key，切组前后的凭据标识分别为 `A-id` 和 `B-id`。 |

共享站点锁和三站点并发另用独立 MySQL、两份应用实例及可阻塞的测试上游验证。批量与手动同步按先后等待，分组只创建一把专用 Key。

手动导入、快捷同步和批量更新共用[站点锁](../internal/modelcheck/relay_station_lock.go)。获取锁时记录 MySQL 连接 ID。每次写入前，在持锁连接上串行校验归属并执行事务，断线时由 MySQL 回滚。后台定时检查、浏览器心跳和同一站点的新请求通过连接池中的另一条连接核对持锁 ID 和工作实例锁，避免打断正在保存的分组。其他实例接管后，旧任务不能继续写入。

[延迟回归](../internal/modelcheck/relay_station_lock_test.go)在隔离 MySQL 连接上模拟 30、36、42、55 毫秒读取延迟，逐组同步猫肥 Neko API 的三个测试分组并核对官方报价。另用长事务覆盖多次后台检查，用[断线回归](../internal/modelcheck/relay_sync_shared_test.go)验证在途写入回滚和跨实例接管。

渠道切换用两个上述候选进程、同一 TLS 模拟 New API 和独立 MySQL 8.4.13 实测。后台先写时，另一入口的手动切换在 2 毫秒内收到 HTTP 409，两端回读都是分组 A。手动先切到 B 时，后台恢复后重新检查归属，两个入口都读到 B，测试上游没有收到迟到的 A 配置。

## 2026-12-10 逐模型路由复验

本机与远端验收节点使用同一个独立 MySQL 8.4.11，各运行一份 SHA-256 为 `87761f404a10bc2eaca9c7f6733e16ddbaddad4a5c101a17112f3cc2381880c4` 的候选程序。三个 TLS 测试上游分别核对请求模型、目标地址和分组凭据标识。两个入口共用一把测试客户端 Key。

| 检查 | 两个入口的实测结果 |
| --- | --- |
| 独立路由 | 两端请求 `gpt-5.4` 均抵达 A 组，请求 `gpt-5-mini` 均抵达 B 组。从远端验收节点只将前者改到 C 组后，两端分别命中 C、B，并携带对应分组的凭据。 |
| 轮换 | 从远端验收节点轮换后，新 Key 在两端沿用 C、B 路由。旧 Key 查询目录及请求两个模型均收到 HTTP 401，上游新增请求数为零。 |
| 撤销 | 本机和远端验收节点各自收到在途流的首个文本增量，再从本机撤销 Key。随后向两端发起的新请求均返回 HTTP 401；两个测试上游各自的请求数保持 7。放行在途流后，两端都收到了 `response.completed` 并正常结束。 |

原版仅支持一个全局选组。迁移测试分别从已有数据库配置和旧版配置文件启动，验证原客户端 Key、模型映射和之后的显式选组在重启后仍可用。另用部署候选完成独立库升级与回退演练，升级后的数据库结构指纹为 `3728592bdb0f639f92bcd0e9caa7daad2d11f90f947fe892307f5194b7147c42`。

## 复验

历史演练的旧版不包含在此代码快照中。升级回退用例需要另行提供可信、符合相应迁移前条件的旧版二进制，不能用当前构建代替。

本轮候选二进制使用 Go 1.25.0（linux/amd64）构建。

```sh
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o modelcheck ./cmd/modelcheck
sha256sum modelcheck
```

独立 MySQL 通过 Unix socket 提供给测试进程。按[MySQL 集成测试环境](mysql-test-environment.md)为测试准备专用账号。测试使用 `mysql` 和 `mysqldump`，在该实例创建随机名的库和授权账户。设置 `PELICAN_TEST_BACKUP_DIR` 并指向仓库之外的私有目录时，测试保留两份备份及分开保存的旧配置。运行日志记录备份时间、校验值和结构指纹。

```sh
PELICAN_TEST_MYSQL_SOCKET=/path/to/disposable/mysql.sock \
PELICAN_TEST_MYSQL_USER=modelcheck_test_admin \
PELICAN_TEST_MYSQL_PASSWORD="${PELICAN_TEST_MYSQL_PASSWORD:?请先设置隔离测试账号密码}" \
PELICAN_TEST_WORKBENCH_LEGACY=/path/to/legacy-modelcheck \
PELICAN_TEST_WORKBENCH_A=/path/to/remote-candidate \
PELICAN_TEST_WORKBENCH_B=/path/to/local-candidate \
PELICAN_TEST_BACKUP_DIR=/path/to/private-backups \
go test -count=1 -v -run 'Test(SharedDatabaseUpgradeAndRollback|SharedDatabaseProcesses|GroupGenerationConcurrency|RunResultRequiresOwnerAndRunningStatus)MySQL' ./...
```

渠道管理下线的专项演练从仍支持渠道管理的双入口版本启动，使用同一测试库依次运行旧版、候选版和旧版。演练核对分组、模型清单、凭据密文、生成记录及作品预览，并验证旧版回退后能读取原目标配置。上面的共库升级演练继续检查生成与浏览器同步排空；历史版本的渠道切换实测记录见本页「升级与回退检查」。

```sh
PELICAN_TEST_MYSQL_SOCKET=/path/to/disposable/mysql.sock \
PELICAN_TEST_MYSQL_USER=modelcheck_test_admin \
PELICAN_TEST_MYSQL_PASSWORD="${PELICAN_TEST_MYSQL_PASSWORD:?请先设置隔离测试账号密码}" \
PELICAN_TEST_WORKBENCH_PRE_RETIREMENT=/path/to/modelcheck-before-retirement \
go test -count=1 -v -run '^TestNewAPIChannelRetirementUpgradeAndRollbackMySQL$' ./internal/modelcheck
```

共库行为的回归用例也可在同一独立 MySQL 上运行。真实 Codex CLI 用例另外读取 `MODELCHECK_TEST_CODEX` 指定的可执行文件。

```sh
PELICAN_TEST_MYSQL_SOCKET=/path/to/disposable/mysql.sock \
PELICAN_TEST_MYSQL_USER=modelcheck_test_admin \
PELICAN_TEST_MYSQL_PASSWORD="${PELICAN_TEST_MYSQL_PASSWORD:?请先设置隔离测试账号密码}" \
MODELCHECK_TEST_CODEX=/path/to/codex \
go test -race -count=1 -run 'Test(SharedWorkspaceLogin|SharedCodexRelay|Responses|RelaySyncManagementConcurrency|SharedRelay)' ./...
node --test ./web/*.test.cjs ./browser-extension/*.test.cjs
```
