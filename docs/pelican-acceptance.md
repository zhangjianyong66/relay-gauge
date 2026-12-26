# 自动鹈鹕整合验收（#353 / #369）

按父规格顺序核对 #355–#368 合入后的行为。使用合成数据、私有临时 MySQL、模拟上游、可控时间和隔离 Chromium；次数指模拟上游实际收到的尝试，不代表真实账单。使用说明：[设置、升级和费用](relay-stations.md#自动鹈鹕测试) · [选路与放行](codex-cli.md#全局质量策略) · [恢复](relay-stations.md#自动恢复计划) · [通知](relay-stations.md#站内通知)。

## 逐项证据

Go 用例位于 `internal/relaygauge`，表中省略 `Test` 前缀和适用的 `MySQL` 后缀。`QualityOverride` 特指浏览器子测试 `TestLocalWorkspaceMySQL/QualityOverride`，不是同名功能的后端测试。

| 项 | 实测结果 | 复核入口 |
| --- | --- | --- |
| A1 | 通过：首笔未结束即生成；阻塞生成或未评审不阻塞业务。首笔失败仍可生成，不计数。 | `PelicanFirstUseParallel`、`PelicanChangedCooldownAfterFailedFirstUse` |
| A2 | 通过：23:58 到次日 00:02 不测；08:00 成功，补评不延后 10:00 到期。闲置至 15:00 才在首笔测一次。 | `PelicanRollingValidity`、`PelicanIdleExpiryWaitsForFirstRequestAt1500` |
| A3 | 通过：站点、分组、模型隔离；成功终态去重，工具后续请求另计；排除非业务、其他客户端和失败类，冷却外达标即测。 | `PelicanCountTerminal`、`AutoPelicanCodexClients`、`PelicanCountFirstRequestAcrossRestart` |
| A4 | 通过：08:05 达 200、08:10 达 400，08:15 不空测，08:20 只补一次。自动和手动开跑后新增 30，成功余 30，失败或超时余 430。 | `PelicanCountSnapshot`、`PelicanCountCombinedReasons` |
| A5 | 通过：连续过关 2→3、5→6，乱序评审、不过关重置、关闭降频；最大阈值四倍差一不测。待评审仍累计，可因过期触发，解除限制后复核。 | `PelicanReviewSlowdown`、`PelicanMaximumSlowdown`、`PelicanReviewPending` |
| A6 | 通过：重试 0/3/10 最多尝试 1/4/11 次，成功即止，失败或超时只结算一次。退避 5/15/30/60/60 分钟，不空测；手动不重试，成功清退避。 | `AutoPelicanGeneratesHistoryAndNotification`、`PelicanBackoffAcrossEntries`、`PelicanBackoffIgnoresEarlierUsage`、`PelicanBackoffManualAndRecovery` |
| B1 | 通过：双入口 8 笔并发全计，指纹占组期间过期与数量合为一份，释放只测一次。手动成功取消，失败复核。 | `PelicanQueueSharedExpired` |
| B2 | 通过：跨入口最多 4 个生成，同组串行，指纹独立名额但同组互斥；P0–P3、同级先到先执行、每 10 分钟提级且不抢占。 | `PelicanQueuePriority`、`AutoPelicanSerializesAndDeduplicatesModels`、`GenerationFingerprintIndependentSlots` |
| B3 | 通过：执行前复核取消或延后，闲置超过 30 分钟只清普通需求，保留进度。未开跑只接管一次，中断记失败不重放。 | `PelicanQueueIdle`、`PelicanQueueInvalidGroup`、`PelicanQueueRecheckOnTakeover`、`PelicanDemandSurvivesSubmittingEntry`、`PelicanDemandInterruptedAfterStart` |
| C1 | 通过：三策略核对真实选中目标；人工不过关可切换过关备选，未评历史、待评和生成失败不冒充结论。在途和顺序不变，关闭自动测试仍选路。 | `CodexRouteQuality`、`CodexRouteQualityHistory` |
| C2 | 通过：单个或全部不过关、过关备选冻结时质量暂停；与技术不可用的 503 提示不同。两次暂停合并一条，点击定位模型行。 | `CodexRouteQuality`、`CodexRouteQualityPauseNotification`、`SiteEgressNoRoute`、`QualityOverride` |
| C3 | 通过：15/30/60/120 分钟，默认 30；跨入口、重启不延期、到期和提前结束。过关优先，放行不绕过技术限制，不改判定或计划。 | `CodexRouteQualityOverride`、`CodexRouteQualityOverrideDurations`、`CodexRouteQualityOverridePriority`、`CodexRouteQualityOverrideRevoke`、`PelicanReviewAndRestore` |
| D1 | 通过：09:00 判不过关，09:30 开始，09:32 最终失败，零流量 09:37 再测，09:39 再失败，09:54 才开始第三次。 | `PelicanRecoveryTechnicalSteps` 的 `retry-three`、`retry-zero` |
| D2 | 通过：第二次 09:38 成功，09:40 判不过关，10:40 可再测。连续人工不过关分别等 30/60/120 分钟。 | `PelicanRecoveryTechnicalSteps` 的 `second-success`、`PelicanRecoveryHumanSteps` |
| D3 | 通过：排队不扣、双入口开跑只扣一次，复核开关、路由、冻结及待评状态。不自动开第四次，重试 3/0 时最多尝试 12/3 次。 | `PelicanRecoveryQueueRecheck`、`PelicanRecoveryTechnicalSteps`、`PelicanRecoveryQuotaAfterRestart` |
| D4 | 通过：第三次成功等评，过关结束，仍不过关或最终失败才报耗尽。手动复测、流量、重启或重开不补额度，确认重启计划恢复 3 次。 | `PelicanRecoveryTechnicalSteps`、`PelicanRecoveryHumanSteps`、`PelicanRecoveryManual`、`PelicanRecoveryQuotaAfterRestart`、`QualityOverride` |
| E1 | 通过：旧时间与数量模式、开关和零重试，双入口 09:00 升级。继承 08:00 成功，不分摊 190/200；09:10 不补测，10:00 只测一次。重复迁移保留进度。 | `PelicanUpgrade` 的 `time-17`、`requests-200`、`requests-211` |
| E2 | 通过：保留请求、费用、作品、待评与人工历史；继承降频，旧失败不引入退避或批量恢复。新装严格、升级仅提醒，预览影响后确认切换。 | `PelicanUpgradeHistoryOnly`、`PelicanUpgrade`、`CodexRouteQualityPolicy`、`CodexRouteQualityUpgrade`、`web/codex_routes_ui.test.cjs` |
| E3 | 通过：页面及接口边界、共享设置；累计 150 时阈值 200→100，保存不测，下笔复核。冷却和有效期从原成功起算；关闭撤销排队，重开不补算、不空测。 | `AutoPelicanSettingsShared`、`AutoPelicanThresholdAndToggleKeepProgress`、`AutoPelicanWaitsForSlotsAndCancelsQueued`、`PelicanCountSettings`、`PelicanChangedCooldownAfterFailedFirstUse`、`PelicanFirstUseParallel`、`web/generation_ui.test.cjs` |
| F1 | 模拟通过：独立订阅、测试发送、签名及脱敏失败回显；同一暂停事件对照站内编号、扩展通知和机器人文字链接，无图片上传。服务端独立发送，失败不阻断业务或检测。 | `FeishuTestSend`、`FeishuSafeFailures`、`FeishuFailureAndRestart`、`FeishuSharedDelivery`、`QualityOverride` |
| F2 | 通过：09:01 首轮、09:16 仅活跃且最新未评时补一次，无第三轮。已读不取消；跨设备评审、作品替代、停用、改间隔和关闭均复核。 | `ReviewReminderAfterRead`、`ReviewReminderLatestActiveWork`、`ReviewReminderRescheduleAndDisable`、`PelicanReviewAndRestore` |
| F3 | 通过：手动成功默认仅站内，自动重试不逐次报，暂停合并，耗尽显示最后结果和入口；多入口同轮同渠道不重复发送。 | `ReviewSubscriptions`、`AutoPelicanGeneratesHistoryAndNotification`、`FeishuSharedDelivery`、`PelicanRecoveryTechnicalSteps`、`QualityOverride` |
| G1 | 模拟通过：正式扩展 ZIP，拒绝及授予权限，订阅、机器人和补提醒保存回显；前台抑制，后台或关闭工作台仍提醒。 | `scripts/accept-desktop.py`、`scripts/accept-quality-override.py` |
| G2 | 通过：双会话三分类、登录返回、已读未评、跨组合连续评审、历史可评和同步移除；双入口另验评审后到期不催办，放行到期仍可正常转发。 | `scripts/accept-review.py`、`PelicanReviewAndRestore` |
| H1 | 通过：Node、Go、隔离 MySQL、浏览器、整包及定向竞争检测。首次失败、复跑及条件跳过见下表。 | [本机环境](test-environment.md#选择命令) |
| H2 | 隔离边界通过；真实飞书群送达、操作系统桌面弹窗均**未授权、未实测**，须另行人工验收。 | `scripts/accept-desktop-fixture.py`、`QualityOverride`、`FeishuSharedDelivery` |

## 回归记录

以已合入的 `ccb9374` 为 `affected --base` 基点。核对预选范围包含工作台和 Responses 两个 Go 包、全套 Node、隔离 MySQL 与 `accept`。Go 数含子用例，不跨轮累加。

| 命令或范围 | 结果 |
| --- | --- |
| `./scripts/test.sh affected` | 通过：Node 343，Go 832，条件跳过 12。新增整合测试另选测 3/3 通过。 |
| `accept`（由 `affected` 执行） | 通过：评审中心、正式扩展、线路以及独立 `QualityOverride` 子测试均实际执行。 |
| `./scripts/test.sh full` | 复跑通过：Node 343，Go 1168，条件跳过 7。含本机 Codex CLI 0.180.0 对模拟上游的 5 项测试。 |
| `./scripts/test.sh race` | `internal/relaygauge` 整包复跑通过：Go 670，条件跳过 12，未报数据竞争。 |
| 额外定向 `go test -race -count=1 ./internal/relaygauge`（按用例筛选） | 通过：另开隔离库，启用 `RELAYGAUGE_TEST_INTERPOLATE=1`，89 个顶层用例，含子用例 153 项，无跳过。 |

各轮临时 MySQL 清理复核通过。`full` 跳过旧版本二进制升级回滚 3 项、性能基准 3 项及在线价格 1 项，不含 E1/E2 的旧库夹具。仅 `full` 指定 `RELAYGAUGE_TEST_CODEX`，故 `affected` 和整包 `race` 另跳过 5 项 CLI 用例。表中引用的 55 个后端用例在最终 `full` 和整包 `race` 中均通过。

定向筛选：`-run '^Test(Pelican|AutoPelican|CodexRouteQuality|Feishu|Review|BrowserNotifications|GenerationFingerprint|GenerationModelFingerprint|SiteEgressNoRoute)'`。队列接管子测试另覆盖预处理和插值两种模式。

首轮 `full` 和整包 `race` 各有同一项失败：`TestSharedRelayBrowserLeaseResumeAndKeyRecoveryMySQL` 断开模拟站点会话后立即尝试取锁，返回未就绪，未报数据竞争。该测试与站点锁代码不在本次改动内，未改断言；原用例独立复跑普通 12/12、带 `-race` 20/20 通过。保留间歇性风险，未确认根因。

**后续追溯（#379）**：`KILL CONNECTION` 返回不代表旧会话已释放站点锁。在隔离 MySQL 中让批量写入停在提交前，断线后立即手动接管，失败时 `IS_USED_LOCK` 仍指向原会话，并非后台续租抢回。测试改用独立连接阻塞获取一次同名锁并核实释放，再执行原有的单次非阻塞接管断言；产品取锁行为不变。[交接回归](../internal/relaygauge/relay_sync_shared_test.go) 同时覆盖正常释放等待在途写入、断线回滚和旧心跳失效。用 `./scripts/test.sh mysql-repeat TestSharedRelayBrowserLeaseHandoffMySQL --count 5 --statistics` 对照，未加屏障时 5 轮均命中原断言，加屏障后 5 轮均通过。

此前参数插值和出口提示问题以 `CodexRouteQualityInterpolatedOverview`、`PelicanQueueRecheckOnTakeover/interpolated` 和 `SiteEgressNoRoute` 复核。本轮复现质量暂停通知误入检测记录，修正为定位「模型与接入」对应行后，实测从暂停到放行、提前结束、查看耗尽结果及确认重启均通过。

## 整体审查修复专项

### 历史作品的时间精度

在 UTC 环境运行 `TestPelicanUpgradeHistoryOnlyMySQL`，旧排序把 `07:59:59.999999999Z` 舍入到 `08:00:00Z`，与 `09:00:00+01:00` 并列，误选了编号更大的旧作品。修复后原升级用例只返回后一时刻的作品。`TestPelicanPendingWorkPrecisionMySQL` 另核对跨秒、同秒相差 1 纳秒，以及不同时区和小数位数表示同一时刻时按编号倒序。两项在 UTC 隔离 MySQL 的预处理和参数插值模式下均通过。

### 双入口与通知

以下为 `67a6f63` 之后的定向验证，不计入前述历史数字。涉及数据库的用例使用隔离 MySQL，分别运行预处理和参数插值模式；双入口共享临时库，模型请求、飞书接收端及扩展通知均使用模拟对象。

| 审查项 | 负对照与修复后结果 | 代表用例 |
| --- | --- | --- |
| Spec 3、4、5 | 原先出口不可用会阻断调度，恢复扫描前开跑失败仍剩 3 次。修复后健康组合先跑，受阻需求保留待接管；普通与到期恢复合并开跑一次，失败剩 2 次。 | `PelicanQueueLocalExit`、`PelicanRecoveryQueueRecheck/local-exit`、`PelicanRecoveryDueAtClaim` |
| Spec 2、7、8；Standards 1、2、6 | 复现桌面双发、跳过未提交编号、旧分页在评审后仍发出。修复后双入口合计认领一次，较小编号提交后按序取回，已评审作品不再催办。 | `BrowserNotificationsSharedClaim`、`BrowserNotificationsCommitGap`、`FeishuStalePage`、扩展前台游标测试 |
| Spec 9 | 原先只订阅次要原因会漏发。过期和请求量同时命中、仅订阅请求量时，桌面和机器人在首轮与补提醒各收到一条，编号对应。 | `PelicanMergedSubscriptions` |
| Spec 1 | 无通知记录的历史作品原先不在待评审列表。升级后仅补最新待评审作品，不补推桌面通知，保留已有记录。 | `PelicanUpgradeHistoryOnly`、`PelicanUpgrade` |
| Spec 6 | 不同出口原先使同一暂停出现两条异常。修复后不同入口及连续不过关共用一次提醒，过关后新作品不过关可再次提醒。 | `CodexRouteQualitySharedPause`、`CodexRouteQualityOverride` |
| Standards 3、4、5 | 注入设置缺失、通知写入受限，复现快照误报和告警缺少请求关联。修复后事件关联到原请求、无原始错误文本，模拟业务 400 与质量暂停 503 不变；选路复用验证结果后渠道切换和凭据回归通过。 | `CodexRequestSecondaryFailures`、`CodexModelRouteWritesAndAvailability`、`CodexOrderedChannelsSkipFrozenPrimary` |
| Standards 7、8 | 设置校验重构前后均通过省略、空值、未知字段和范围检查。复现等待列表与订阅文案不一致后，统一工作台用词，并以同一事件清单核对扩展和飞书。 | `AutoPelicanSettingsAPIValidation`、`PelicanValiditySettings`、`PelicanReviewSettings`、`FeishuSubscriptionEvents` |

`node --test web/generation_ui.test.cjs web/codex_routes_ui.test.cjs browser-extension/desktop.test.cjs` 通过 85 项。关键修复合并后再次按两种数据库模式定向复测通过，临时 MySQL 实例、库和账号清单复核通过。以上不代表真实外部送达或最终整套回归；修复后的 `affected`（含 `accept`）、`full`、整包及定向 `race` 由集成阶段另行验证。
