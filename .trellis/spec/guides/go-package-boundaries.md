# Go 包边界

## 当前结论

- **已确认，计划中**：规划 Go 后端的渐进拆包，以便查找和维护；保留现有根目录构建入口、静态资源嵌入路径、`relaygauge` 部署产物和运行行为。
- **本轮范围外**：迁移程序入口、移动 `web/` 或 `browser-extension/`、改变部署产物路径，以及直接拆分数据库存储、生成队列或中转站同步实现。
- **已确认，计划中**：`internal/gptmodel` 负责 GPT 文本模型的识别、筛选和两条现有选择规则。根包负责输入校验、默认模型配置和 HTTP 错误映射。纯规则测试随包迁移，MySQL 和 HTTP 测试留在根包。
- **已确认，计划中**：`internal/relaytransport` 负责公共 HTTPS 地址校验、DNS 解析、公开 IP 拨号和默认 HTTP 传输。根包沿用同一组错误值和 `safeRelayTransport` 测试注入点。拨号单测随包迁移，协议和业务回归测试留在根包。
- **已确认，待实施**：先迁移 `internal/gptmodel`，再迁移 `internal/relaytransport`。每包各占一个可单独回退的提交。每步从根目录运行 Go 测试并构建 Linux amd64 产物，再用独立 MySQL 跑对应业务用例。首批通过验收后，依据实际维护收益单独评估后续拆包。
