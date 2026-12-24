# Go 项目目录规划

## 当前结论

以下目录边界已实现。

- Go 命令入口已迁至 `cmd/relaygauge/`。日常运行和构建分别使用 `go run ./cmd/relaygauge` 和 `go build -o relaygauge ./cmd/relaygauge`。
- 目录迁移保留 Python 入口、Go 与 Python 共库、现有 HTTP API、命令行参数、部署配置及 `relaygauge` 产物路径。
- `web/` 和 `browser-extension/` 保留物理路径，并各自提供 Go 资源嵌入。迁移沿用现有网页 URL、扩展下载地址、ZIP 文件名及内部文件清单。
- `cmd/relaygauge` 负责命令启动，服务组装及仍共享 `store` 事务、锁和调度状态的代码归 `internal/relaygauge`。先整体迁移服务和同包测试，再依据实际依赖及可验证的边界抽离业务包。
- 根目录已跟踪的 `pelican-bicycle-*.html` 已移至 `examples/pelican-bicycle/`，文件名和内容保持不变。
- 在 `internal/relaygauge` 之外已按职责新增 `internal/openai`、`internal/responses`、`internal/relayprotocol` 和 `internal/validation`。`openai` 承接模型目录与 Chat Completions，`responses` 承接 Codex 模型目录和 SSE 转发，`relayprotocol` 承接中转站协议与上游探测，`validation` 提供共享输入校验。
- `internal/relaygauge` 承接 MySQL 存储、生成调度、中转站导入与同步编排、OAuth 和共享站点锁。
- 单元测试跟随被测包。跨包流程和 MySQL 集成测试位于 `internal/relaygauge`。网页 Node 测试位于 `web/`，扩展测试位于 `browser-extension/`。进程测试从仓库根目录构建 `./cmd/relaygauge`。
- 目录迁移验收包括 Go 单测、竞态检测、静态检查、Linux amd64 构建、网页与扩展 Node 测试，以及仓库外启动二进制后的页面资源和扩展 ZIP 核对。独立 MySQL 上通过双进程共库、New API 渠道写入和旧版升级回退，真实 Codex CLI 通过文本、工具回传和 HTTPS 路由验收。复验命令见 [共库演练](../../../docs/shared-database-rehearsal.md)。
- 先确定完整目标目录、现有 Go 文件的归属和包依赖方向，再分步实施。每一步可独立构建、验收和回退。

首批拆包在当时的范围内保留了根目录构建方式。本轮将命令入口迁移纳入规划。 [Go 服务端目录指南](https://go.dev/doc/modules/layout#server-project)
