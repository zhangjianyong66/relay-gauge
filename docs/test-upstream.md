# 本地 OpenAI 兼容测试上游

`cmd/test-upstream` 启动独立的 OpenAI 兼容模拟服务，提供 Responses API、Chat Completions、模型列表、可配置响应场景和脱敏请求摘要。它适合客户端联调和 RelayGauge 集成测试。服务只保存请求编号、模型、路径、场景名、流式标记、工具结果标记、鉴权是否通过和接收时间，不保存请求正文、响应正文、密钥或工具参数。示例场景中的提示词、回复和工具参数均为合成数据。

## 启动

在仓库根目录运行：

```sh
go run ./cmd/test-upstream -config testdata/test-upstream.json -listen 127.0.0.1:8780
```

参数 `-config` 指定 JSON 场景配置，默认值为 `testdata/test-upstream.json`。`-listen` 默认值为 `127.0.0.1:8780`，只接受本机回环 IP 或 `localhost`（按 `127.0.0.1` 处理）。

并行测试使用 `-listen 127.0.0.1:0` 让系统分配端口。监听成功后，从标准错误的 JSON 日志中查找 `event` 为 `test_upstream.listening` 的记录，读取 `address` 字段（实际的 `IP:端口`，不含协议）。编排时保持 `-log-level info` 或 `debug`，再向该地址直接请求 `GET /healthz`，成功时返回 `{"status":"ok"}`。绑定失败不会输出监听成功事件。

## 作为测试进程的 HTTP_PROXY

仅对被测子进程设置 `HTTP_PROXY=http://<address>`，确保 `NO_PROXY` 不包含以下测试域名。模拟服务只接受这两个前缀的 HTTP 绝对形式请求，并在本进程内按相同的鉴权和场景规则响应：

- `http://generation.workbench.test/v1/`
- `http://relay.workbench.test/v1/`

服务不会解析目标域名或转发请求。其他代理目标、显式端口、带用户信息的地址和 `CONNECT` 均返回 403。健康检查和请求摘要接口须直连本机监听地址。

## 场景配置

配置文件顶层字段如下：

| 字段 | 用途 |
| --- | --- |
| `api_keys` | 可选的 Bearer Key 白名单。省略或为空时不校验 Key，仅适用于本地测试。 |
| `models` | 模型列表，每项用 `id` 指定模型名，用 `scenario` 指定场景名。 |
| `default_scenario` | 未匹配模型时使用的场景。 |
| `scenarios` | 按名称定义的响应行为。 |

每个场景可以设置 `text` 或 `chunks` 作为回复文本，`initial_delay_ms` 设置发送响应头前的等待时间（JSON 和 SSE 均适用，0 至 60000 毫秒），`delay_ms` 设置流式事件间延迟，`error_status` 与 `error_message` 返回指定 HTTP 错误，`responses_terminal` 设为 `failed` 或 `incomplete` 模拟 Responses 终态，`close_before_complete` 模拟终态前断流，`tool` 设置工具名称、调用 ID 和合成参数，`usage` 设置输入、输出和总 Token 数。未知字段会由 JSON 解码器忽略。

请求默认按 `model` 映射到配置场景。客户端也可通过 `X-Test-Scenario` 请求头为单次请求指定已配置场景。此请求头只用于此测试服务。

- `gpt-5.4-unavailable-test`（`unavailable`）：立即返回 HTTP 503。
- `gpt-5.4-timeout-test`（`timeout`）：等待 60 秒再响应。客户端应设置更短的超时；取消请求后服务立即停止等待，摘要仍保留。该场景不主动返回 HTTP 504。

## 接口

- `GET /v1/models` 返回配置中的模型列表。
- `POST /v1/responses` 提供 Responses API JSON 或 SSE 响应。
- `POST /v1/chat/completions` 提供 Chat Completions JSON 或 SSE 响应。
- `GET /__test/requests` 返回脱敏请求摘要。
- `DELETE /__test/requests` 清空摘要记录。
- `GET /healthz` 返回服务健康状态。

模型列表和已匹配场景的模型请求使用响应头 `X-Request-Id` 返回本次请求编号，包括模拟的 429 和 503。编号与摘要 `id` 一致，成功时也与 JSON 或 SSE 中的响应对象 `id` 一致。它是测试诊断编号，不是站点计费编号。

RelayGauge 集成测试可通过 `internal/testupstream.NewLoopbackTransport` 将虚拟 HTTPS 上游地址转发到本机服务。这个测试传输只接受 loopback 目标，并且只改写测试注入的 RoundTripper，不改变生产网络限制。
