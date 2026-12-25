"""通过隔离的 gh 和合成 REST 数据验证联合交付报告。"""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().with_name("delivery_check.py")
ROOT = "repos/{owner}/{repo}"
REPO = "example/project"
MERGE = "a" * 40
HEAD = "b" * 40
RUNS = ROOT + "/actions/workflows/ci.yml/runs?branch=reg&event=push"
EXACT = RUNS + f"&head_sha={MERGE}&per_page=100"
JOBS = ROOT + "/actions/runs/81/attempts/2/jobs?per_page=100"
NAMES = ["Security checks", "Quick checks", "Full suite with isolated MySQL",
         "Browser acceptance with isolated MySQL"]
FAKE_GH = '''
import json
from pathlib import Path
import sys

args = sys.argv[1:]
prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
data = json.loads(Path("fixtures.json").read_text())
if args[:5] != prefix or len(args) < 6 or args[5] not in data:
    Path("unexpected").touch()
    sys.exit(1)
endpoint = args[5]
options = ["--paginate", "--slurp"] if "per_page=100" in endpoint else []
if args[6:] != options:
    Path("unexpected").touch()
    sys.exit(1)
if data[endpoint] == "denied":
    sys.exit("private-diagnostic")
print(json.dumps(data[endpoint]))
'''


def issue(number):
    return {"number": number, "comments": 1, "repository_url": f"https://api.github.com/repos/{REPO}",
            "state": "closed", "state_reason": "completed",
            "body_html": '<li><input type="checkbox" checked>验收</li>'}


def comment(number):
    return {"id": number + 100, "author_association": "OWNER",
            "issue_url": f"https://api.github.com/repos/{REPO}/issues/{number}",
            "body_html": f'<p>改动：实现工单清单核对。</p><p>合并提交 <a href="https://github.com/{REPO}/commit/{MERGE}">链接</a></p>'
                         '<p>验证：隔离回归测试通过。</p>'}


class DeliveryTests(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -I\n" + FAKE_GH)
        gh.chmod(0o700)
        self.parent = dict(issue(320), sub_issues_summary={"total": 1})
        self.child = issue(322)
        self.pr = {"number": 325, "base": {"repo": {"full_name": REPO}, "ref": "reg"},
                   "head": {"sha": HEAD}, "body_html": "<p>Refs #320 · Refs #322</p>",
                   "state": "closed", "merged": True, "draft": False, "merge_commit_sha": MERGE, "commits": 1}
        self.data = {ROOT + "/issues/320": self.parent,
                     ROOT + "/issues/320/sub_issues?per_page=100": [[self.child]],
                     ROOT + "/pulls/325": self.pr}
        self.run_info = {"id": 81, "run_attempt": 2, "repository": {"full_name": REPO},
                         "event": "push", "head_branch": "reg", "head_sha": MERGE,
                         "path": ".github/workflows/ci.yml", "status": "completed", "conclusion": "success"}
        self.jobs = [{"name": name, "head_sha": MERGE, "run_id": 81, "run_attempt": 2,
                      "head_branch": "reg", "status": "completed", "conclusion": "success"}
                     for name in NAMES]
        self.data[EXACT] = [{"total_count": 1, "workflow_runs": [self.run_info]}]
        self.data[JOBS] = [{"total_count": 4, "jobs": self.jobs}]
        self.data[ROOT + "/branches/reg"] = {"name": "reg", "commit": {"sha": MERGE}}
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": HEAD}]]
        self.comments = {number: comment(number) for number in (320, 322)}
        for number, record in self.comments.items():
            self.data[f"{ROOT}/issues/{number}/comments?per_page=100"] = [[record]]

    def check(self, expected, phase="before", *options):
        (self.root / "fixtures.json").write_text(json.dumps(self.data))
        result = subprocess.run([sys.executable, "-I", SCRIPT, "320", "325", "--phase", phase, *options],
                                cwd=self.root, env={"HOME": str(self.root), "PATH": str(self.root)},
                                capture_output=True, text=True, timeout=10)
        report = result.stdout + result.stderr
        self.assertFalse((self.root / "unexpected").exists(), report)
        self.assertNotIn("Traceback", report)
        self.assertNotIn("private-", report)
        self.assertEqual(result.returncode, expected, report)
        return report

    def test_draft_does_not_use_test_merge_sha(self):
        self.pr.update(state="open", merged=False, draft=True)
        report = self.check(1)
        self.assertIn("清单完成 2/2", report)
        self.assertIn("阻塞：PR #325 草稿，未合并", report)
        self.assertIn("待人工确认：合并后再核对 CI 与交付记录", report)
        self.assertNotIn(MERGE, report)

    def test_wrong_base_or_unverifiable_merge_blocks_ci(self):
        for field, value, code, reason in (
                ("base", {"repo": {"full_name": REPO}, "ref": "main"}, 1, "目标分支不符"),
                ("base", {"repo": {"full_name": "other/project"}, "ref": "reg"}, 1, "目标仓库不符"),
                ("number", 326, 2, "PR"), ("merged", None, 2, "PR"),
                ("merge_commit_sha", "abc", 2, "合并提交")):
            with self.subTest(field=field, value=value):
                self.data[ROOT + "/pulls/325"] = {**self.pr, field: value}
                self.assertIn(reason, self.check(code))

    def test_merge_ci_links_exact_attempt_and_required_jobs(self):
        report = self.check(0, "after")
        self.assertIn(f"已合并：{MERGE}", report)
        self.assertIn("https://github.com/example/project/actions/runs/81/attempts/2", report)
        for name in NAMES:
            self.assertIn(f"{name}：成功", report)

    def test_green_results_from_other_sources_or_attempts_never_count(self):
        for source, field, value in (
                (self.run_info, "head_sha", HEAD), (self.run_info, "event", "pull_request"),
                (self.run_info, "head_branch", "dev"), (self.run_info, "path", "other.yml"),
                (self.run_info, "repository", {"full_name": "other/project"}),
                (self.run_info, "id", True), (self.run_info, "run_attempt", None),
                (self.jobs[0], "head_sha", HEAD), (self.jobs[0], "run_id", 99),
                (self.jobs[0], "run_attempt", 1), (self.jobs[0], "head_branch", "dev")):
            with self.subTest(field=field, value=value):
                original = source[field]
                source[field] = value
                self.assertIn("无法核实", self.check(2))
                source[field] = original

    def test_run_and_required_checks_must_finish_successfully(self):
        for source, label in ((self.run_info, "合并提交 CI"), (self.jobs[0], NAMES[0])):
            for status, conclusion, reason in (("queued", None, "等待"), ("in_progress", None, "运行中"),
                                               ("completed", "skipped", "跳过"), ("completed", "failure", "失败"),
                                               ("completed", "cancelled", "取消"), ("completed", None, "未知")):
                with self.subTest(label=label, reason=reason):
                    source.update(status=status, conclusion=conclusion)
                    self.assertIn(f"{label}：{reason}", self.check(1))
            source.update(status="completed", conclusion="success")
        self.jobs[0]["name"] = "notify_feishu"
        self.assertIn("Security checks：未运行", self.check(1))
        self.data[EXACT] = [{"total_count": 0, "workflow_runs": []}]
        self.assertIn("合并提交 CI：未运行", self.check(1))

    def test_later_green_run_is_separate_even_if_it_contains_the_merge(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        comparison = {"status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = comparison
        self.data[EXACT.replace(MERGE, HEAD)] = [
            {"total_count": 1, "workflow_runs": [dict(self.run_info, id=82, head_sha=HEAD)]}]
        self.run_info["conclusion"] = "cancelled"
        report = self.check(1)
        self.assertIn("合并提交 CI：取消", report)
        self.assertIn(f"替代候选：{HEAD} 包含合并提交", report)
        self.assertIn("成功 https://github.com/example/project/actions/runs/82/attempts/2", report)
        self.assertIn("不能替代", report)
        comparison.update(status="diverged", merge_base_commit={"sha": "c" * 40})
        self.run_info["conclusion"] = "success"
        self.assertIn("无法证明目标分支包含合并提交", self.check(1))

    def test_only_explicit_declarations_define_delivery_scope(self):
        self.parent["sub_issues_summary"]["total"] = 2
        self.data[ROOT + "/issues/320/sub_issues?per_page=100"][0].append(issue(321))
        self.pr["body_html"] = ('<p>背景 #321</p><pre>Refs #321</pre><blockquote>Refs #321</blockquote>'
                                '<p>Refs <a href="https://github.com/example/project/issues/320">#320</a>'
                                '<br>Closes #322</p>')
        report = self.check(0)
        self.assertIn("PR 声明：#320、#322", report)
        self.assertIn("未声明：#321", report)
        for body in ("<p>关联 #320</p>", "<p>Refs other/project#320</p>", "<code>Refs #320</code>",
                     '<p>Refs <a href="https://github.com/other/project/issues/320">#320</a></p>'):
            self.pr["body_html"] = body + "<p>Refs #322</p>"
            self.assertIn("未声明父工单", self.check(1))
        self.pr["body_html"] = "<p>Refs #320 · Refs #322 · Refs #999</p>"
        self.assertIn("待人工确认：声明超出父子范围：#999", self.check(1))

    def test_before_exempts_only_current_issue_and_after_requires_completed(self):
        self.parent.update(state="open", state_reason=None)
        self.assertIn("关单前：#320", self.check(0))
        self.assertIn("#320 未以完成状态关闭", self.check(1, "after"))
        self.child.update(state="open", state_reason=None)
        self.assertIn("#322 未以完成状态关闭", self.check(1))
        self.parent["body_html"] = '<li><input type="checkbox">整合</li>'
        self.assertIn("关单前：#322", self.check(0, "before", "--closing", "322"))
        self.child.update(state="closed", state_reason="not_planned")
        self.assertIn("#322 未以完成状态关闭", self.check(1))
        self.child.update(state_reason="completed", body_html='<li><input type="checkbox">遗漏</li>')
        self.assertIn("阻塞：#322 清单未完成", self.check(1, "after"))
        self.child["body_html"] = ""
        self.assertIn("待人工确认：#322 无清单", self.check(1))
        self.assertIn("未声明待关工单", self.check(1, "before", "--closing", "999"))
        self.check(2, "after", "--closing", "322")

    def test_per_issue_evidence_uses_trusted_rendered_comments_across_pages(self):
        endpoint = ROOT + "/issues/322/comments?per_page=100"
        self.child["comments"] = 2
        self.data[endpoint] = [[dict(comment(322), id=8, body_html="旧记录")], [self.comments[322]]]
        report = self.check(0, "after")
        self.assertIn("https://github.com/example/project/issues/322#issuecomment-422", report)
        self.assertIn(f"https://github.com/example/project/commit/{MERGE}", report)
        self.assertIn("关单后复核通过", report)
        self.data[endpoint] = [[]]
        self.child["comments"] = 0
        self.assertIn("待人工确认：#322 缺少可信交付记录", self.check(1))
        self.data[endpoint] = [[dict(comment(322), author_association="NONE")]]
        self.child["comments"] = 1
        self.assertIn("待人工确认：#322 缺少可信交付记录", self.check(1))
        self.data[endpoint] = [[comment(320)]]
        self.assertIn("无法核实", self.check(2))

    def test_permalink_must_target_this_merge_or_a_commit_listed_in_this_pr(self):
        self.pr["commits"] = 2
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": "c" * 40}], [{"sha": HEAD}]]
        record = self.comments[322]
        original = record["body_html"]
        record["body_html"] = original.replace(MERGE, HEAD)
        self.assertIn(f"https://github.com/{REPO}/commit/{HEAD}", self.check(0))
        for invalid in (original.replace(MERGE, "d" * 40), original.replace(MERGE, MERGE[:7]),
                        original.replace(REPO, "other/project"), original.replace(MERGE, MERGE + "?x"),
                        original.replace("/commit/", "/blob/"), f"<blockquote>{original}</blockquote>",
                        f"<pre>{original}</pre>", f"<!--{original}-->"):
            with self.subTest(invalid=invalid):
                record["body_html"] = invalid
                self.assertIn("#322 缺少本次交付的永久提交链接", self.check(1))

    def test_only_a_concrete_positive_verification_without_pending_work_counts(self):
        record = self.comments[322]
        original = record["body_html"]
        for note in ("", "验证：通过", "验证：尚未通过", "验证：隔离回归测试未通过", "验证：待确认",
                     "验证：隔离测试通过？", "验证：隔离测试预计通过", "隔离测试通过，待上线验收",
                     "验证：隔离测试未能全部通过", "测试通过，CI 仍在等待", "CI 通过，但回归被跳过",
                     "验证：隔离测试通过。验收尚未结束", "验证：隔离测试通过，仍有待办",
                     "验证：隔离回归测试通过，但仍有失败", "<code>验证：隔离测试通过</code>",
                     "验证：隔离测试通过。人工验收待确认", "验证：隔离回归测试通过。仍需上线验证"):
            with self.subTest(note=note):
                record["body_html"] = original.replace("验证：隔离回归测试通过。", note)
                self.assertIn("待人工确认：#322", self.check(1))
        record["body_html"] = original.replace("改动：实现工单清单核对。", "")
        self.assertIn("#322 缺少改动摘要", self.check(1))
        record["body_html"] = original.replace("验证：隔离回归测试通过。", "验证：隔离回归测试通过。人工验收已通过。")
        self.assertIn("人工验收", self.check(0))

    def test_checked_manual_gate_still_needs_explicit_evidence(self):
        self.child["body_html"] = '<li><input type="checkbox" checked>需人工验收或手工复核页面</li>'
        self.assertIn("待人工确认：#322 人工验收", self.check(1, "after"))
        self.comments[322]["body_html"] += "<p>人工验收已通过：核对浏览器页面。</p>"
        self.assertIn("仅核对记录", self.check(0, "after"))

    def test_referenced_issues_outside_native_children_need_confirmation(self):
        child_endpoint = ROOT + "/issues/320/sub_issues?per_page=100"
        self.parent["sub_issues_summary"]["total"] = 0
        self.data[child_endpoint] = [[]]
        report = self.check(1)
        self.assertIn("声明超出父子范围：#322", report)

    def test_declaration_lists_and_ambiguous_refs_cannot_silently_drop_scope(self):
        self.pr["body_html"] = "<p>Refs #320, #322</p>"
        self.assertIn("PR 声明：#320、#322", self.check(0))
        self.pr["body_html"] = "<p>Refs #320<br>Refs other/project#322</p>"
        self.assertIn("待人工确认：PR 声明无法完整识别", self.check(1))
        self.pr["body_html"] = "<p>Refs #320<br>Refs #322（本次交付）</p>"
        self.assertIn("待人工确认：PR 声明无法完整识别", self.check(1))

    def test_missing_pages_or_denied_queries_preserve_other_findings_and_fail_closed(self):
        self.parent.update(state="open", state_reason=None)
        self.child["comments"] = 2
        self.assertIn("#322 评论数量不符", self.check(2, "after"))
        self.child["comments"] = 1
        self.data[JOBS][0]["total_count"] = 5
        self.assertIn("分页不完整", self.check(2, "after"))
        self.data[JOBS] = "denied"
        report = self.check(2, "after")
        self.assertIn("无法核实", report)
        self.assertIn("阻塞：#320 未以完成状态关闭", report)
        self.assertIn("issuecomment-422", report)
        self.assertNotIn("复核通过", report)

    def test_child_precheck_defers_open_parent_evidence_but_not_its_own(self):
        self.parent.update(state="open", state_reason=None, comments=0)
        self.child.update(state="open", state_reason=None)
        self.data[ROOT + "/issues/320/comments?per_page=100"] = [[]]
        self.assertIn("仅检查 #322 的交付记录", self.check(0, "before", "--closing", "322"))
        self.assertIn("#320 缺少可信交付记录", self.check(1))
        self.child["comments"] = 0
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[]]
        self.assertIn("#322 缺少可信交付记录", self.check(1, "before", "--closing", "322"))


if __name__ == "__main__":
    unittest.main()
