# Go 服务日志规范

## 当前结论

- **已实现**：RelayGauge Go 服务和测试上游使用 `log/slog` 输出 JSON 到标准错误，由 systemd journald 收集。默认级别为 `INFO`，可用 `-log-level debug|info|warn|error` 调整。标准库 `log` 通过默认 slog logger 输出为同一结构。
- **已实现**：统一应用事件使用 `event` 字段。HTTP 5xx 与 panic 日志包含内部 HTTP 关联编号；Codex 中转事件使用独立的内部中转请求编号。中转请求记录保存失败时记录代理阶段、存储操作阶段、错误类型以及可用的 MySQL 错误码和 SQLSTATE。
- **已实现**：自动检测提交与质量暂停通知是独立事务，失败用 `RequestRecord.WarnStorageFailure` 关联 `request_id`、可用的 `http_request_id` 和 `storage_phase`，只附错误类型与可用的数据库错误码、SQLSTATE，不输出原始错误文本。
- **已实现**：日志不主动采集请求或响应正文、查询参数、凭据、Key、密码、Cookie、数据库连接串、账单站点请求编号和客户端 IP。普通成功 HTTP 请求不逐笔记录。
- **已实现**：日志仅用于运行诊断，不用于反推或修复缺少终态的历史请求记录。

运行日志查询和字段说明见[结构化日志操作说明](../../../docs/logging.md)。
