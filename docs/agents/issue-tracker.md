# GitHub Issues

在当前仓库的 GitHub Issues 跟踪任务与规格。
发布工单前用 `gh repo view --json nameWithOwner` 核对目标仓库。
用 `gh issue list` 查找工单，`gh issue view <编号> --comments` 查看讨论。
用 `gh issue create` 创建工单，多行正文通过 `--body-file` 提交。
用 `gh issue edit` 编辑工单或标签，用 `gh issue comment` 记录结论，再用 `gh issue close` 关闭工单。

父子任务和阻塞关系优先使用 GitHub 原生关联。原生关联不可用时，在子工单正文中写明 `Part of #编号` 或 `Blocked by: #编号`。

父工单跟踪完整交付且子工单承接父级验收项时，阶段或设计子工单完成不代表父工单完成。所有必需子工单通过验收并关闭、父级整合验收通过后，才关闭父工单；仍有必需子工单未完成时保持父工单开放。

正式验收前及合入 `reg` 前先做[集成基线检查](../issue-check.md#集成基线检查)。核对[父子工单清单](../issue-check.md)、[关单前后联合检查](../issue-check.md#prci-与交付联合检查)或[独立验收合并后 CI](../issue-check.md#独立验收合并后-ci)，见交付检查说明。

同仓库父子工单组可按[批量交付](../issue-check.md#批量交付)生成私有计划并预览。逐项核实、确认回写授权后才执行；中断后先核对远端。

## 代理开工与交付预检

这里的预检用于了解工作树和工单状态，不能替代[每次提交前独立预检](../deployment.md#每次提交前独立预检)。即使本次通过，准备提交时也须在目标工作树重新运行 `python3 -I scripts/commit_preflight.py`。

在工作树根目录运行 `python3 -I scripts/preflight_check.py`。用 `--branch` 指定集成分支（默认 `reg`），可重复 `--path` 指定仓库相对文件或目录。只有指定 `--issue 编号` 时才用 `gh` 读取工单和分页的原生直接阻塞依赖，按 `total_blocked_by` 核对总数、`blocked_by` 核对未关闭数。

正文中单独一行或列表项的 `Blocked by: #31, #32` 也算直接阻塞。支持无序列表、`1.` 或 `2)` 形式的有序列表及其任务复选框；是否解除阻塞以工单状态为准，不看勾选状态。反引号或波浪号围栏代码块中的示例、`Part of` 和普通引用不算阻塞。

按仓库和编号去重，只补查原生列表中没有的同仓工单。缺少正文字段、声明格式错误、自引用、补查失败或返回的工单不匹配均退出 `2`。正文声明不能替代缺失的原生核验结果。

预检用 `git ls-remote` 比对远端和本地 `origin/目标分支`，领先、落后均以本地跟踪快照为准。上游变更从共同祖先算起；工作区按已暂存、未暂存、未跟踪的路径去重，重命名计旧、新两端。报告重叠数量而非冲突结论，仅显示分支、编号、状态和计数，不输出文件路径、远端地址、正文或原始错误。不 fetch、不切分支、不修复[安全钩子](../deployment.md#敏感信息检查)、不写远端。

退出码 `0` 表示所选检查通过；`1` 表示需人工确认（游离、工作区有改动、快照过期、落后、钩子异常、工单已关闭或依赖未以 `completed` 关闭）；`2` 表示参数无效或无法核实（如缺少跟踪引用、浅克隆、查询失败或分页不一致），优先于 `1`。预检不代替验收与交付检查。隔离回归已纳入 `affected` 和 `delivery`，单独复现用 `python3 -I -B scripts/run_python_suite.py scripts/test_preflight_check.py`。

功能 PR、推送 `reg` 与合入 `main` 的检查要求见[持续集成](../test-framework.md#持续集成)。

PRs as a request surface: no.
