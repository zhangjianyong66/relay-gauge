# 模型指纹旁证隔离验收 · #265

2026-12-25 UTC，审查修复代码冻结于 `5fea328`（起点 `9770e4b`）。**集成负责人实测 `affected`、`full`、`race` 三轮均通过。** 浏览器使用模拟 API，不替代浏览器直连评分整链；未进行真实付费采样、生产验证或模型身份判定。保持默认关闭。

## 最终集成回归

基线 `5fea328`，默认并行度 8。三轮各自使用隔离临时磁盘 MySQL，`create_database` 均非零，`status`、`cleanup` 均为 `pass`。Go 计数包含子测，按轮列出，不跨轮相加。

| 命令 | 耗时 | Go 范围与结果 | Node | 浏览器 |
|---|---:|---|---|---|
| `./scripts/test.sh affected --base 6e640b8` | 333.965 秒 | 自动选中 `./...`，1014 通过、11 条件跳过 | 327/327 | `accept` 通过，逐条确认 1366、390、320 px 日志 |
| `./scripts/test.sh full` | 349.183 秒 | `./...`，1014 通过、11 条件跳过 | 327/327 | 不含浏览器 |
| `./scripts/test.sh race` | 494.892 秒 | 仅 `internal/relaygauge`，564 通过、11 条件跳过，未报告数据竞态 | 不含 | 不含浏览器 |

每轮 11 项条件跳过均为外部 CLI 5、历史二进制 3、基准 2、在线价格 1。E2 的 5 个 `refusal` 子例在三轮中均逐项通过。

## 复现与隔离

Linux x86_64，Go 1.25.7、Node 24.24.0、Python 3.13.5、Playwright 1.55.0。使用已缓存依赖和[本地测试环境](test-environment.md)，在 `5fea328` 干净树清除外部可选测试配置，按顺序复现三轮集成回归：

```bash
unset GOTOOLCHAIN RELAYGAUGE_LIVE_PRICE_TEST RELAYGAUGE_TEST_CODEX PELICAN_TEST_BACKUP_DIR
unset PELICAN_TEST_WORKBENCH_{A,B,C,LEGACY,PRE_STREAMING,PRE_RETIREMENT}
export GOPROXY=off PYTHONDONTWRITEBYTECODE=1
./scripts/test.sh affected --base 6e640b8
./scripts/test.sh full
./scripts/test.sh race
```

以下是同一环境下的定向复测命令，不计入上表：

```bash
go test -count=1 ./internal/fingerprint ./internal/openai -run 'Client|Score|Stream|Package|Cancel|Responses'
go test -count=1 ./internal/relaygauge -run 'Test(PackageRejects|CalibratedPackage|ApprovedUncalibrated)'
node --test --test-name-pattern='旁证' web/generation_ui.test.cjs
PYTHONPATH=scripts python3 - <<'PY'
import os, subprocess, run_tests as run
env = run.test_environment(os.environ, 'affected')
with run.database('affected', env, {}):
    subprocess.run(['go', 'test', '-count=1', '-v', '-race', '-run', 'Fingerprint', './internal/relaygauge'], env=env, check=True)
PY
```

测试不回退到常驻数据库。双服务整链自建回环上游、两个临时配置与独立登录会话，启动当前服务二进制，正常关闭或等候被中断实例退出，临时目录按测试生命周期清理。报告不附截图或原始日志。

### 修复与定向复测记录

- 历史基线 `b50438d`：三视口 `accept` 通过；`affected` / `full` 均仅迟到用量用例失败。`88565b7` 的四包定向复测已通过。旧结果不作为新版本的浏览器或全量结论。
- 本轮 `a8021a3` 集成反馈：定向竞态测试 116 项通过，仅 `TestFingerprintResultPartialSampleCosts` 失败。`fc2c79e` 把第二题缓存计数从显式零改为缺失，保留断言；随后 `-run Fingerprint` 覆盖含非 MySQL 在内的 71 项（含子测）通过。跨包校准用例自 `31382c2` 起在 `internal/relaygauge`，`internal/fingerprinttest` 只提供合成夹具。
- `5fea328` 对应代码：`internal/fingerprint`、`internal/openai` 上述定向测试及 10 个旁证页面单测通过。`TestGenerationFingerprintRelayParityMySQL` 12 个场景均通过（非竞态运行 23.47 秒）。`internal/relaygauge` 单包 `-race -run Fingerprint` 通过 85 项（含子测，无跳过，209.036 秒），含服务整链 19 个边界子例、同流量对照和非 MySQL 用例；临时磁盘 MySQL 清理通过。

## 固定输入

Dubias Go SDK `v0.4.1-0.20261222115550-567fb2bf8c38`，源快照 `567fb2bf8c381a30f5871a7311babc1530cb7492`。下表为测试代码预置的独立校验值，不从待验包读取信任根。合成包只有测试意义，模拟审核和回放标志并非真实发布批准；构建器变更时须复核摘要。

| 标识 | SHA-256 | 用途 |
|---|---|---|
| `dubias-fixed-zh-en-zh-v1` | `73c3976a80e38d3a68aca3182ea92c21c0b618e12cb86f684f58d3ad8443489c` | 固定顺序，期望 296 / 311 / 327 |
| `synthetic-calibrated` | `d81047b0f7bd0e61a0775c276de39f719bb0c75863559e5325664717204fd130` | A，合成校准 |
| `synthetic-ranking` | `b6341b37654891dcaef19c700cccf9cbb6e3fbc3f8d67ca874fc6b68403e3084` | B，明确批准仅排名，无校准数据或绑定 |

## 用例与证据

E0–E8 主证据为 `TestGenerationFingerprintEndToEndMySQL`：使用已建可评审作品，经登录后的 HTTP 处理器提交，真实共享库调度，回环模拟 Responses 流，当前程序的 `fingerprint-score` 子进程调用固定 SDK，再从另一入口读历史。非浏览器驱动，未用模拟执行器代替评分。以下次数只计旁证采样，不计状态轮询。

| 编号与预期 | 注入与实际结果 | 判定 |
|---|---|---|
| E0 默认关闭 | 未激活时提交返回 400，上游 0 次；停用后两入口均拒绝。 | 通过 |
| E1 串行、费用单列 | A、B 各 3 次，题序和参数逐次核对，峰值 1，无重试。解析及评分分别为 296/310/327、296/311/327。每题合成输入 100（缓存 40）、输出 50，单价每百万 1/0.5/5，倍率 2，每题 0.00066、合计 0.00198 USD。历史保留包与题集摘要。 | 通过 |
| E2 失败即停 | `http` 首题 503 仅 1 次；`failed`、`disconnect`、`truncated` 第二题失败、断流或截断各 2 次，均为 error，无排名。缺用量时该题及总费用未知；截断有用量，合计 0.00132 USD。另有 5 个足量数字与拒答共存子例，见下。 | 所列路径通过 |
| E3 解析与形态 | 首题超过 128 KiB、空答、混杂仅 50 个数各 1 次即停。162、163/171、163/172/179 分别第 1、2、3 题失败；163/172/180 成功；326 只取 296。三答递增时采样完成但 SDK 拒绝，未留部分排名。 | 通过 |
| E4 响应名 | 三题稳定不同名可排名且标差异；第二题变名 2 次即停；三题缺失均标未知。 | 通过 |
| E5 库外高分、校准 | 人为偏置首位高分仍为 `not_in_reference`、请求名排名 -1。A、B 均按序返回全部 89 项；A 有概率，B 首位及全体无概率。`TestPackageRejectsCalibrationMismatch` 重算包摘要后，未批准、缺校准、坏绑定、坏绑定改标仅排名、有校准改标仅排名均未通过 SDK 自检。 | 通过 |
| E6 版本与历史 | 单票不切换，全票激活 A 再 B；B 排队期间回退到原摘要的 A，出队仍用 B。单节点、双节点重启后同版首票均仅就绪 1；双重启时两端新单均 400，第二票才恢复。撤销 B 后再次激活被拒；停用并移除临时 B 检测器后两版历史可读。 | 整链所列路径通过 |
| E7 幂等与队列 | 跨入口重复提交同编号；跨作品复用 400、同组竞争 409。异组排队、错作品取消 404、排队取消零采样。回拨排队记录到 5 分钟截止，零新增采样。独立生成槽另见 `TestGenerationFingerprintIndependentSlotsMySQL`。 | 所列路径通过，非墙钟等待 |
| E8 取消与中断 | 第二题在途跨节点取消，2 次后停止，无排名。分别在第二题、首题到达时中断受理工作台，对端均记录 `send_unknown`、无排名、合计空；次题中断仍保留首题 0.00066 USD。重启重送原提交同编号，两次中断合计只到达 3 笔。 | 整链及下述竞态专项通过 |
| E9 评分进程故障 | Linux `TestClientScore*` 覆盖默认 5 秒、短截止、取消、坏协议、输入输出边界、回显与故障回收；`TestClientVerifyReapsChild` 覆盖自检子进程。普通中转同场结果见下。 | 子进程边界及同场专项通过，非真实 SDK 内存预算 |
| E10 页面与评审 | `5fea328` 的 `affected` 自动运行 `accept`，1366、390、320 px 逐项通过：默认折叠、当前路线与费用提示、取消和再次发起、切换与评审跳转、迟到结果不抢焦点、历史回看及无横向溢出。1366 px 另验不发起旁证的通过与不通过评审。页面单测覆盖旧排名精确匹配或标未知、结构化中断及两种旧描述。 | 三视口模拟 API 与页面单测通过，非浏览器直连评分整链 |
| E11 主线隔离 | 无普通流量的双服务整链中工作台状态前后一致，普通中转、人工结论、自动生成目标和残余活动运行数均为 0。另用非零普通流量做开关及故障对照，见下。 | 静态与活动流量对照通过 |

### 拒答、复核与时序

- `TestGenerationFingerprintEndToEndMySQL` 的 `refusal-delta`、`refusal-done`、`refusal-part`、`refusal-item`、`refusal-completed` 分别注入增量、结束、内容片段、输出项及最终响应嵌套拒答。第二题已给足 311 个数字，仍判 `refused`，每例恰 2 笔、无第三题、无排名；保留两题合计 0.00132 USD，拒答正文标记未命中。
- `TestFingerprintReleaseAllNodesAndRollbackMySQL` 和 `TestFingerprintReleaseRevokeAndRecheckMySQL` 验证回退重新投票、已撤销版本不可回退或再激活。回退目标必须与该版本原登记摘要相同；撤销按摘要覆盖所有同摘要版本，换名也不能再启用。A、B 本身摘要不同，同摘要别名规则依据发布控制实现，不将 A、B 当作别名测试。
- `TestFingerprintReleaseFrozenQueueAndMidSampleMySQL` 分别验证包损坏、撤销、停用、切换以及绑定不可用、凭据轮换、凭据缺失。合法切换沿用冻结包，目标失效不续题。`TestFingerprintReleaseVerificationAllowsCancelMySQL` 挂起自检子进程，取消在解除闸门前返回。
- `TestFingerprintCancelAfterPreflightMySQL` 在预检后由对端提交取消，屏蔽本地上下文取消仍是零请求。`TestGenerationFingerprintBufferedSSECancelMySQL` 在回环 HTTP 已读到含用量的 SSE 帧后暂停交付，对端取消后仍记 0.0005 USD，未采纳正文或排名。没有收到的用量不推测。
- `TestGenerationFingerprintLateUsageMySQL` 另用回调分批补输入、输出、缓存。前两项到达时第二题及合计仍未知；缓存到达后合计 0.001 USD，重复投递无增量，取消终态不变。
- `TestFingerprintSamplerTimesOutOnlyAfterSixtySecondsWithoutStreamBytes` 和 `TestFingerprintSamplerHeartbeatCannotExtendTotalLimit` 使用 Go 虚拟时钟与流式管道：首题 118 秒完成、次题最后心跳后 60 秒无流超时；每 50 秒心跳仍在整轮 5 分钟停止。未用真实墙钟等待 5 分钟。

### E9/E11 同流量对照

`TestGenerationFingerprintRelayParityMySQL` 每例重建相同初始夹具：两个共库节点、两组普通中转候选、一个单独的采样组。普通请求走进程内 `/v1/responses` 处理器，按固定代理节点选择回环测试传输；模拟 CLI 请求头，不执行真实 CLI，不验证真实代理隧道或外部账单。各场景对同一组预期逐项断言，不比较随机编号或墙钟耗时。

| 场景 | 旁证侧观测 | 普通流量 |
|---|---|---|
| `disabled` | 拒绝新单，零采样 | 2 笔成功 |
| `healthy` | 3 次采样，真实 SDK 子进程给出 89 项仅排名，估算 0.00198 USD | 2 笔成功 |
| `hang`、`cancel`、`crash`、`nonzero`、`overflow`、`broken`、`memory`、`wrong-package`、`missing`、`duplicate` | 每例 3 次采样后由测试专用子进程接收评分输入。故障或取消无排名，已知 0.00198 USD 保留，进程已回收；对照完成后换新提交再采 3 次，正常评分成功。 | 首笔完成时评分进程仍存活，第二笔在终态后成功 |

12 个场景的普通请求都命中同一预期组、路由位置 1、同一逻辑固定代理；每笔估算 0.00033 USD，合计 0.00066 USD。渠道统计为 1 组、2 请求、2 成功、缓存样本 2、缓存率 40%。排名中未选组在前（申报倍率、0 笔），选中组在后（估算倍率 33/31、2 笔）。触发一次自动检查后仅选中组新增 1 个成功自动作品，普通组通过、采样组不通过的人工结论均保留。

故障注入只在测试二进制生效。首笔普通请求发生在替身读完评分输入后、放行具体故障之前；它证明评分在途时服务仍可用，不声称普通请求恰与内存峰值重合。`memory` 仅对替身子进程设置 64 MiB 地址空间限额，持有 16 MiB 后申请 80 MiB 被拒。进程历史峰值 RSS 在非竞态和竞态两轮分别为 28,728 和 81,492 KiB；峰值并不只统计设置限额后的阶段，不能将其当作 SDK 内存预算。此限额不是生产资源配置。

脱敏断言检查 HTTP 返回、旁证表错误及结果/价格/参数/路线字段、工作台进程日志，未命中合成密钥、认证头与 Cookie 标记、回答片段、错误标记或流事件原文。仅为指定标记和字段的检查，不是全盘、浏览器存储或进程内存取证。

## 兼容性与产品边界

[设计记录](model-fingerprint-design.md)的历史公开回放为 178/180（98.89%），2 组不完整，状态及 Top-3 对齐。[离线研究](../.trellis/research/dubias-model-detection.md)另载公开 178 组加既有 3 组，共 181 × 89 = 16,109 项顺序一致，分数与适用概率最大绝对差 `1.69e-14`、`3.22e-15`，低于 `1e-9`，精简前后 Go 结果一致。仅核对历史记录；未用原始固定包和 TypeScript 基准独立重放公开 15,842 项，不把合成包当作原版回放。

该实验验证工程行为，不测识别准确率，也不能据新请求判定作品来源。真实渠道对照、费用预算、人工审核和生产启用均须另行授权。
