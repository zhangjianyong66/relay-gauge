# GitHub Issues

在当前仓库的 GitHub Issues 跟踪任务与规格。
发布工单前用 `gh repo view --json nameWithOwner` 核对目标仓库。
用 `gh issue list` 查找工单，`gh issue view <编号> --comments` 查看讨论。
用 `gh issue create` 创建工单，多行正文通过 `--body-file` 提交。
用 `gh issue edit` 编辑工单或标签，用 `gh issue comment` 记录结论，再用 `gh issue close` 关闭工单。

父子任务和阻塞关系优先使用 GitHub 原生关联。原生关联不可用时，在子工单正文中写明 `Part of #编号` 或 `Blocked by: #编号`。

父工单跟踪完整交付且子工单承接父级验收项时，阶段或设计子工单完成不代表父工单完成。所有必需子工单通过验收并关闭、父级整合验收通过后，才关闭父工单；仍有必需子工单未完成时保持父工单开放。

核对[父子工单清单](../issue-check.md)、[关单前后联合检查](../issue-check.md#prci-与交付联合检查)或[独立验收合并后 CI](../issue-check.md#独立验收合并后-ci)，见交付检查说明。

同仓库父子工单组可按[批量交付](../issue-check.md#批量交付)生成私有计划并预览。逐项核实、确认回写授权后才执行；中断后先核对远端。

PRs as a request surface: no.
