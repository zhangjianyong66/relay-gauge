# Dubias 如何检测模型

## 当前结论

- **许可（已核对，2026-12-24）**：固定快照 `567fb2bf8c381a30f5871a7311babc1530cb7492` 的根目录声明 MIT License；仓库将参考数据放在项目内，未发现单独数据许可证或再分发限制。因此项目内参考数据可按 MIT 使用和再分发，须保留上游版权与许可证声明。该结论不等于生产启用批准。
- **已确认（2026-12-25）**：GitHub Issue 的验收条件核验通过后，应将对应复选框勾选；关闭工单或在评论中报告通过，不替代清单勾选。#260 的清单已按其关闭验收记录补齐。

## 研究范围

本文基于 `Ikaleio/dubias` 仓库在 **2026-12-23** 可见的源码快照，commit `567fb2bf8c381a30f5871a7311babc1530cb7492`。重点追踪一次在线检测如何从提示词得到候选模型排序，并单独说明可选的分词器探测。核心实现位于 `shared/`，CLI、网页和多语言 SDK 复用相同的挑战、解析和评分逻辑。

## 结论摘要

Dubias 不是通过模型自报名称、模型列表接口或单个标准问答来验证身份。它要求被测模型各自输出约 300 个、范围为 1–355 的整数，利用模型在数字取值分布和序列组织上的稳定差异生成指纹，再对照参考库为已收录模型排名。

在线一次默认有三道随机挑战。三条有效回答先经过“是否像语言模型序列”的形态筛选，再用离线训练、冻结并与参考库绑定的排名器评分。三条有效回答可启用前四候选重排和参考库内置信度；较少回答在宽松模式下只能得到部分排名。结果表达的是“在当前参考库中谁最相似”，不能证明真实身份，库外模型也会被迫排出一个最近候选。

另有可选的分词器探测：请求短文本并读取 API 的输入 token 用量，通过与分词器参考库比对，辅助核对填写的模型声明。它检测的是 tokenization 计数，不是模型行为，也不参与数字指纹排名或置信度。

## 端到端流程

```mermaid
flowchart TD
    A[生成随机挑战] --> B[调用被测 API]
    B --> C[提取最长有效整数序列]
    C --> D{回答数量和形态合格?}
    D -- 否 --> E[不评分或返回部分结果]
    D -- 是 --> F[频率、位置、末位和序列特征]
    F --> G[冻结排名器对参考模型打分]
    G --> H[三答齐全时重排前四]
    H --> I[可用时计算库内校准概率]
    J[可选 tokenizer 探测] -.独立旁证.-> K[与模型声明核对]
    I --> L[展示排序和限定范围的置信度]
```

### 1. 挑战生成

`shared/challenge-browser.js:12-16,398-415` 每轮随机挑选互不重复的题目长度（292–332），并从多语言模板中随机选语言和措辞。题目让模型对每个位置分别凭“第一反应”选 1–355 的整数，明确禁止计数、规律序列和外部工具。三条回答来自各自独立挑战，用不同长度和语言模板降低固定提示词或固定输出长度造成的影响。

参考样本不是用这组三道在线随机题采集，而是通过固定的 36 道入库挑战建立；其中 12 种提示环境各 3 道。见 `docs/content/docs/principles/index.mdx:21-25`。因此参考数据有明确采集设计，线上则用随机题取样后与参考回答统计比较。

### 2. 请求与取样

`shared/detect-request.ts:24-39,75-88` 根据配置拼接 Responses、Chat Completions、Anthropic Messages 或 Gemini 端点；`shared/completion-request.ts:28-36,54-94` 构造各协议认证头和请求体。默认流式，解析各协议的文本事件；CLI/SDK/Web 的外围入口略有差别，但评分核心共享。

每条回答单独维护状态、耗时、首字节时间、返回模型 ID、响应 ID 和错误。请求有独立超时和取消信号；响应拒答、上游错误、无效 JSON/SSE、未正常结束都会失败。宽松流式模式在收到足够整数后可截断采样。CLI 可对失败样本重试，重试复用该挑战，失败尝试保留（`cli/detect.ts:19-43`）。在线一轮内部最多并发数由配置控制，所有挑战结束后才评分（`shared/detect-run.ts:92-122`）；多轮按顺序运行（同文件 `124-163`）。

### 3. 解析和有效回答门槛

`shared/fingerprint-core.js:6-30` 从文本解析 1–355 范围内的整数；字母会切断整数段，最后保留最长的一段。对于答得超过要求数量的模型，排名只使用前 `expected_count` 个整数，以对齐参考回答切片。每条样本至少要有 `max(80, ceil(0.55 * expected_count))` 个有效整数，约 300 个数的题至少需要 165 个；不足的回答不参与评分（`shared/detect-request.ts:62-63,270-274`）。

若没有有效回答则不评分。宽松模式可用 1–2 条生成部分排序，但没有置信度；严格模式和正式完整评分要求三条有效回答（`shared/detect-run.ts:66-83`、`shared/shared-detector.ts:169-206`）。

### 4. 序列形态门控

完整排名前先判断序列是否具有参考库语言模型回答常见的跳跃形态。实现计算：

- lag-1 自相关；
- 相邻数字绝对差不超过 20 的比例；
- 间隔 1、2、3 个位置的数字对绝对差不超过 20 的比例。

三条回答分别计算后取中位数。若三项中位数**都**高于阈值 `-0.23`、`0.05`、`0.08`（无重排的旧模型兼容路径第三项为 `0.07`），就判为 `not_model`，不给排序。也就是说，需要三个“非模型样”信号同时出现才拦截。代码及阈值在 `shared/shared-detector.ts:120-145,161-188`；文档说明前两个阈值来自参考环境分组样本的 99.5% 分位数，见 `docs/content/docs/principles/ranking.mdx:7-13`。

这只是形态筛选：通过不等于证明由语言模型产生，未通过也只表示不符合参考库模式。程序生成或排序、洗牌的数字可能被拦截，但不能据此做来源认证。

### 5. 指纹特征

每条回答转成两类基础特征（`shared/fingerprint-core.js:33-37,74-107`）：

1. **总体数字频率**：统计 355 个数字各自出现次数，按 `alpha=0.5` 平滑后开平方，形成 Hellinger 嵌入。
2. **局部位置与末位频率**：把序列分成四段，每段统计 16 个数字区间的分布；另统计末位数字 0–9，共 74 维。

完整排序器还提取位置核和序列依赖特征，例如不同滞后下的相关/跳幅、转移分布及局部覆盖率。参考文档将这部分概括为 751 维的位置/顺序判别特征（`docs/content/docs/principles/ranking.mdx:29-38`）。这些统计捕捉的不只是“模型常选哪些数字”，还包括数字在回答前后段的分布以及连续选择之间的关系。

### 6. 候选模型评分和重排

`data/shared_detector.bin` 携带冻结的参数、每个模型的参考特征和可选校准参数；`shared/shared-detector.ts:10-25,60-64` 将其标为 `shared-detector-v2`，要求其 `built_at`、模型 ID 和回答数与参考库完全匹配，不匹配就拒绝评分。

底层频率排名由三部分合成：前 128 个数的 LDA、与候选参考序列的 7 近邻距离、扣除提示环境干扰后的中心/模板相似度；位置/顺序 LDA 再与频率分数混合。具体共享评分入口见 `shared/shared-detector.ts:99-117`；训练方法和公开权重解释见 `docs/content/docs/principles/ranking.mdx:15-42`。

三条回答都有效时，排名前四的候选会进入额外重排：比较分布、次序、重复情况、局部变化和跨回答一致性，通过岭回归修正这四名的初排分数，其余候选保持原分数（`docs/content/docs/principles/ranking.mdx:44-58`）。部分回答只做初排。

### 7. 排名与置信度如何解释

候选按最终排名分数降序显示。若冻结检测器中的校准参数仍与当前检测器、参考库和模型顺序绑定匹配，系统对全体库内候选的分数做温度 softmax；否则只给排序、不出概率（`shared/shared-detector.ts:79-97,189-206`）。文档说明校准参数通过留环境的交叉验证拟合（`docs/content/docs/principles/ranking.mdx:60-70`）。

这里的概率是**闭集分配**：只在已收录候选之间合计为 100%，它不包含库外模型。最高排名或高概率都不等于身份已证实。官方 README 也明确说明库外模型可能让另一个模型排第一，并建议固定参数、多轮重复和结合其他证据（`README.zh-CN.md:37-44`）。

## 可选的分词器探测

分词器探测是另一条独立流程，默认关闭。它不看模型生成的数字，而用 tokenizer bank 中的短文本包在固定前后缀之间，另发一个不含探针文本的 baseline。读取各请求的输入 token 数后，用 `probe - baseline` 抵消聊天模板、系统提示等大致固定的隐藏 token 开销（`docs/content/docs/principles/tokenizer.mdx:7-17`、`shared/tokenizer-probe.ts:64-69`）。

参考库包括 62 个分词器类别和 72 条探针文本。算法在三类假设之间做贝叶斯更新：精确已知类别、已知类的未收录近亲、完全无关的未收录分词器。观测噪声按离散拉普拉斯混合建模，并对 baseline 附近 ±3 token 的隐藏开销边缘化（`shared/tokenizer-posterior.ts:7-35,103-169`）。算法用成对 Bhattacharyya 重叠度贪心选下一批最能区分当前候选的探针；至少 4 条探针后，概率达到 0.99、收益低于 `1e-4` 或达到默认 20 条上限时停止，再重复 baseline 检查隐藏开销是否漂移（`shared/tokenizer-posterior.ts:222-279,336-342`、`shared/tokenizer-probe.ts:81-131`）。项目文档据此估算连 baseline 在内平均约 12 个短请求，最大约 22 个（`README.zh-CN.md:32-34`、`docs/content/docs/web/index.mdx:43-50`）。

最终 `exact`、`related` 或 `unknown` 判定可与填入模型名的分词器映射核对。映射核对概率 ≥0.9 为一致、≤0.1 为不一致，其余不确定（`shared/tokenizer-posterior.ts:281-333`、`docs/content/docs/principles/tokenizer.mdx:71-83`）。结果仅作旁证，不改变整数指纹排名和置信度。限制包括：多个模型共享分词器、中转服务可能本地估算用量、未收录分词器可能与已知类极相似、上游不报 usage 或篡改计数；因此它不能单独确认模型身份（`docs/content/docs/principles/tokenizer.mdx:81-105`）。

## 数据、运行位置与记录

网页检测是纯前端：提示词生成、请求后的本地分析和排名在浏览器侧完成，参考库作为静态资源下载；网页不把检测回答写回参考库（`docs/content/docs/web/index.mdx:7-9`）。CLI/SDK 同样加载参考库和冻结检测器后在本地评分。参考数据的采集和入库是另一套离线流程，README 概述为 `fpd sample`、`fpd enroll`、`fpd retrain`（`README.zh-CN.md:30-35`）。

CLI 可保存检测 JSON，报告含挑战、样本、轮次分析和可选 tokenizer 观测；API key 不写入 tokenizer 报告（`shared/tokenizer-probe.ts:48-61`、`cli/detect.ts:115-137`）。网页的 API Key 发给用户所填 API 或所选代理，具体连接方式见 `docs/content/docs/web/index.mdx:52-58`。检测历史是否持久化由使用端决定；核心评分库本身是纯分析，不会替用户维护上游渠道或模型身份记录。

## 可靠性边界

- 数字偏好会随提示词、语言、服务参数、推理设置和模型版本变化；项目用随机在线题与多环境参考数据缓解，但不能消除此影响。固定参数并多轮重复更有解释力。
- 排名只覆盖当前参考库。未知模型总能获得库内相对靠前者，候选相近也会造成误判。
- “不像模型”门控只按序列统计形态判定，不能证明来源真实性。
- 分词器证据只说明 tokenizer 计数是否与声明相容；同 tokenizer 多模型复用，不能推出模型本身。
- 官方原理页披露了排名和 tokenizer 模拟评估方法/结果，但这些是项目自有评估；不能代替在具体中转站、具体参数和目标模型上的复测。

## 公开留出样本离线预实验（2026-12-23）

**结论：值得做小规模直连对照，但不能据此上线或认定渠道换模。** 复现实验使用本文固定快照，不调用真实渠道。每个标签只有两个题组，不能替代[已约定的三轮实采](../spec/guides/relay-detection.md#模型指纹旁证实验2026-12-23-首批完成)。

在 Dubias 根目录用 Bun 1.2.18 执行 `bun holdout/evaluate.ts --output holdout/replay-1`，更换输出目录复跑，除生成时间外结果一致。与快照内报告相比，评估脚本哈希不同，但样本、题集、参考库和评分器哈希相同，分组预测和名次一致。评估器未发现参考样本 ID、有效回答文本或提示词精确重合；这不证明测试集从未用于调参。

按 `groups[].samples[].id` 关联 `holdout/samples.jsonl` 的 `sample_id`。严格首次要求三题均有 `attempt=1` 且实际 `format=responses`，失败仍计入分母；上游 `first_pass` 取最早留存记录，另含 4 组从第 2 次才有记录的样本。命中只表示与规范化标签一致。

| 口径 | 有效回答 | 可排名组 | 首位命中 / 计划组 |
|---|---:|---:|---:|
| Responses 严格首次 | 49/60 | 15/20 | 14/20 |
| 相同 20 组，采用上游筛选或补采结果 | 60/60 | 20/20 | 19/20 |
| 全协议最早留存记录 | 391/540 | 109/180 | 101/180 |
| 全协议筛选或补采后 | 534/540 | 178/180 | 166/180 |

- 严格首次的 10 个原标签中，7 个两组都能排名，6 个两组首位一致。5 个无排名组分别涉及额度耗尽（2）、限流（1）和输出未完整结束（2）。仅看可排名组的 14/15 会忽略这些失败。15 个可排名组的总用量中位数为 3,782 token，三题耗时之和中位数约 61 秒，不是本项目实测时延或报价。
- `gpt-5.4` 第一组命中，第二组首位为 `deepseek-v4-pro`、原标签第 77；后者更换两题提示词并限定供应商后，首位变为 `kimi-k3.2-flash`、原标签第 4。补采结果不能解释为单纯重试的收益。
- 另取退库标签的 Chat 样本，每题选最早有效回答。`openpangu-2.0-flash` 两组均指向 `mimo-v2.6-flash`，库内概率分别为 81.4% 和 86.8%。稳定的高分候选也可能与来源标签不同；此例不用于估算库外误报率。

## 本地 RelayGauge 代理实测

2026-12-23 实验记录：用户指定通过本地 RelayGauge 的 Responses 代理测试 `gpt-6.3-astra`，直接使用本文快照中配套的特征库和冻结评分器。**本轮不训练模型，不把实测回答写回参考库。** 这是一项单渠道重复性测试，不是官方直连基线。

- `data/unified_reference.jsonl` 提供来源与原始参考回答；`data/unified_bank.json` 含 89 个候选，其中目标模型有 108 条回答、31,747 个有效数字，来自标为 `openrouter/openai` 的 `low`、`xhigh`、`max` 三批，各 36 条。三个档位合并为一个候选，排名不能反推实际推理强度。
- 用同版 `data/shared_detector.bin` 与 `shared/shared-detector.ts` 的 `analyzeSharedOutputs` 严格评分；只传回答文本和预期数量，评分后才与请求标签比较。已核对参考文件哈希、库与检测器兼容性，未裁剪为单模型库。库与检测器的 SHA-256 分别为 `1968cc40427d4f6b437c7630975fe60e58eb010bd53ae15e325bf34eaaae7899`、`3910a6041914fdcee18b55bbd7e210a1d59164087365d81e934023549a8b0a82`。
- 每轮复用预先固定的三题，依次要求 296、311、327 个整数；独立流式请求，`reasoning.effort=low`、`max_output_tokens=4096`、`store=false`，串行、不重试。逐条核对 RelayGauge 请求记录中的分组、出站路线、用量与估算费用。使用普通代理，因而本次采样会计入普通中转统计；这不是待实现的独立旁证入口。

| 轮次 | 有效整数数 | 第一候选 | 库内概率 | 三题耗时合计 | 估算费用（USD） |
|---|---|---|---:|---:|---:|
| 1 | 296、311、327 | `gpt-6.3-astra` | 99.82% | 66.57 秒 | 0.00494620 |
| 2 | 296、311、327 | `gpt-6.3-astra` | 96.93% | 69.23 秒 | 0.00498540 |
| 3 | 296、310、327 | `gpt-6.3-astra` | 99.43% | 65.89 秒 | 0.00433440 |

9 次请求均正常完成，记录显示分组与出站路线一致。第三轮第二题比要求少一个整数，但有正常结束事件且达到解析门槛，未补采。输入 2,010、输出 9,788 token，合计耗时约 202 秒，RelayGauge 估算费用 0.014266 USD，非站点实际账单。九条回答互不完全相同，离线重算与首次评分一致。

三轮第二、第三候选均为 `gpt-6-astra`、`gpt-6.2-astra`。同一评分器另行回放 `gpt-6.2-astra` 的两组公开留出样本，两组均以 6.2 为首、6.3 为次（最早仅留存第 2 次尝试）。这不是同渠道双模型对照。上述结果支持继续使用现成库做旁证实验，但不能确认上游实际身份、跨渠道区分度或对库外模型的误报率。

## Go SDK 离线评分兼容性（2026-12-23）

**固定快照的 Go SDK 可直接复用评分算法。** 本次离线实验未新增模型请求。短时子进程方案随后已接入服务，参见[设计](../../docs/model-fingerprint-design.md)与[合成数据隔离验收](../../docs/model-fingerprint-acceptance.md)；后者不构成下述固定样本的重新回放。

- 在仓库外以 Go 1.25.7、`CGO_ENABLED=0 GOOS=linux GOARCH=amd64` 和本项目已有的 `klauspost/compress v1.18.5` 构建静态试验程序。用 `replace` 指向固定快照的 `sdk/go`，给 `lmfpd.Load` 的 `Sources` 显式传入唯一一个本地目录，使用 `Analyze(outputs, true)`。空配置会联网并可能后台刷新，`Detect` 会自行发请求，均不适用。SDK 加载时检查库与检测器配对，但不代替发布包哈希校验。
- 以 `groups[].samples[]` 的 `id + selected_attempt` 关联留出记录，取 `complete=true` 的 178 组（另 2 组无完整回答），再加上文实采的 3 组。只传 `text` 和 `expected_count`，与 Bun 1.2.18 下 `analyzeSharedOutputs` 的完整库结果对照。181 组 × 89 个候选的顺序全部一致；16,109 个分数与库内概率的最大绝对差分别约 `1.69e-14`、`3.22e-15`。这不是模型识别准确率。
- 核对原始参考文件哈希和完整库后，按原顺序保留 `built_at`、`models[].{id,display_name,family,family_name,response_count}`，紧凑 JSON 索引为 10,189 字节，搭配不变的 `shared_detector.bin`（13,127,708 字节）。精简前后 Go 结果一致。无需运行时加载原始参考文件；检测器仍含重排参考序列，不能据此认定可自由分发。发布时需同时追溯原库和派生索引。
- 使用精简包、`GOMAXPROCS=2`，每组新开一个试验进程，181 组可评分样本的耗时中位数 119 ms、最大 378 ms，峰值 RSS 中位数 82.5 MiB、最大 85.7 MiB；同一进程连续处理这些组及 3 个异常用例时，默认并行度下峰值约 257 MiB。仅为本机评分程序观测，未测实际服务或 ECS2。
- 缺答和无有效整数均为 `unscorable`，三题均递增为 `not_model`。改动候选回答数会拒绝加载；单独破坏校准绑定时两版均保留排序、隐藏概率。后者是绕过外部完整性检查的实验，不是发布包被改动时的降级策略。
- **计数差异**：固定第一题要求 296 个数，保留另外两答，将第一答换成从 1 开始的连续整数。两版在 162 个时均拒绝，163 个时均接受。但 `sdk/go/lmfpd.go` 的 `Analyze` 会先清空不达标文本，导致诊断把 162 记作 0；应在调用前用 `ParseNumbers` 保留真实解析数。TS 核心完整排名时省略 `decision`，Go 明示 `scored`，比较时按实际结果归一。

## 主要一手来源

以下链接固定到本次分析的源码 commit，行号按该快照核对：

- [简体中文 README](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/README.zh-CN.md)
- [挑战生成](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/challenge-browser.js#L398-L415)
- [整数解析与基础特征](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/fingerprint-core.js#L6-L107)
- [请求处理与接受门槛](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/detect-request.ts#L62-L63)
- [检测轮次编排](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/detect-run.ts#L66-L163)
- [排名、形态门控、校准](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/shared-detector.ts#L99-L206)
- [排名原理文档](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/docs/content/docs/principles/ranking.mdx)
- [分词器探测原理](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/docs/content/docs/principles/tokenizer.mdx)
- [探针调度与后验](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/shared/tokenizer-probe.ts)
- [Go SDK 本地加载与网络刷新](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/data.go) · [严格评分入口](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/lmfpd.go#L188-L211) · [候选重排缓存](https://github.com/Ikaleio/dubias/blob/567fb2bf8c381a30f5871a7311babc1530cb7492/sdk/go/rerank.go#L12-L102)
