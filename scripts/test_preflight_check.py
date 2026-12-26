"""用临时 Git 工作树、本地 origin 和模拟 gh 验证只读预检。"""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import FAKE_GH
from test_security_hooks import HookFixture, ROOT

ISSUES = "repos/{owner}/{repo}/issues/"
ISSUE = ISSUES + "30"
BLOCKERS = ISSUE + "/dependencies/blocked_by?per_page=100"


def issue(number, state="open"):
    return {"number": number, "state": state, "state_reason": "completed" if state == "closed" else None,
            "repository_url": "https://api.github.com/repos/example/private-project",
            "title": "private-title", "body": "private-body", "body_html": "<p>private-body</p>"}


class PreflightTests(HookFixture):
    def setUp(self):
        super().setUp()
        self.env.update(GIT_ALLOW_PROTOCOL="file", PATH=str(self.home) + os.pathsep + self.env["PATH"])
        gh = self.home / "gh"
        gh.write_text(f"#!{sys.executable} -I\n" + FAKE_GH)
        gh.chmod(0o700)
        for name in ("scripts/preflight_check.py", "scripts/issue_check.py"):
            shutil.copy2(ROOT / name, self.repo / name)
        (self.repo / "private-old").write_text("private-content")
        self.git("add", ".")
        self.git("commit", "-qm", "base")
        self.git("remote", "add", "origin", ".")
        self.git("branch", "reg")
        self.git("update-ref", "refs/remotes/origin/reg", "HEAD")
        self.git("config", "--file", str(self.settings), "core.hooksPath", ".githooks")
        self.git("config", "--local", self.key, str(self.settings))
        self.data = {}

    def check(self, expected, *args):
        (self.home / "fixtures.json").write_text(json.dumps(self.data))
        before = self.snapshot()
        result = subprocess.run([sys.executable, "-I", "scripts/preflight_check.py", *args],
                                cwd=self.repo, env=self.env, capture_output=True, text=True, timeout=15)
        report = result.stdout + result.stderr
        self.assertFalse((self.home / "unexpected").exists())
        self.assertTrue(before == self.snapshot(), "预检修改了临时工作树或 Git 元数据")
        for hidden in ("private-", str(self.home), "Traceback"):
            self.assertNotIn(hidden, report)
        self.assertEqual(result.returncode, expected, report)
        return report

    def test_clean_default_and_custom_target(self):
        report = self.check(0)
        for text in ("当前分支：main", "目标集成分支：origin/reg", "与远端一致", "领先 0，落后 0",
                     "工作区改动：0", "安全钩子：健康"):
            self.assertIn(text, report)
        self.assertNotIn("工单", report)
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.assertIn("目标集成分支：origin/main", self.check(0, "--branch", "main"))

    def test_detached_is_not_success(self):
        self.git("switch", "--detach", "-q")
        self.assertIn("游离 HEAD", self.check(1))

    def test_unhealthy_hooks_are_not_success(self):
        self.git("config", "--local", "--unset", self.key)
        self.assertIn("安全钩子：异常", self.check(1))

    def test_shallow_history_is_not_a_verified_comparison(self):
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=self.repo, env=self.env)
        (self.metadata / "shallow").write_bytes(head)
        self.assertIn("领先落后与上游重叠：未知", self.check(2))

    def test_dirty_outside_targets_still_needs_review(self):
        (self.repo / "private-new").touch()
        report = self.check(1, "--path", "private-other")
        self.assertIn("工作区与目标重叠：0", report)
        self.assertIn("预检结果：需人工确认", report)

    def test_divergence_uses_only_upstream_side_and_counts_distinct_paths(self):
        self.git("switch", "-q", "reg")
        (self.repo / "private-dir").mkdir()
        (self.repo / "private-dir" / "upstream").write_text("private-content")
        self.git("add", ".")
        self.git("commit", "-qm", "upstream")
        self.git("update-ref", "refs/remotes/origin/reg", "HEAD")
        self.git("switch", "-q", "main")
        (self.repo / "private-local").touch()
        self.git("add", ".")
        self.git("commit", "-qm", "local")
        self.git("mv", "private-old", "private-new")
        (self.repo / "private-new").write_text("private-changed")
        (self.repo / "private-local").write_text("private-changed")
        (self.repo / "private-dir").mkdir()
        (self.repo / "private-dir" / "upstream").touch()
        (self.repo / "private-dir" / "line\nbreak").touch()
        (self.repo / "private-dir-other").touch()
        report = self.check(1, "--path", "private-dir/", "--path", "private-old", "--path", "private-new")
        for text in ("领先 1，落后 1", "上游变更 1", "工作区改动：6", "工作区与目标重叠：4",
                     "工作区与上游重叠：1", "上游与目标重叠：1"):
            self.assertIn(text, report)

    def test_stale_or_unreadable_remote_never_passes_with_cached_counts(self):
        self.git("commit", "-qm", "ahead", "--allow-empty")
        self.assertIn("领先 1，落后 0", self.check(0))
        self.git("branch", "-f", "reg", "HEAD")
        self.assertIn("已过期", self.check(1))
        self.git("remote", "set-url", "origin", str(self.home / "private-remote"))
        report = self.check(2)
        self.assertIn("新鲜度：未知", report)
        self.assertIn("领先 1，落后 0", report)
        self.git("update-ref", "-d", "refs/remotes/origin/reg")
        self.assertIn("无法读取本地跟踪引用", self.check(2))

    def test_invalid_arguments_do_not_echo_values(self):
        for args in (("--issue", "private-number"), ("--issue", "0"), ("--path", "../private-file"),
                     ("--path", str(self.home)), ("--branch", "/private-path"), ("--private-option",)):
            with self.subTest(option=args[0]):
                self.assertIn("参数无效", self.check(2, *args))

    def test_native_blockers_are_paginated_and_redacted(self):
        summary = {"total_blocked_by": 2, "blocked_by": 1, "total_blocking": 3, "blocking": 3}
        other = dict(issue(31), repository_url="https://api.github.com/repos/example/private-other")
        self.data = {ISSUE: dict(issue(30), issue_dependencies_summary=summary),
                     BLOCKERS: [[issue(31, "closed")], [other]]}
        report = self.check(1, "--issue", "30")
        for text in ("工单 #30：open", "原生阻塞依赖：2，未关闭 1，已关闭 1", "#31：closed/completed", "跨仓#31：open"):
            self.assertIn(text, report)
        summary["blocked_by"] = 0
        other.update(state="closed", state_reason="not_planned")
        self.assertIn("closed/not_planned", self.check(1, "--issue", "30"))
        other["state_reason"] = "completed"
        self.assertIn("未关闭 0，已关闭 2", self.check(0, "--issue", "30"))
        self.data[ISSUE].update(state="closed", state_reason="completed")
        self.assertIn("工单 #30：closed", self.check(1, "--issue", "30"))

    def test_unclosed_count_is_not_the_total_or_the_reverse_relation(self):
        summary = {"blocked_by": 1, "blocking": 3, "total_blocked_by": 1, "total_blocking": 3}
        self.data = {ISSUE: dict(issue(30), issue_dependencies_summary=summary), BLOCKERS: [[issue(31)]]}
        self.assertIn("原生阻塞依赖：1，未关闭 1，已关闭 0", self.check(1, "--issue", "30"))
        summary["blocked_by"] = 0
        self.assertIn("依赖：未知", self.check(2, "--issue", "30"))
        self.data[BLOCKERS] = [[]]
        self.assertIn("依赖：未知", self.check(2, "--issue", "30"))

    def test_body_blockers_are_checked_once_alongside_native_dependencies(self):
        parent = dict(issue(30), issue_dependencies_summary={"total_blocked_by": 1, "blocked_by": 0},
                      body="Part of #29\nBlocked by: #31, #32\n- Blocked by: #32\nprivate-body")
        blocker = issue(32)
        self.data = {ISSUE: parent, BLOCKERS: [[issue(31, 'closed')]], ISSUES + '32': blocker}
        report = self.check(1, '--issue', '30')
        self.assertEqual(report.count('#31：'), 1)
        self.assertEqual(report.count('#32：open'), 1)
        blocker.update(state='closed', state_reason='not_planned')
        self.assertIn('#32：closed/not_planned', self.check(1, '--issue', '30'))
        blocker.update(state_reason='completed')
        self.assertIn('#32：closed/completed', self.check(0, '--issue', '30'))

    def test_ordered_and_task_list_blockers_use_actual_issue_state(self):
        parent = dict(issue(30), issue_dependencies_summary={'total_blocked_by': 0, 'blocked_by': 0})
        self.data = {ISSUE: parent, BLOCKERS: [[]], ISSUES + '31': issue(31)}
        for marker in ('1.', '2)', '- [ ]', '* [x]', '3. [X]'):
            with self.subTest(marker=marker):
                parent['body'] = f'{marker} Blocked by: #31'
                self.assertIn('#31：open', self.check(1, '--issue', '30'))
        parent['body'] = '1. [ ] Blocked by: #invalid'
        self.check(2, '--issue', '30')

    def test_fenced_examples_do_not_add_or_hide_blockers(self):
        parent = dict(issue(30), issue_dependencies_summary={'total_blocked_by': 0, 'blocked_by': 0},
                      body='````md\nBlocked by: #31\n```\n- Blocked by: #invalid\n````\n'
                           '~~~\n1. Blocked by: #31\n~~~~\nPart of #31')
        self.data = {ISSUE: parent, BLOCKERS: [[]], ISSUES + '31': issue(31)}
        self.assertIn('正文补充阻塞依赖：0', self.check(0, '--issue', '30'))
        parent['body'] += '\nBlocked by: #31'
        self.assertIn('#31：open', self.check(1, '--issue', '30'))

    def test_body_blocker_must_be_verifiable_in_the_same_repository(self):
        parent = dict(issue(30), issue_dependencies_summary={"total_blocked_by": 0, "blocked_by": 0},
                      body='Blocked by: #31')
        self.data = {ISSUE: parent, BLOCKERS: [[]]}
        for source in ('denied', issue(32), dict(issue(31), pull_request={}),
                       dict(issue(31), repository_url='https://api.github.com/repos/example/private-other')):
            self.data[ISSUES + '31'] = source
            self.assertIn('依赖：未知', self.check(2, '--issue', '30'))
        for body in ('Blocked by: #30', 'Blocked by: #invalid', 'Blocked by: #0', 12):
            parent['body'] = body
            self.check(2, '--issue', '30')
        del parent['body']
        self.check(2, '--issue', '30')

    def test_missing_inconsistent_or_unreadable_dependencies_are_unknown(self):
        parent = dict(issue(30), issue_dependencies_summary={"total_blocked_by": 2, "blocked_by": 2})
        for rows in ("denied", "truncated", [[issue(31)]], [[issue(31)], [issue(31)]],
                     [[issue(31), issue(30)]], [[issue(31), issue(32, "closed")]], [[issue(31), {}]]):
            self.data = {ISSUE: parent, BLOCKERS: rows}
            self.assertIn("依赖：未知", self.check(2, "--issue", "30"))
        for source in ("denied", issue(30), dict(parent, number=29)):
            self.data = {ISSUE: source}
            self.check(2, "--issue", "30")
        parent["issue_dependencies_summary"] = {"blocked_by": 0, "closed_blocked_by": 0}
        self.data = {ISSUE: parent, BLOCKERS: [[]]}
        self.assertIn("依赖：未知", self.check(2, "--issue", "30"))
        parent["issue_dependencies_summary"] = {"total_blocked_by": 0, "blocked_by": 0}
        self.assertIn("原生阻塞依赖：0", self.check(0, "--issue", "30"))


if __name__ == "__main__":
    unittest.main()
