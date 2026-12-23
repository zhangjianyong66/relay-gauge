# 本地 OpenAI 兼容测试上游

`cmd/test-upstream` 启动独立的 OpenAI 兼容模拟服务，提供 Responses API、Chat Completions、模型列表、可配置响应场景和脱敏请求摘要。它适合客户端联调和 RelayGauge 集成测试。服务只保存模型、路径、场景名、流式标记、工具结果标记、鉴权是否通过和接收时间，不保存请求正文、响应正文、密钥或工具参数。示例场景中的提示词、回复和工具参数均为合成数据。

## 启动

在仓库根目录运行：

```sh
go run ./cmd/test-upstream -config testdata/test-upstream.json -listen 127.0.0.1:8780
```

参数 `-config` 指定 JSON 场景配置，默认值为 `testdata/test-upstream.json`。参数 `-listen` 指定监听地址，默认只监听本机回环地址 `127.0.0.1:8780`。健康检查地址是 `GET /healthz`，成功时返回 `{"status":"ok"}`。

## 场景配置

配置文件顶层字段如下：

| 字段 | 用途 |
| --- | --- |
| `api_keys` | 可选的 Bearer Key 白名单。省略或为空时不校验 Key，仅适用于本地测试。 |
| `models` | 模型列表，每项用 `id` 指定模型名，用 `scenario` 指定场景名。 |
| `default_scenario` | 未匹配模型时使用的场景。 |
| `scenarios` | 按名称定义的响应行为。 |

每个场景可以设置 `text` 或 `chunks` 作为回复文本，`delay_ms` 设置流式事件间延迟，`error_status` 与 `error_message` 返回指定 HTTP 错误，`responses_terminal` 设为 `failed` 或 `incomplete` 模拟 Responses 终态，`close_before_complete` 模拟终态前断流，`tool` 设置工具名称、调用 ID 和合成参数，`usage` 设置输入、输出和总 Token 数。未知字段会由 JSON 解码器忽略。

请求默认按 `model` 映射到配置场景。客户端也可通过 `X-Test-Scenario` 请求头为单次请求指定已配置场景。此请求头只用于此测试服务。

## 接口

- `GET /v1/models` 返回配置中的模型列表。
- `POST /v1/responses` 提供 Responses API JSON 或 SSE 响应。
- `POST /v1/chat/completions` 提供 Chat Completions JSON 或 SSE 响应。
- `GET /__test/requests` 返回脱敏请求摘要。
- `DELETE /__test/requests` 清空摘要记录。
- `GET /healthz` 返回服务健康状态。

RelayGauge 集成测试可通过 `internal/testupstream.NewLoopbackTransport` 将虚拟 HTTPS 上游地址转发到本机服务。这个测试传输只接受 loopback 目标，并且只改写测试注入的 RoundTripper，不改变生产网络限制。
