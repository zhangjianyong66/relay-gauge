# GPT-6.3-Astra 能力基线与诊断

## 基线范围

RelayGauge 的 Responses 目录快照从 Codex CLI `0.179.0` 和 `0.180.0` 的固定源码目录提取。重建脚本核对源文件 SHA-256，再筛选 `gpt-6.3-astra` 的模型提示、工具模式、上下文、截断和图像等字段。更新版本或哈希时，先检查源目录差异，再更新快照和测试。来源及 Apache-2.0 许可见 `internal/responses/catalog/NOTICE` 与 `LICENSE`。

Astra CLI 目录基线中，`context_window` 为 272000，`max_context_window` 为 872000。默认自动压缩阈值为工作窗口的 90%，即 244800 tokens；客户端 `auto_compact_token_limit` 可覆盖此默认值，RelayGauge 无法读取该本地配置。CLI 目录将稳定档和兼容档工具输出截断上限设为 10000 tokens，实验档仅对已审核 Astra CLI 版本提高为 20000 tokens。目录只在请求带有已审核的 `client_version` 时提供版本专属能力。

RelayGauge 在模型目录请求时输出 `responses.context_capabilities` 结构化诊断，分别记录工作窗口、最大窗口、客户端默认压缩阈值及工具输出上限，并标注压缩阈值属于客户端侧默认推导值。它不代表实际生效阈值，因为 CLI 本地配置可能覆盖。`.codex/hooks/session-start.py` 的 4000 字符上限只约束项目启动上下文注入；超限会在运行诊断中标记，并保留 guidelines 与 ready 段。运行中的 MCP/工具输出裁剪及自动压缩仍由 CLI 执行，服务端不能改写已经执行的裁剪过程。

合成 CLI 重试测试独立运行，显式设置 `request_max_retries = 0` 与 `stream_max_retries = 0`。请求阶段返回合成 HTTP 503、以及流发送 `response.created` 后提前断开的场景中，测试检查 CLI 均只发出一次 Responses 请求并以失败结束。该结论只适用于临时配置控制的 Codex CLI。RelayGauge 的每条请求记录有自己的请求编号，但目前不记录客户端重试计数或跨尝试关联，因此不能单靠服务端请求记录审计一个工具副作用的重试次数。工具与多代理组合测试分别计数编辑调用、读取调用、`spawn_agent` 调用和子代理请求。完整 `TestAstraCLI` 已通过请求级 fixture 校验 `low`、`medium`、`high`、`xhigh`、`max`、`ultra`、`persistent` 和未设置配置。

在 Codex CLI `0.179.0` 中，unset 的 `model_reasoning_effort` 会让 CLI 省略请求中的 `reasoning.effort` 字段，按选中模型目录的默认值处理。稳定目录声明 `default_reasoning_level=high`，因此该目录下的合成上游观测到 high；测试另将合成目录默认值改为 medium，确认 unset 会继续省略字段。配置值 `persistent` 则会实际发送 `reasoning.effort=disabled`，不随目录默认值变化。两者属于不同契约，不能把字段缺失解释成 disabled，也不能把目录默认值当作显式请求字段。该结论来自合成上游捕获的请求字段，适用于本节测试的 CLI 版本与 Astra 目录，不推断其他版本的解析行为。

超时测试分别覆盖首字前网络等待、流式空闲、总时限和客户端断开。Codex 合成 provider 配置将流空闲容忍设为 4 分钟，高于 RelayGauge 的 3 分钟空闲时限；HTTP 集成测试通过短暂 Go `WriteTimeout` 后延迟发送 Responses 终态，确认动态写截止时间不会截断该流。

能力档位由 `MODELCHECK_CODEX_CAPABILITY_PROFILE` 选择：未设置及未知值回退 `stable`，`experimental` 只对已审核目录版本（0.179.0、0.180.0）补充版本专属字段，`compatible` 不声明 Astra reasoning/verbosity 能力。稳定档 HTTP 回归验证默认 high reasoning、medium verbosity；代理 HTTP 回归实际检查合成上游收到的 `reasoning.effort=high` 和 `text.verbosity=medium` 未被改写。此项证明 RelayGauge 的目录和透传行为，不证明真实 CLI 在所有设置下均发送这些字段。

实际请求以观察到的上游请求为准。客户端 `reasoning.effort`、`text.verbosity`、模型 slug、图像 detail、工具定义和工具结果回传均在合成测试上检查。RelayGauge 不替客户端补写推理强度，也不根据目录值推断上游实际使用的推理预算。

## 复现命令

验证快照来源和转换结果：

```bash
python3 scripts/codex-catalog.py
```

运行目录与代理单元测试：

```bash
go test -count=1 ./internal/responses
```

使用已安装的 Codex CLI 对 loopback 合成上游运行纯文本、推理强度、图像、工具调用及多代理用例：

```bash
MODELCHECK_TEST_CODEX="/path/to/codex-binary" go test -count=1 -run '^TestAstraCLI$' ./internal/modelcheck
```

将变量指向 Codex CLI 可执行文件。若 `command -v codex` 返回依赖用户环境的启动脚本，应改用它启动的实际二进制。测试使用临时 `CODEX_HOME`、合成 Key、合成图像和临时工作目录。上游 fixture 只在内存检查请求字段，不保存完整请求或响应正文。测试失败信息不打印认证值、完整请求体或工具参数。

2026-12-23 使用 Codex CLI `0.179.0` 运行合成端到端验收。独立的纯文本和请求/流重试场景通过，其中请求阶段合成 HTTP 503、以及 `response.created` 后提前断流，在关闭重试时各只产生一次 Responses 请求。`TestAstraCLI/tools` 使用实验档目录，验证 `multi_agent_version=v2` 与 20000-token 截断策略被 CLI 读取；合成 16000 词工具结果回到后续请求时，开头和结尾标记均保留，并完成文件读取、图像输入和子代理闭环。新增 `context_compaction` 场景按 244800-token 默认阈值附近的合成 usage 推进会话，观察到请求上下文从约 515 KB 降至约 49 KB，说明 CLI 发生了可观测压缩。该场景也记录压缩后原始工具头尾标记未保留，提醒调用方不能把压缩视为无损证据存储。完整 `TestAstraCLI` 通过全部档位，包含在合成上游实际观察 unset 省略 reasoning 字段、`persistent` 发送 disabled。文档只记录本机 CLI 与合成上游观察结果，不代表其他客户端、真实模型服务商的推理预算或子代理后端表现。

## 失败归因

| 观察点 | 诊断结论 |
| --- | --- |
| Codex 发给 RelayGauge 的模型或能力字段与配置预期不同 | 客户端目录、配置或客户端侧降档。比较客户端请求和同版本的内置目录。 |
| RelayGauge 收到字段正确，但合成上游收到字段缺失或改变 | RelayGauge 转发问题。对照入口与上游 fixture 观察到的脱敏字段。 |
| 合成上游返回 `response.failed` 或 HTTP 错误 | 上游拒绝。记录终态类别与状态码，不保存错误正文。 |
| 响应流在成功终态前关闭 | 网络/流中断或上游未完成。结合服务端请求状态区分客户端断开与上游提前结束。 |
| 无响应数据达到配置的空闲时限，或请求达到总时限 | RelayGauge 超时。请求记录分别标记空闲超时或总时限超时；已经开始的 SSE 响应会追加相应的 `event: error`，客户端取消不伪装为超时。 |

合成验收可以验证客户端与 RelayGauge 的协议行为，无法证明真实供应商最终采用的模型版本、推理预算、工具执行策略或服务端上下文窗口。若真实上游拒绝或返回不同能力，使用同一请求编号核对 RelayGauge 请求记录中的模型、推理强度、状态、终态和错误类别；不要导出凭据、Cookie、完整认证头、请求正文或真实业务数据。
