# Sub2API 单次请求费用

核对官方 Sub2API `v0.2.29`，提交 `b0d97176144fddc6e860a011bb43e10397650165`。此处结论限定于该版本源码。Neko 当前部署版本、用户会话权限、明细保留期和跨域站点行为尚未实际验证。

## 推理响应能否校验分组倍率

2026-12-25 另核对官方源码 `7c874ac`，未调用实际站点。OpenAI Responses 常规 [SSE](https://github.com/Wei-Shaw/sub2api/blob/7c874acaf2f58dda0652ede6d23d3a707f2a5554/backend/internal/service/openai_gateway_response_handling.go#L738-L813)、[JSON](https://github.com/Wei-Shaw/sub2api/blob/7c874acaf2f58dda0652ede6d23d3a707f2a5554/backend/internal/service/openai_gateway_response_handling.go#L1915-L1966) 和[默认响应头](https://github.com/Wei-Shaw/sub2api/blob/7c874acaf2f58dda0652ede6d23d3a707f2a5554/backend/internal/util/responseheaders/responseheaders.go#L16-L37)未见主动附加本站分组 ID 和倍率。[用量记录](https://github.com/Wei-Shaw/sub2api/blob/7c874acaf2f58dda0652ede6d23d3a707f2a5554/backend/internal/service/openai_gateway_usage.go#L563-L610)和推理响应是不同的数据来源。

独立的 [`GET /v1/sub2api/billing`](https://github.com/Wei-Shaw/sub2api/blob/7c874acaf2f58dda0652ede6d23d3a707f2a5554/backend/internal/handler/gateway_key_billing.go#L108-L135) 返回查询时的报价，不是请求时快照。`resolved_rate_multiplier` 考虑用户专属倍率，`effective_rate_multiplier` 还乘以当时的高峰因子。[RelayGauge 分组同步](../../internal/relayprotocol/sub2api.go#L189)使用分组默认值和账号覆盖值，不能根据高峰时段有效倍率不同就认定分组基础报价已变更。

## 请求编号与逐笔记录

- Gateway 中间件生成 `X-Client-Request-ID`，编号放入请求上下文并通过响应头返回。[`client_request_id.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/server/middleware/client_request_id.go)
- 用量记账解析器优先使用上下文中的客户端请求编号，并在 `usage_logs.request_id` 加 `client:` 前缀。[`gateway_usage_billing.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/service/gateway_usage_billing.go)
- 固定版本源码的该中间件不从请求头覆盖编号。RelayGauge 无需注入自定义编号。计费关联使用响应中的原编号与账单中的 `client:<编号>` 精确比较。
- 用户用量记录包含 `APIKeyID`、`RequestID` 和 `ActualCost` 等字段。[`usage_log.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/service/usage_log.go)

## 查询接口和权限

- 登录用户路由注册 `/api/v1/usage`，其处理器从当前用户范围读取分页用量记录。[`user.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/server/routes/user.go) · [`usage_handler.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/handler/usage_handler.go)
- 查询参数支持 `api_key_id`、分页及日期范围。逐条记录可提供 `request_id`、`api_key_id`、`actual_cost` 和 `billing_type`。匹配须同时限定请求时远端 Key 和 `client:<响应编号>`。
- Gateway `/v1/usage` 处理器返回当前 Key/用户的汇总统计，不是完整逐笔明细。[`gateway_handler.go`](https://github.com/Wei-Shaw/sub2api/blob/b0d97176144fddc6e860a011bb43e10397650165/backend/internal/handler/gateway_handler.go#L1847-L1950)
- 当前 RelayGauge 的 Sub2API 适配器已实现用户会话查询和精确匹配，但 `codex_billing_worker` 不将浏览器导入连接的登录态交给此适配器。[`billing.go`](../../internal/relayprotocol/billing.go) · [`codex_billing_worker.go`](../../internal/relaygauge/codex_billing_worker.go)

## 方案结论

Sub2API 浏览器连接应由扩展利用已授权的官网登录标签页读取同源 `/api/v1/usage`。服务端只向扩展提供最小待查任务字段，并接收已匹配账单的最小字段。访问令牌不离开浏览器，也不写入扩展持久存储、服务端账单表或调试日志。扩展按 Key 和请求时间分页，校验分页完整后才按 Key ID 与 `request_id` 本地精确匹配。唯一匹配才提交 `actual_cost` 和 `billing_type`；零条、多条、分页不完整、授权失败和站点不可用分别保留为未命中、冲突、可重试或不可用状态。

此结论是实现方案，不代表扩展交接已完成，也不代表 Neko 实际部署已通过验收。接口分页字段、日期范围精度、单用户记录可见性、数据保留窗口、扩展标签页失效及跨域网关配置须通过固定版本测试和目标站点验证。
