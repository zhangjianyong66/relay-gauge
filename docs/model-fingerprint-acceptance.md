# 模型指纹旁证隔离验收 · #265

2026-12-25 UTC，最终定向复测基线 `88565b7` 加本报告同提交的改动。**合成数据的服务整链通过；不是全部验收通过。** 浏览器另用模拟 API；未进行真实付费采样、生产验证或模型身份判定。保持默认关闭。

## 复现与隔离

Linux x86_64，Go 1.25.7、Node 24.24.0、Python 3.13.5、Playwright 1.55.0。使用已缓存依赖和[本地测试环境](test-environment.md)，清除外部可选测试配置。可在包含本提交的干净树执行：

```bash
unset RELAYGAUGE_LIVE_PRICE_TEST RELAYGAUGE_TEST_CODEX PELICAN_TEST_BACKUP_DIR
unset PELICAN_TEST_WORKBENCH_{A,B,C,LEGACY,PRE_STREAMING,PRE_RETIREMENT}
export GOPROXY=off PYTHONDONTWRITEBYTECODE=1
go test -count=1 ./internal/fingerprinttest ./internal/fingerprint ./internal/dubiaspackage
PYTHONPATH=scripts python3 - <<'PY'
import os, subprocess, run_tests as run
env = run.test_environment(os.environ, 'affected')
with run.database('affected', env, {}):
    subprocess.run(['go', 'test', '-count=1', '-v', '-run', 'Fingerprint|Package|Client|Fault|Score', './internal/relaygauge', './internal/fingerprinttest', './internal/fingerprint', './internal/dubiaspackage'], env=env, check=True)
PY
./scripts/test.sh full --parallel 4
./scripts/test.sh accept
```

核实 MySQL 用例确实运行而非跳过。各轮使用项目脚本创建的独占临时磁盘 MySQL，实例、库和账号清单复核通过；不提供常驻库回退。测试自建回环上游、两个临时配置与独立登录会话，启动当前服务二进制，正常关闭或等候被中断实例退出，临时目录按测试生命周期清理。未保留截图或原始日志。

- `b50438d`：`accept` 并行度 8、22.59 秒，三条指纹视口结果均通过。`affected` / `full` 并行度 4，Go 分别通过 541 / 968 项，各跳过 11 项（外部 CLI 5、历史二进制 3、基准 2、外部服务 1），均仅 `TestGenerationFingerprintLateUsageMySQL` 失败，清理通过。
- `88565b7`：合入 `62d57cc`、`4c01fdc` 后重跑上述四包定向命令通过，整链 8.29 秒、14 个边界子例全部通过；五项发布控制、迟到用量和五项评分故障测试通过。新基线未重跑 `affected`、`full`、`race` 或浏览器，不沿用旧基线作为最终全量结果。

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
| E2 失败即停 | `http` 首题 503 仅 1 次；`failed`、`disconnect`、`truncated` 第二题失败、断流或截断各 2 次，均为 error，无排名。缺用量时该题及总费用未知；截断有用量，合计 0.00132 USD。 | 通过 |
| E3 解析与形态 | 首题超过 128 KiB、空答、混杂仅 50 个数各 1 次即停。162、163/171、163/172/179 分别第 1、2、3 题失败；163/172/180 成功；326 只取 296。三答递增时采样完成但 SDK 拒绝，未留部分排名。 | 通过 |
| E4 响应名 | 三题稳定不同名可排名且标差异；第二题变名 2 次即停；三题缺失均标未知。 | 通过 |
| E5 库外高分、校准 | 人为偏置首位高分仍为 `not_in_reference`、请求名排名 -1。A、B 均按序返回全部 89 项；A 有概率，B 首位及全体无概率。`TestPackageRejectsCalibrationMismatch` 重算包摘要后，未批准、缺校准、坏绑定、坏绑定改标仅排名、有校准改标仅排名均未通过 SDK 自检。 | 通过 |
| E6 版本与历史 | 单票不切换，全票激活 A 再 B；B 排队期间回退 A，出队仍用 B 并成功。撤销后不可再激活；停用并移除临时 B 检测器后两版历史可读。损坏与执行中停用另见 `TestFingerprintReleaseFrozenQueueAndMidSampleMySQL`。 | 整链所列路径通过 |
| E7 幂等与队列 | 跨入口重复提交返回同一编号；跨作品复用 400、同组竞争 409。异组排队、错作品取消 404、排队取消零采样。独立生成槽另见 `TestGenerationFingerprintIndependentSlotsMySQL`。 | 整链所列路径通过 |
| E8 取消与中断 | 第二题在途时跨节点取消，2 次后停止，第一题费用保留、总额未知，无排名。首题中断受理进程，对端记未知错误；原节点重启重复提交仍为原编号，仅 1 次。`TestGenerationFingerprintLateUsageMySQL` 另用回调重复补报第二题用量，仅计费一次，终态不变。 | 所列通过；未验真实长时超时和流传输层迟到竞态 |
| E9 评分进程故障 | Linux `TestClientScore*` 用替身子进程验证挂起（默认 5 秒、短截止、取消）、崩溃、非零退出、坏协议、超限、回显及内存压力（地址空间 64 MiB，拒绝分配 80 MiB）。故障无结果、错误脱敏、子进程已回收，后续恰好 256 KiB 输出可评分。 | 进程边界通过；非真实 SDK 内存预算，未做故障同场普通中转探针 |
| E10 页面与评审 | `scripts/accept-browser.py` 在 1366、390、320 px 验证默认折叠、费用提示、取消、再次发起、历史版本、切换与迟到结果不抢焦点、评审跳转和无横向溢出。1366 px 另完成不发起旁证的通过与不通过评审。 | 模拟 API 通过，非浏览器直连评分整链 |
| E11 主线隔离 | 前后工作台状态相等；普通中转记录、人工检测结论、自动生成目标和残余排队/运行数均为 0。 | 通过静态对照；未做相同活动流量下的选组、代理、排名和自动生成开关对照 |

脱敏断言检查 HTTP 返回、旁证表错误及结果/价格/参数/路线字段、工作台进程日志，未命中合成密钥、认证头与 Cookie 标记、回答片段、错误标记或流事件原文。仅为指定标记和字段的检查，不是全盘、浏览器存储或进程内存取证。

## 兼容性与产品边界

[设计记录](model-fingerprint-design.md)的历史公开回放为 178/180（98.89%），2 组不完整，状态及 Top-3 对齐。[离线研究](../.trellis/research/dubias-model-detection.md)另载公开 178 组加既有 3 组，共 181 × 89 = 16,109 项顺序一致，分数与适用概率最大绝对差 `1.69e-14`、`3.22e-15`，低于 `1e-9`，精简前后 Go 结果一致。仅核对历史记录；未用原始固定包和 TypeScript 基准独立重放公开 15,842 项，不把合成包当作原版回放。

该实验验证工程行为，不测识别准确率，也不能据新请求判定作品来源。真实渠道对照、费用预算、人工审核和生产启用均须另行授权。
