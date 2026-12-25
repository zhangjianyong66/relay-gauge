"""只通过临时 gh 和合成的 GitHub REST 数据运行工单检查。"""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).resolve().with_name("issue_check.py")
sys.path.insert(0, str(SCRIPT.parent))
from issue_check import VerificationError, check_issues


FAKE_GH = '''
import json
from pathlib import Path
import sys

args = sys.argv[1:]
prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
root = "repos/{owner}/{repo}/issues/256"
data = json.loads(Path(__file__).with_name("fixtures.json").read_text())
if args == prefix + [root]:
    result = data["parent"]
elif args == prefix + [root + "/sub_issues?per_page=100", "--paginate", "--slurp"]:
    result = data["pages"]
else:
    sys.exit("unexpected request")
if result == "denied":
    print("private-response", file=sys.stdout)
    sys.exit("HTTP 403 private-diagnostic")
if result == "truncated":
    print("[[")
    sys.exit(0)
print(json.dumps(result))
'''


def task(label, checked=False):
    mark = ' checked=""' if checked else ''
    return f'<li class="task-list-item"><input type="checkbox" disabled=""{mark}> {label}</li>'


def issue(number, body_html, state="closed"):
    return {"number": number, "body_html": body_html, "state": state,
            "state_reason": "completed" if state == "closed" else None,
            "repository_url": "https://api.github.com/repos/example/project"}


class IssueCheckTests(unittest.TestCase):
    def setUp(self):
        workspace = tempfile.TemporaryDirectory()
        self.addCleanup(workspace.cleanup)
        self.root = Path(workspace.name)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -I\n" + FAKE_GH)
        gh.chmod(0o700)
        self.parent = issue(256, task("整体验收", True))
        self.parent["sub_issues_summary"] = {"total": 1}
        self.pages = [[issue(261, task("复核", True))]]

    def prepare(self):
        fixtures = {"parent": self.parent, "pages": self.pages}
        (self.root / "fixtures.json").write_text(json.dumps(fixtures))
        return {"PATH": str(self.root), "HOME": str(self.root)}

    def check(self, status):
        result = subprocess.run([sys.executable, "-I", SCRIPT, "256"], cwd=self.root,
                                env=self.prepare(),
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, status, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def test_completed_parent_and_child(self):
        report = self.check(0)
        self.assertIn("父工单 #256 已关闭：共 1 项，已勾选 1，未勾选 0", report)
        self.assertIn("子工单 #261 已关闭：共 1 项，已勾选 1，未勾选 0", report)
        self.assertIn("已关闭 2/2，清单完成 2/2", report)
        self.assertIn("共 2 项，已勾选 2，未勾选 0", report)

    def test_closed_261_lists_all_six_missing_items(self):
        labels = [f"验收 {index}" for index in range(1, 7)]
        self.pages = [[issue(261, ''.join(task(f"<strong>{label}</strong>") for label in labels))]]
        report = self.check(1)
        self.assertIn("子工单 #261 已关闭：共 6 项，已勾选 0，未勾选 6", report)
        for label in labels:
            self.assertIn(f"  - [ ] {label}", report.splitlines())
        self.assertIn("已关闭 2/2，清单完成 1/2，共 7 项，已勾选 1，未勾选 6", report)

    def test_parent_without_checklist_is_not_evidence_and_open_items_are_visible(self):
        self.parent["body_html"] = "<pre><code>- [x] 示例</code></pre>"
        self.pages = [[issue(261, task("设计", True) + task("回归"), "open")]]
        report = self.check(0)
        self.assertIn("父工单 #256 已关闭：共 0 项，已勾选 0，未勾选 0（无清单，待人工核实）", report)
        self.assertIn("子工单 #261 开放：共 2 项，已勾选 1，未勾选 1", report)
        self.assertIn("  - [ ] 回归", report)
        self.assertIn("已关闭 1/2，清单完成 0/2", report)

    def test_later_page_includes_closed_issue_with_same_number_in_another_repo(self):
        self.parent["sub_issues_summary"]["total"] = 2
        other = issue(261, task("第二页"))
        other["repository_url"] = "https://api.github.com/repos/example/other"
        self.pages.append([other])
        report = self.check(1)
        self.assertIn("仓库：example/project", report)
        self.assertIn("子工单 example/other#261 已关闭", report)
        self.assertIn("  - [ ] 第二页", report)
        self.assertIn("已关闭 3/3，清单完成 2/3", report)

    def test_short_page_set_is_not_a_successful_audit(self):
        self.parent["sub_issues_summary"]["total"] = 2
        report = self.check(2)
        self.assertIn("无法核实：应有 2 个子工单，实际返回 1 个", report)
        self.assertNotIn("汇总", report)

    def test_repeated_issue_cannot_mask_a_missing_page(self):
        self.parent["sub_issues_summary"]["total"] = 2
        self.pages.append(self.pages[0])
        self.assertIn("无法核实：工单重复", self.check(2))

    def test_permission_failure_on_either_read_hides_raw_output(self):
        for source in ("parent", "pages"):
            with self.subTest(source=source):
                original = getattr(self, source)
                setattr(self, source, "denied")
                report = self.check(2)
                setattr(self, source, original)
                self.assertIn("无法核实", report)
                self.assertIn("权限", report)
                self.assertNotIn("private-", report)
                self.assertNotIn("汇总", report)

    def test_invalid_or_partial_issue_data_cannot_be_counted(self):
        for field, value in (("sub_issues_summary", {}), ("sub_issues_summary", {"total": True}),
                             ("number", 257), ("pull_request", {}), ("state", "unknown"),
                             ("body_html", None), ("repository_url", "invalid")):
            with self.subTest(field=field, value=value):
                original = self.parent
                self.parent = {**original, field: value}
                self.assertIn("无法核实", self.check(2))
                self.parent = original

    def test_empty_child_list_requires_a_valid_page(self):
        self.parent["sub_issues_summary"]["total"] = 0
        for pages in ([], {}, [None], [[], []], "truncated"):
            with self.subTest(pages=pages):
                self.pages = pages
                self.assertIn("无法核实", self.check(2))
        self.pages = [[]]
        self.assertIn("清单完成 1/1", self.check(0))

    def test_nested_items_are_independent_and_plain_text(self):
        nested = task("内层已验", True) + task("内层 &amp; 复验")
        self.parent["body_html"] = task(f"外层<ul>{nested}</ul>\n补充\x1b说明")
        report = self.check(1)
        self.assertIn("父工单 #256 已关闭：共 3 项，已勾选 1，未勾选 2", report)
        self.assertIn("  - [ ] 外层 补充说明", report.splitlines())
        self.assertIn("  - [ ] 内层 & 复验", report.splitlines())
        self.assertNotIn("内层已验", report)

    def test_delivery_check_can_distinguish_closure_reason_from_checklist(self):
        self.pages[0][0]["state_reason"] = "not_planned"
        with patch.dict(os.environ, self.prepare(), clear=True):
            parent, child = check_issues(256)
        self.assertEqual((parent.number, parent.state_reason), (256, "completed"))
        self.assertEqual((child.repository, child.number), ("example/project", 261))
        self.assertEqual((child.state, child.state_reason), ("closed", "not_planned"))
        self.assertTrue(child.complete)

    def test_explicitly_empty_parent_body_does_not_hide_closed_child_gaps(self):
        self.parent.update(body=None, body_html=None)
        self.pages = [[issue(261, task("仍需检查"))]]
        report = self.check(1)
        self.assertIn("无清单，待人工核实", report)
        self.assertIn("  - [ ] 仍需检查", report)

    def test_invalid_parent_number_cannot_select_another_api_path(self):
        with patch.dict(os.environ, self.prepare(), clear=True):
            for invalid in (0, -1, True, "256/comments"):
                with self.subTest(number=invalid), self.assertRaisesRegex(VerificationError, "正整数"):
                    check_issues(invalid)


if __name__ == "__main__":
    unittest.main()
