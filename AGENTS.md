<!-- TRELLIS:START -->
# mini-trellis

This project uses mini-trellis as a memory layer. Working knowledge lives under `.trellis/`:

- `.trellis/spec/` — durable contracts (short markdown; read `index.md` first)
- `.trellis/research/` — cross-task research by recurring question (`<topic>.md`; `README.md` is not a topic)
- `.trellis/workspace/` — per-developer journals

Save project knowledge with `/mini-trellis:remember` (Claude/OpenCode), `/mini-trellis-remember` (Pi/OMP/Kiro/Antigravity/Droid/Trae), `$mini-trellis-remember` (Codex/ZCode), or the `mini-trellis-remember` skill (Cursor and DeepSeek Harness). Before proposing a design, changing existing behavior, or answering how this project does something, use the relevant project knowledge. If the current context is insufficient, check `.trellis/index.md` and open the entries that apply. Use `mini-trellis mem recall` when project documents may fill the remaining gap, or `--source history` for original dialogue. If evidence is still insufficient, try one query rewrite grounded in a project term. Stop when the evidence suffices, and skip lookup for unrelated work. Promote lasting boundaries into spec with `mini-trellis-update-spec`.

When the user confirms or corrects a project rule, save it through remember even without an explicit “remember” request, unless they ask not to save. An agreed future policy is recorded as agreed, not implemented. Save findings with evidence that another task can use for a specific decision. Questions, reviews, ordinary edits and unconfirmed proposals need no new record. New installs write notes without an automatic git commit; use `mini-trellis doctor` to check host wiring and `mini-trellis refresh --dry-run` before refreshing assets.

Keep one current rule in the document that already owns it. Preserve conditions with their rules: “when X, do not Y” must not become “never Y.” Unconfirmed scope, exceptions, and implementation choices stay open or are labeled as inference, not added to the contract.

For a confirmed update, use remember to edit the existing topic, verify the saved section once and finish. A journal entry is optional, including in older installations whose stock mini-memory guide required one. For the same event and outcome, link to the original entry as written. For a separate entry requested by the user or a new milestone worth dating, record it and check the entry/index row. Keep status, tests and next steps in the existing plan or report. Complete these authorized steps in the same turn without asking again between writes. Reuse returned file contents while unchanged instead of repeating reads. Journal-only success is not topic success; report partial writes accurately. New notes follow the requested or discussion language; updates preserve the document language.

For a memory-only update, reply with one short sentence linking the actual files updated; expand for conflicts or partial writes. In a development task, include the links briefly with the requested result. Update affected README/docs/spec/research descriptions, including stale implementation status, in the same turn as the code. This maintenance needs no separate remember request or new journal entry.

When recall excerpts already answer the question with source and qualifiers, cite them and stop. Expand only missing context; do not repeat a lookup or fall back to dialogue-only `search` merely to reconfirm sufficient evidence.

Use project knowledge or supply Markdown/text exports when working with earlier ZCode, Kiro, or OMP conversations. To organize selected past sessions or supplied exports into project knowledge, use `mini-trellis-session-insight`, update existing documents, and preserve sources.

mini-trellis does not create or drive tasks.

Managed by mini-trellis. Edits outside this block are preserved.
<!-- TRELLIS:END -->

## 公开仓库与敏感信息保护

- 所有可能进入 Git 历史或协作平台的内容按公开标准处理。不得写入真实密钥、密码、认证头、会话、私钥、数据库连接凭据或未脱敏的用户与业务数据。
- 不公开个人域名和工作目录、真实主机/IP、SSH 别名、DNS 目标、实际端口、部署及凭据路径、库名、部署拓扑、内部系统地址和私有仓库引用。真实参数只从环境变量或仓库外私有配置读取；模板用占位符、回环地址或保留示例值。允许 Git 作者邮箱、支持的第三方站点和公开 API、协议适配与导入逻辑。
- 上述边界同样适用于代码、测试、提示词、README、文档、mini-trellis 的 spec/research/workspace、CI、截图、日志、验收报告、提交信息、Issue 和 PR。保密优先于自动记忆、同步文档和保留原始证据：只记录脱敏结论和变量名，不复制原始对话、终端输出或配置；必要的私有记录留在仓库外。
- 测试使用合成数据，不输出完整环境变量、请求响应或浏览器存储。新增本地文件时检查忽略规则，已跟踪的文件仍须复核。
- 每次提交前先独立预检当前工作树的安全钩子；未通过即停止并查阅[安全检查说明](docs/deployment.md#敏感信息检查)，不自动修复或降级。通过后核对待提交文件、暂存区差异和提交信息，运行 `./scripts/check-sensitive.sh staged`；推送前检查全部待推送提交并运行 `range`。不能跳过检查或用宽泛例外掩盖命中。
- 发现疑似泄露或扫描异常时停止提交和推送，先核实并脱敏。真实凭据若已进入历史，提醒立即吊销或轮换，删除当前文件不等于清理历史。未经明确授权不得公开私有仓库、改写远端历史或外传私有配置。

## Agent skills

### Issue tracker

任务与规格记录在本项目的 GitHub Issues，操作约定见 `docs/agents/issue-tracker.md`。

### Triage labels

工单分类使用五个默认标签，含义见 `docs/agents/triage-labels.md`。

### Domain docs

项目采用单一领域上下文，术语表和架构决策的读取规则见 `docs/agents/domain.md`。

## 开发与验证

- 所有分支（含 main）按 `docs/test-environment.md` 与 `docs/mysql-test-environment.md` 在本机隔离验证。不为测试部署或复用常驻服务、账号及数据库。临时 MySQL 优先 tmpfs，不可用时自动使用私有磁盘临时目录；`disk` 强制使用私有磁盘临时实例。
- 普通需求本机默认运行 `./scripts/test.sh affected`；成功且覆盖改动风险时，不要求再重复运行 `full`。只有测试编排/测试基础设施改动、跨领域大改、数据库或并发核心逻辑改动，或无法确认选测范围覆盖风险时，才在本机追加 `full`。CI 未通过时按失败项本机复现和修复。
- 创建或交付 PR、核对 CI 或判断合并条件时，阅读[测试框架的持续集成章节](docs/test-framework.md#持续集成)。
- 浏览器相关改动由 `affected` 自动运行整套 `accept`；`full` 不含浏览器。若 `affected` 已完成 `accept`，无需重复运行。手动调试用 `./scripts/test.sh serve`，按输出的临时地址、workspace 目录和密码文件路径操作，用完按 `Ctrl+C` 清理。
- 测试中的模型请求只走模拟上游。外部站点仅限另行授权的独立手动验收。真实 CLI 通过 `RELAYGAUGE_TEST_CODEX` 指定本机可执行程序运行 `full`。常规回归清除 `RELAYGAUGE_LIVE_PRICE_TEST`，真实在线价格仅限单独授权的指定 `go test` 用例。
