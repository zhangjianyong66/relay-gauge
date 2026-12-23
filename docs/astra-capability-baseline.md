# GPT-6.3-Astra 能力基线与诊断

## 基线范围

RelayGauge 的 Responses 目录快照从 Codex CLI `0.179.0` 和 `0.180.0` 的固定源码目录提取。重建脚本核对源文件 SHA-256，再筛选 `gpt-6.3-astra` 的模型提示、工具模式、上下文、截断和图像等字段。更新版本或哈希时，先检查源目录差异，再更新快照和测试。来源及 Apache-2.0 许可见 `internal/responses/catalog/NOTICE` 与 `LICENSE`。

CLI 目录基线中，`context_window` 为 272000，`max_context_window` 为 872000，工具输出截断上限为 10000 tokens。这三个值描述不同限制。目录只在请求带有已审核的 `client_version` 时提供对应版本的 Astra 能力字段。其他版本仍可获得基础目录，但不继承未审核的工具配置。
RelayGauge 只转发 Codex CLI 发来的请求，不能改写客户端运行时的工具输出裁剪或自动压缩行为。`.codex/hooks/session-start.py` 的 4000 字符上限只约束项目启动上下文注入；超限会在运行诊断中标记，并保留 guidelines 与 ready 段。运行中的 MCP/工具输出截断仍由客户端处理，目录里的 10000-token 值是 CLI 声明，不能据此推断每个工具输出都按同一规则裁切。

合成 CLI 测试显式设置 `request_max_retries = 0` 与 `stream_max_retries = 0`。在请求阶段返回合成 HTTP 503、以及流发送 `response.created` 后提前断开的场景中，测试检查 CLI 均只发出一次 Responses 请求并以失败结束。工具闭环还分别计数编辑调用、读取调用、`spawn_agent` 调用和子代理请求，检查父请求收到前一工具的同一 `call_id` 结果后才继续，并要求这些调用各出现一次。该验收只覆盖临时配置所控制的 Codex CLI 客户端，不推断其他客户端或上游的重试行为。测试并逐个校验 `low`、`medium`、`high`、`xhigh`、`max`、`ultra`、`persistent` 和未设置档位在实际请求中的结果。超时测试分别覆盖首字前网络等待、流式空闲、总时限和客户端断开。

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

2026-12-23 使用 Codex CLI `0.179.0` 完成合成端到端验收。测试显式启用 `multi_agent_v2` 和 `--subagents`，并确认 CLI 读取 `client_version=0.179.0` 的 Astra 目录及 `multi_agent_version=v2`。Codex 在 Responses 请求中以 `collaboration` namespace 调用 `spawn_agent`，合成 worker 随后通过同一 RelayGauge loopback 入口发出独立 Astra 请求并返回 `child-ok`。纯文本、推理档位、图像、编辑工具、工具结果回传和多代理闭环均通过。能力基线另以合成 HTTP 503 和提前断流检查关闭重试时客户端各只请求一次，并对工具调用和子代理闭环计数。该合成闭环证明测试配置下 CLI 与 RelayGauge 的能力透传和调用连续性，不代表其他客户端、上游服务、真实模型服务商的推理预算或子代理后端表现。

## 失败归因

| 观察点 | 诊断结论 |
| --- | --- |
| Codex 发给 RelayGauge 的模型或能力字段与配置预期不同 | 客户端目录、配置或客户端侧降档。比较客户端请求和同版本的内置目录。 |
| RelayGauge 收到字段正确，但合成上游收到字段缺失或改变 | RelayGauge 转发问题。对照入口与上游 fixture 观察到的脱敏字段。 |
| 合成上游返回 `response.failed` 或 HTTP 错误 | 上游拒绝。记录终态类别与状态码，不保存错误正文。 |
| 响应流在成功终态前关闭 | 网络/流中断或上游未完成。结合服务端请求状态区分客户端断开与上游提前结束。 |
| 无响应数据达到配置的空闲时限，或请求达到总时限 | RelayGauge 超时。请求记录分别标记空闲超时或总时限超时。 |

合成验收可以验证客户端与 RelayGauge 的协议行为，无法证明真实供应商最终采用的模型版本、推理预算、工具执行策略或服务端上下文窗口。若真实上游拒绝或返回不同能力，使用同一请求编号核对 RelayGauge 请求记录中的模型、推理强度、状态、终态和错误类别；不要导出凭据、Cookie、完整认证头、请求正文或真实业务数据。
