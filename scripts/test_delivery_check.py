"""通过隔离的 gh 和合成 REST 数据验证联合交付与独立 CI 报告。"""

from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
from types import SimpleNamespace
import unittest
from unittest.mock import patch


sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import GitHubFixture
import delivery_batch as batch

SCRIPT = Path(__file__).resolve().with_name("delivery_check.py")
ROOT = "repos/{owner}/{repo}"
REPO = "example/project"
MERGE = "a" * 40
HEAD = "b" * 40
RUNS = ROOT + "/actions/workflows/ci.yml/runs?branch=reg&event=push"
EXACT = RUNS + f"&head_sha={MERGE}&per_page=100"
SINCE_MERGE = RUNS + "&created=%3E%3D2026-01-01T00%3A00%3A00Z&per_page=100"
JOBS = ROOT + "/actions/runs/81/attempts/2/jobs?per_page=100"
NAMES = ["Security checks", "Quick checks", "Full suite with isolated MySQL",
         "Browser acceptance with isolated MySQL"]


def runs(*items):
    return [{"total_count": len(items), "workflow_runs": list(items)}]


def issue(number):
    return {"number": number, "comments": 1, "repository_url": f"https://api.github.com/repos/{REPO}",
            "state": "closed", "state_reason": "completed",
            "body_html": '<li><input type="checkbox" checked>验收</li>'}


def comment(number):
    return {"id": number + 100, "author_association": "OWNER",
            "issue_url": f"https://api.github.com/repos/{REPO}/issues/{number}",
            "body_html": f'<p>改动：实现工单清单核对。</p><p>合并提交 <a href="https://github.com/{REPO}/commit/{MERGE}">链接</a></p>'
                         '<p>验证：隔离回归测试通过。</p>'}


class BatchTests(unittest.TestCase):
    def setUp(self):
        capture = redirect_stdout(StringIO())
        capture.__enter__()
        self.addCleanup(capture.__exit__, None, None, None)
        self.scope = SimpleNamespace(parent=1, pr=7, repository=REPO, actor='reviewer', merge=MERGE,
                                     previous=None, history='', numbers=[1, 2], commits={MERGE},
                                     order=[2, 1], graph={1: [], 2: []})
        self.raw = {number: dict(issue(number), state='open', state_reason=None, comments=0,
                                 assignees=[dict(login='reviewer')], body='- [ ] 验收',
                                 body_html='<li><input type="checkbox">验收</li>',
                                 issue_dependencies_summary=dict(total_blocked_by=0)) for number in (1, 2)}
        self.notes = {1: [], 2: []}
        self.events = []
        self.write_api = batch.write
        self.scope.rows = {key: (batch.parse_issue(raw), raw) for key, raw in self.raw.items()}
        for target, method, behavior in (
            (batch, 'read_api', lambda path: self.raw[int(path.split('/')[-1])]),
            (batch, 'list_rows', lambda *args: []),
            (batch, 'comments', lambda number: list(self.notes[number])),
            (batch.audit, 'list_rows', lambda path, label: self.notes[int(path.split('/')[-2])]),
            (batch, 'write', self.remote_write),
            (batch.audit, 'audit', lambda args: self.events.append((args.phase, args.closing)) or 0),
            (batch.subprocess, 'run', lambda *args, **kwargs: None),
        ):
            mock = patch.object(target, method, side_effect=behavior)
            mock.start()
            self.addCleanup(mock.stop)
        self.plan = batch.template(self.scope)
        for data in self.plan['tickets'].values():
            data.update(summary='实现工单清单核对', verification='隔离回归测试通过', verified=[1])

    def remote_write(self, scope, number, payload, **kwargs):
        raw = self.raw[number]
        if kwargs.get('comment'):
            self.notes[number].append(dict(comment(number), **payload, user=dict(login='reviewer'), updated_at='time'))
            raw['comments'] += 1
            self.events.append(('comment', number))
        else:
            raw.update(payload)
            if 'body' in payload:
                raw['body_html'] = issue(number)['body_html']
            self.events.append((next(iter(payload)), number))

    def preview(self):
        output = StringIO()
        with redirect_stdout(output):
            batch.execute(self.scope, self.plan, None)
        self.assertIn('1: - [x] 验收', output.getvalue())
        return output.getvalue().strip().split('计划摘要：')[-1]

    def test_preview_confirmation_resume_and_final_audit(self):
        approval = self.preview()
        self.assertFalse(self.events)
        with self.assertRaises(batch.VerificationError):
            batch.execute(self.scope, self.plan, 'wrong')
        self.assertFalse(self.events)
        with patch.object(batch.audit, 'audit', return_value=1), self.assertRaises(batch.VerificationError):
            batch.execute(self.scope, self.plan, approval)
        self.assertEqual(self.events, [('comment', 2), ('body', 2)])
        self.assertEqual(approval, self.preview())
        batch.execute(self.scope, self.plan, approval)
        self.assertEqual(self.events[2:], [('before', 2), ('state', 2), ('comment', 1), ('body', 1),
                                          ('before', 1), ('state', 1), ('after', None)])
        self.events.clear()
        batch.execute(self.scope, self.plan, approval)
        self.assertEqual(self.events, [('after', None)])

    def test_changed_body_comment_owner_or_missing_confirmation_blocks_all_writes(self):
        approval = self.preview()
        for change in [dict(body='新说明\n- [ ] 验收'), dict(assignees=[]), dict(comments=1),
                       dict(issue_dependencies_summary=dict(total_blocked_by=1))]:
            with patch.dict(self.raw[1], change), self.assertRaises(batch.VerificationError):
                batch.execute(self.scope, self.plan, approval)
        self.plan['tickets']['1']['verified'] = []
        with self.assertRaises(batch.VerificationError):
            self.preview()
        self.assertFalse(self.events)

    def test_scan_failure_and_changed_operator_block_before_post(self):
        approval = self.preview()
        with patch.object(batch.subprocess, 'run', side_effect=subprocess.CalledProcessError(1, 'scan')), \
                self.assertRaises(subprocess.CalledProcessError):
            batch.execute(self.scope, self.plan, approval)
        with patch.object(self.scope, 'actor', 'another'), self.assertRaises(batch.VerificationError):
            batch.execute(self.scope, self.plan, approval)
        self.assertFalse(self.events)

    def test_writes_target_only_the_confirmed_account_and_repo(self):
        with patch.object(batch, 'read_api', return_value={'login': 'reviewer'}) as actor, \
                patch.object(batch.subprocess, 'run') as command:
            payload = dict(body='交付记录')
            self.write_api(self.scope, 2, payload, comment=True)
            args, options = command.call_args
            self.assertEqual(args[0], ['gh', 'api', '--method', 'POST', f'repos/{REPO}/issues/2/comments',
                                       '--input', '-', '--silent'])
            self.assertEqual(json.loads(options['input']), payload)
            actor.return_value = {'login': 'another'}
            with self.assertRaises(batch.VerificationError):
                self.write_api(self.scope, 2, dict(state='closed'))
            command.assert_called_once()

    def test_existing_objections_or_untrusted_post_stop_delivery(self):
        self.raw[2]['comments'] = 1
        self.scope.rows[2] = (batch.parse_issue(self.raw[2]), self.raw[2])
        self.notes[2].append(dict(comment(2), body_html='<p>撤回验收，仍需复核</p>'))
        with self.assertRaisesRegex(batch.VerificationError, '否定或待办'):
            batch.template(self.scope)
        self.notes[2].clear()
        self.raw[2]['comments'] = 0
        approval = self.preview()
        with patch.object(batch.audit, 'audit', return_value=1), self.assertRaises(batch.VerificationError):
            batch.execute(self.scope, self.plan, approval)
        self.notes[2][0]['author_association'] = 'NONE'
        with self.assertRaisesRegex(batch.VerificationError, '本次账号'):
            batch.execute(self.scope, self.plan, approval)
        self.assertEqual(self.events, [('comment', 2), ('body', 2)])

    def test_deleted_comment_after_checklist_write_stops_before_close(self):
        approval = self.preview()

        def disappear(scope, number, payload, **kwargs):
            self.remote_write(scope, number, payload, **kwargs)
            if not kwargs.get('comment'):
                self.notes[number].clear()
                self.raw[number]['comments'] = 0

        with patch.object(batch, 'write', side_effect=disappear), self.assertRaises(batch.VerificationError):
            batch.execute(self.scope, self.plan, approval)
        self.assertEqual(self.events, [('comment', 2), ('body', 2)])

    def test_repair_must_contain_prior_merge_and_show_its_red_run(self):
        run = dict(id=81, run_attempt=2, path='.github/workflows/ci.yml', event='push', head_branch='reg',
                   head_sha=HEAD, repository=dict(full_name=REPO), status='completed', conclusion='failure')
        with patch.object(batch, 'pr_info', return_value=({}, HEAD)), patch.object(batch.audit, 'exact_run', return_value=run), \
                patch.object(batch.audit, 'contains_merge', side_effect=[False, True]):
            with self.assertRaises(batch.VerificationError):
                batch.history_note(6, REPO, MERGE)
            note = batch.history_note(6, REPO, MERGE)
            self.assertIn('failure', note)
            self.assertIn('/attempts/2', note)

    def test_native_dependencies_precede_parent_and_cycles_block(self):
        graph = {1: [], 2: [4], 3: [2], 4: []}
        self.assertEqual(batch.order(1, graph), [4, 2, 3, 1])
        self.assertEqual(graph[1], [])
        for invalid in ({1: [], 2: [1]}, {1: [], 2: [3], 3: [2]}):
            with self.assertRaises(batch.VerificationError):
                batch.order(1, invalid)

    def test_reopened_dependency_blocks_close_after_audit(self):
        self.scope.graph[1] = [2]
        self.plan['dependencies']['1'] = [2]
        self.raw[1]['issue_dependencies_summary']['total_blocked_by'] = 1

        def blockers(path, label):
            return [self.raw[2]] if '/issues/1/' in path else []

        def reopen_child(args):
            if args.closing == 1:
                self.raw[2].update(state='open', state_reason=None)
            return 0

        with patch.object(batch, 'list_rows', side_effect=blockers), patch.object(batch.audit, 'audit', side_effect=reopen_child):
            approval = self.preview()
            with self.assertRaisesRegex(batch.VerificationError, '依赖'):
                batch.execute(self.scope, self.plan, approval)
        self.assertIn(('state', 2), self.events)
        self.assertNotIn(('state', 1), self.events)

    def test_only_explicit_task_lines_can_change(self):
        body = '说明\r\n- [x] 原项\r\n- [ ] 新项\r\n'
        self.assertEqual(batch.checked_body(body, [3]), body.replace('[ ]', '[x]'))
        for lines in ([], [1], [2], [3, 3], [4], [True]):
            with self.assertRaises(batch.VerificationError):
                batch.checked_body(body, lines)
        with self.assertRaises(batch.VerificationError):
            batch.checked_body('```\n- [ ] 样例\n```', [2])

    def test_no_manual_decision_inferred_from_ci(self):
        item = batch.parse_issue(dict(issue(2), body_html='<p>人工验收</p>'))
        data = dict(summary='增加用例', verification='隔离测试通过', manual='', commits=[])
        with self.assertRaises(batch.VerificationError):
            batch.draft(item, data, MERGE, {MERGE}, '')
        with self.assertRaises(batch.VerificationError):
            batch.draft(item, dict(data, verification='隔离测试通过，人工验收已通过'), MERGE, {MERGE}, '')
        data['manual'] = '通过：已按计划人工复核'
        text = batch.draft(item, data, MERGE, {MERGE}, '')
        self.assertIn('人工验收：已通过', text)
        self.assertIn('/commit/' + MERGE, text)
        self.assertIn('人工验收：不适用', batch.draft(item, dict(data, manual='不适用：纯脚本'), MERGE, {MERGE}, ''))
        for change in (dict(verification='预计测试通过'), dict(verification='见附件'), dict(commits=[HEAD]), dict(manual='通过')):
            with self.assertRaises(batch.VerificationError):
                batch.draft(item, dict(data, **change), MERGE, {MERGE}, '')


class DeliveryTests(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.parent = dict(issue(320), sub_issues_summary={"total": 1})
        self.child = issue(322)
        self.pr = {"number": 325, "base": {"repo": {"full_name": REPO}, "ref": "reg"},
                   "merged_at": "2026-01-01T00:00:00Z",
                   "head": {"sha": HEAD}, "body_html": "<p>Refs #320 · Refs #322</p>",
                   "state": "closed", "merged": True, "draft": False, "merge_commit_sha": MERGE, "commits": 1}
        self.data = {ROOT + "/issues/320": self.parent,
                     ROOT + "/issues/320/sub_issues?per_page=100": [[self.child]],
                     ROOT + "/pulls/325": self.pr}
        self.run_info = {"id": 81, "run_attempt": 2, "repository": {"full_name": REPO},
                         "event": "push", "head_branch": "reg", "head_sha": MERGE,
                         "path": ".github/workflows/ci.yml", "status": "completed", "conclusion": "success"}
        self.jobs = [{"id": number, "name": name, "head_sha": MERGE, "run_id": 81, "run_attempt": 2,
                      "head_branch": "reg", "status": "completed", "conclusion": "success"}
                     for number, name in enumerate(NAMES, 1)]
        self.data[EXACT] = [{"total_count": 1, "workflow_runs": [self.run_info]}]
        self.data[SINCE_MERGE] = self.data[EXACT]
        self.data[JOBS] = [{"total_count": 4, "jobs": self.jobs}]
        self.data[ROOT + "/branches/reg"] = {"name": "reg", "commit": {"sha": MERGE}}
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": HEAD}]]
        self.comments = {number: comment(number) for number in (320, 322)}
        for number, record in self.comments.items():
            self.data[f"{ROOT}/issues/{number}/comments?per_page=100"] = [[record]]

    def check(self, expected, phase="before", *options):
        return self.run_check(expected, self.prepare_gh(self.data), SCRIPT, "320", "325", "--phase", phase, *options)

    def ci(self, expected, *options):
        return self.independent(expected, "--ci-only", "--pr", "325", *options)

    def independent(self, expected, *options):
        data = {ROOT: {"full_name": REPO}, **{key: value for key, value in self.data.items()
                if "/issues/" not in key and "/commits?" not in key and key != SINCE_MERGE}}
        self.run_check(expected, self.prepare_gh(data), SCRIPT, *options, controlled_time=True)
        return json.loads(self.stdout) if "--json" in options else self.stdout

    def open_pr(self):
        self.pr.update(merged=False, state="open", merged_at=None, merge_commit_sha="c" * 40)
        self.pr["base"]["sha"] = MERGE
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = {
            "status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}

    def pre_merge(self, expected, *options):
        return self.independent(expected, "--pre-merge", "--pr", "325", "--head-sha", HEAD,
                                "--base-sha", MERGE, "--json", *options)

    def test_batch_pr_info_does_not_require_independent_gate_options(self):
        with patch.object(batch, "read_api", return_value=self.pr):
            self.assertEqual(batch.pr_info(325, REPO), (self.pr, MERGE))
            self.open_pr()
            with self.assertRaises(batch.VerificationError):
                batch.pr_info(325, REPO)

    def test_baseline_without_pr_checks_only_the_pinned_tip(self):
        del self.data[ROOT + "/pulls/325"]
        report = self.independent(0, "--base-ci", "--base-sha", MERGE, "--json")
        self.assertEqual((report["base_sha"], report["pr"], report["result"]), (MERGE, None, "passed"))
        self.assertNotIn("merge_sha", report)
        self.assertIn("未核对 PR", self.independent(0, "--base-ci", "--base-sha", MERGE))

    def test_pre_merge_requires_frozen_open_pr_and_current_base_ancestor(self):
        self.open_pr()
        report = self.pre_merge(0)
        self.assertEqual((report["base_sha"], report["head_sha"], report["run_attempt"]), (MERGE, HEAD, 2))
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))
        self.assertNotIn("merge_sha", report)
        for change in (dict(draft=True), dict(state="closed", merged=True), dict(head={"sha": MERGE}),
                       dict(base=dict(self.pr["base"], ref="main")), dict(base=dict(self.pr["base"], sha=HEAD)),
                       dict(base=dict(self.pr["base"], repo={"full_name": "other/project"}))):
            self.data[ROOT + "/pulls/325"] = dict(self.pr, **change)
            self.assertEqual(self.pre_merge(1)["result"], "blocked")
        self.data[ROOT + "/pulls/325"] = dict(self.pr, head={})
        self.assertEqual(self.pre_merge(2)["result"], "unverified")
        self.data[ROOT + "/pulls/325"] = self.pr
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"].update(
            status="diverged", merge_base_commit={"sha": "d" * 40})
        self.assertIn("不包含", self.pre_merge(1)["reasons"][0])

    def test_pre_merge_rechecks_pr_and_remote_tip_after_reading_jobs(self):
        self.open_pr()
        for path, changed in (("/pulls/325", dict(self.pr, head={"sha": "c" * 40})),
                              ("/branches/reg", {"name": "reg", "commit": {"sha": HEAD}})):
            key = ROOT + path
            original = self.data[key]
            self.data[key] = {"sequence": [original, changed]}
            self.assertEqual(self.pre_merge(1)["result"], "blocked")
            self.data[key] = original

    def test_pre_merge_refreshes_ci_after_network_retry_during_final_check(self):
        self.open_pr()
        tip = self.data[ROOT + "/branches/reg"]
        self.data[ROOT + "/branches/reg"] = {"sequence": [tip, "network", tip]}
        success = runs(self.run_info)
        failed = runs(dict(self.run_info, run_attempt=3, conclusion="failure"))
        self.data[EXACT] = {"sequence": [success, success, failed]}
        jobs = [dict(job, run_attempt=3) for job in self.jobs]
        jobs[-1]["conclusion"] = "failure"
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 4, "jobs": jobs}]
        report = self.pre_merge(1, "--wait", "--timeout-minutes", "1")
        self.assertEqual((report["retries"], report["query_count"], report["elapsed_seconds"]), (1, 2, 30))
        self.assertEqual((report["run_attempt"], report["jobs"][NAMES[-1]]), (3, "failure"))

    def test_pre_merge_wait_never_follows_a_moving_baseline_or_ignores_failed_jobs(self):
        self.open_pr()
        self.jobs[2]["conclusion"] = "failure"
        report = self.pre_merge(1, "--wait")
        self.assertEqual((report["jobs"][NAMES[2]], report["query_count"]), ("failure", 1))
        self.jobs[2]["conclusion"] = "success"
        self.run_info["conclusion"] = "cancelled"
        self.assertEqual(self.pre_merge(1, "--wait")["conclusion"], "cancelled")
        self.run_info["conclusion"] = "success"
        self.data[EXACT] = {"sequence": [runs(), runs(self.run_info)]}
        self.assertEqual(self.pre_merge(0, "--wait")["query_count"], 2)
        self.data[EXACT] = runs()
        self.assertEqual(self.pre_merge(1)["result"], "blocked")
        self.data[ROOT + "/branches/reg"] = {"sequence": [self.data[ROOT + "/branches/reg"],
                                                        {"name": "reg", "commit": {"sha": HEAD}}]}
        self.assertEqual(self.pre_merge(1, "--wait")["query_count"], 2)

    def test_baseline_arguments_cannot_silently_select_another_gate(self):
        for args in (("--pre-merge", "--base-sha", MERGE), ("--pre-merge", "--pr", "325", "--base-sha", MERGE),
                     ("--base-ci", "--base-sha", MERGE, "--pr", "325"), ("--base-ci", "--base-sha", "private-input"),
                     ("--base-ci", "--base-sha", MERGE, "--branch", "main"), ("--base-ci", "--ci-only", "--pr", "325"),
                     ("--ci-only", "--pr", "325", "--head-sha", HEAD), ("320", "325", "--phase", "after", "--base-sha", MERGE)):
            self.run_check(2, self.prepare_gh({}), SCRIPT, *args)

    def test_ci_only_proves_exact_attempt_without_issue_or_comment_access(self):
        self.pr.pop("body_html")
        notice = dict(self.jobs[0], id=5, name="Notification", conclusion="skipped")
        self.data[JOBS] = [{"total_count": 5, "jobs": self.jobs[:2]},
                           {"total_count": 5, "jobs": self.jobs[2:] + [notice]}]
        report = self.ci(0, "--json")
        self.assertEqual((report["pr"], report["branch"], report["merge_sha"], report["contains_merge"]),
                         (325, "reg", MERGE, True))
        self.assertEqual((report["run_id"], report["run_attempt"], report["status"], report["conclusion"]),
                         (81, 2, "completed", "success"))
        self.assertEqual(report["url"], "https://github.com/example/project/actions/runs/81/attempts/2")
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))
        self.assertEqual((report["result"], report["reasons"], report["query_count"]), ("passed", [], 1))
        self.assertIn("CI 验收通过", self.ci(0))

    def test_ci_only_distinguishes_wrong_target_from_incomplete_evidence(self):
        for change, code, reason in (({"merged": False}, 1, "未合并"),
                                     ({"base": {"ref": "main", "repo": {"full_name": REPO}}}, 1, "目标分支"),
                                     ({"base": {"ref": "reg", "repo": {"full_name": "other/repo"}}}, 1, "目标仓库"),
                                     ({"merge_commit_sha": None}, 2, "合并提交"),
                                     ({"base": {"repo": {}}}, 2, "PR")):
            with self.subTest(change=change):
                self.data[ROOT + "/pulls/325"] = dict(self.pr, **change)
                report = self.ci(code, "--json")
                self.assertIsNone(report["merge_sha"])
                self.assertIn(reason, report["reasons"][0])
        self.data[ROOT + "/pulls/325"] = self.pr
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        compare = f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"
        self.data[compare] = {"status": "diverged", "base_commit": {"sha": MERGE},
                              "merge_base_commit": {"sha": "c" * 40}}
        self.assertIs(self.ci(1, "--json")["contains_merge"], False)
        self.data[compare] = {"status": "ahead"}
        self.assertIsNone(self.ci(2, "--json")["contains_merge"])

    def test_ci_only_does_not_infer_branch_membership_from_conflicting_evidence(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        compare = f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"
        for status, ancestor in (("ahead", "c" * 40), ("diverged", MERGE), ("behind", MERGE)):
            with self.subTest(status=status):
                self.data[compare] = {"status": status, "base_commit": {"sha": MERGE},
                                      "merge_base_commit": {"sha": ancestor}}
                report = self.ci(2, "--json")
                self.assertIsNone(report["contains_merge"])
                self.assertEqual(report["result"], "unverified")

    def test_ci_only_rejects_invalid_sources_or_incomplete_results_without_echoing_data(self):
        for change in ({"id": True}, {"run_attempt": 0}, {"event": "pull_request"}, {"head_sha": HEAD},
                       {"head_branch": "main"}, {"path": "other"}, {"repository": {"full_name": "other/project"}},
                       {"status": "private-state"}, {"conclusion": None}, {"conclusion": "private-response"}):
            with self.subTest(change=change):
                self.data[EXACT] = [{"total_count": 1, "workflow_runs": [dict(self.run_info, **change)]}]
                self.assertEqual(self.ci(2, "--json")["result"], "unverified")
        self.data[EXACT] = [{"total_count": 2, "workflow_runs": [self.run_info, dict(self.run_info, id=82)]}]
        self.assertIn("不唯一", self.ci(2))
        self.data[EXACT] = [{"total_count": 1, "workflow_runs": [self.run_info]}]
        for jobs in (self.jobs[:-1], self.jobs + self.jobs[:1],
                     *([dict(self.jobs[0], **change)] + self.jobs[1:] for change in (
                         {"run_attempt": 1}, {"run_id": 82}, {"head_branch": "main"}, {"head_sha": HEAD},
                         {"status": "private-state"}, {"conclusion": None}))):
            self.data[JOBS] = [{"total_count": len(jobs), "jobs": jobs}]
            self.assertIn("无法核实", self.ci(2))
        for response in ("denied", "truncated", [{"total_count": 5, "jobs": self.jobs}]):
            self.data[JOBS] = response
            self.assertTrue(self.ci(2, "--json")["reasons"])

    def test_ci_only_requires_named_distinct_job_entities_across_pages(self):
        unnamed = dict(self.jobs[0], id=5, conclusion="failure")
        del unnamed["name"]
        for extra in ([unnamed], [dict(unnamed, name=" ")], []):
            jobs = self.jobs + extra if extra else [dict(job, id=1) for job in self.jobs]
            self.data[JOBS] = [{"total_count": len(jobs), "jobs": jobs[:1]},
                               {"total_count": len(jobs), "jobs": jobs[1:]}]
            with self.subTest(count=len(jobs)):
                self.assertEqual(self.ci(2, "--json")["result"], "unverified")

    def test_ci_only_rechecks_identity_and_discards_all_jobs_on_attempt_change(self):
        first = runs(self.run_info)
        for changed in (runs(), runs(dict(self.run_info, id=82)), runs(dict(self.run_info, run_attempt=1)),
                        runs(self.run_info, self.run_info), runs(dict(self.run_info, event="pull_request"))):
            self.data[EXACT] = {"sequence": [first, changed]}
            self.assertEqual(self.ci(2, "--json")["result"], "unverified")
        for conclusion, code in (("failure", 1), ("success", 0)):
            next_run = dict(self.run_info, run_attempt=3, conclusion=conclusion)
            self.data[EXACT] = {"sequence": [first, runs(next_run)]}
            jobs = [dict(job, run_attempt=3) for job in self.jobs]
            jobs[-1]["conclusion"] = conclusion
            self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 4, "jobs": jobs}]
            report = self.ci(code, "--json")
            self.assertEqual(report["run_attempt"], 3)
            self.assertEqual(report["jobs"][NAMES[-1]], conclusion)
            self.assertEqual(report["conclusion"], conclusion)
        self.data[EXACT] = {"sequence": [first, runs(dict(self.run_info, conclusion="cancelled"))]}
        report = self.ci(1, "--json")
        self.assertEqual(report["conclusion"], "cancelled")
        self.assertNotIn("success", report["jobs"].values())

    def test_ci_only_waits_for_first_run_and_reports_only_changed_states(self):
        queued = runs(dict(self.run_info, status="queued", conclusion=None))
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [runs(), runs(), queued, queued, queued, queued, active, active,
                                         runs(self.run_info)]}
        empty = [{"total_count": 0, "jobs": []}]
        self.data[JOBS] = {"sequence": [empty, empty, empty, self.data[JOBS]]}
        once = self.ci(1, "--json")
        self.assertEqual((once["query_count"], once["elapsed_seconds"]), (1, 0))
        report = self.ci(0, "--wait", "--json")
        self.assertEqual((report["query_count"], report["elapsed_seconds"]), (6, 150))
        for state in ("未出现", "queued", "in_progress"):
            self.assertEqual(self.stderr.count(state), 1, self.stderr)
        self.assertEqual(report["result"], "passed")

    def test_ci_only_timeout_keeps_latest_attempt_without_resetting_deadline(self):
        active = dict(self.run_info, status="in_progress", conclusion=None)
        self.data[EXACT] = {"sequence": [runs(), runs(active), runs(dict(active, run_attempt=3))]}
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 1, "jobs": [
            dict(self.jobs[0], status="in_progress", conclusion=None, run_attempt=3)]}]
        report = self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        self.assertEqual((report["elapsed_seconds"], report["query_count"]), (60, 2))
        self.assertEqual((report["run_attempt"], report["status"]), (3, "in_progress"))
        self.assertEqual(report["jobs"][NAMES[0]], "in_progress")
        self.assertIn("超时", "".join(report["reasons"]))

    def test_ci_only_retries_only_transient_network_failures_within_one_budget(self):
        self.data[EXACT] = {"sequence": ["network", "network", "network", runs(self.run_info)]}
        self.assertIn("网络", self.ci(2))
        recovered = self.ci(0, "--wait", "--json")
        self.assertEqual((recovered["retries"], recovered["elapsed_seconds"]), (3, 90))
        limited = self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        self.assertEqual(limited["elapsed_seconds"], 60)
        self.assertIn("超时", limited["reasons"][-1])
        self.data[JOBS] = {"sequence": ["network", self.data[JOBS]]}
        exhausted = self.ci(2, "--wait", "--json")
        self.assertEqual((exhausted["retries"], exhausted["elapsed_seconds"]), (3, 90))
        self.assertIn("网络", exhausted["reasons"][-1])
        for response in ("denied", "truncated"):
            self.data[EXACT] = {"sequence": [response, runs(self.run_info)]}
            report = self.ci(2, "--wait", "--json")
            self.assertEqual((report["retries"], report["elapsed_seconds"]), (0, 0))

    def test_ci_only_stops_on_cancellation_even_if_branch_advanced_and_on_terminal_jobs(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = {
            "status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[EXACT.replace(MERGE, HEAD)] = runs(dict(self.run_info, id=82, head_sha=HEAD))
        self.run_info["conclusion"] = "cancelled"
        report = self.ci(1, "--wait", "--json")
        self.assertEqual((report["merge_sha"], report["conclusion"], report["elapsed_seconds"]),
                         (MERGE, "cancelled", 0))
        self.run_info.update(status="in_progress", conclusion=None)
        for conclusion in ("failure", "cancelled", "skipped"):
            self.jobs[0]["conclusion"] = conclusion
            report = self.ci(1, "--wait", "--json")
            self.assertEqual((report["jobs"][NAMES[0]], report["elapsed_seconds"]), (conclusion, 0))

    def test_ci_only_does_not_retry_after_observing_a_terminal_failure(self):
        jobs = self.data[JOBS]
        options = ("--wait", "--timeout-minutes", "1", "--json")
        for source in ("run", "job"):
            with self.subTest(source=source):
                if source == "run":
                    self.data[EXACT] = runs(dict(self.run_info, conclusion="cancelled"))
                    self.data[JOBS] = "network"
                else:
                    active = runs(dict(self.run_info, status="in_progress", conclusion=None))
                    self.data[EXACT] = {"sequence": [active, "network"]}
                    self.jobs[0]["conclusion"] = "failure"
                    self.data[JOBS] = jobs
                report = self.ci(2, *options)
                self.assertEqual((report["elapsed_seconds"], report["retries"]), (0, 0))
                if source == "run":
                    self.assertEqual(report["conclusion"], "cancelled")
                else:
                    self.assertEqual(report["jobs"][NAMES[0]], "failure")
                self.assertIn("网络", "".join(report["reasons"]))

    def test_ci_only_keeps_same_attempt_failures_and_invalid_evidence(self):
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        success = runs(self.run_info)
        green = self.data[JOBS]
        for conclusion in ("failure", "cancelled", "skipped", None):
            with self.subTest(conclusion=conclusion):
                job = dict(self.jobs[0], conclusion=conclusion)
                if conclusion is None:
                    del job["status"]
                self.data[EXACT] = {"sequence": [active, success]}
                self.data[JOBS] = {"sequence": [[{"total_count": 1, "jobs": [job]}], green]}
                report = self.ci(1 if conclusion else 2, "--wait", "--json")
                self.assertEqual(report["elapsed_seconds"], 0)
                if conclusion:
                    self.assertEqual(report["jobs"][NAMES[0]], conclusion)
        self.data[JOBS] = green
        failed = runs(dict(self.run_info, conclusion="failure"))
        for transitions in ([failed, active, success], [failed, success], [success, active, success]):
            with self.subTest(rollback=len(transitions)):
                self.data[EXACT] = {"sequence": transitions}
                report = self.ci(1, "--wait", "--json")
                self.assertEqual(report["elapsed_seconds"], 0)

    def test_ci_only_does_not_reuse_a_success_that_changed_status_during_verification(self):
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [runs(self.run_info), active]}
        report = self.ci(1, "--json")
        self.assertEqual((report["status"], report["result"]), ("in_progress", "blocked"))
        self.assertNotIn("success", report["jobs"].values())
        self.data[EXACT] = {"sequence": [active, runs(self.run_info)]}
        self.data[JOBS] = {"sequence": [[{"total_count": 0, "jobs": []}], self.data[JOBS]]}
        report = self.ci(0, "--wait", "--json")
        self.assertEqual(report["elapsed_seconds"], 0)
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))

    def test_argument_errors_do_not_echo_private_input(self):
        for args in (("--pr", "private-input"), ("--wait", "--timeout-minutes", "private-input"),
                     ("--phase", "private-input"), ("--private-option",)):
            with self.subTest(option=args[0]):
                self.run_check(2, self.prepare_gh({}), SCRIPT, "--ci-only", *args)
                self.assertIn("--pr", self.stderr)

    def test_ci_only_rejects_mixed_arguments_before_querying_and_supports_other_targets(self):
        for args in (("--ci-only",), ("--ci-only", "--pr", "0"), ("--ci-only", "--pr", "325", "--phase", "after"),
                     ("--ci-only", "--pr", "325", "--timeout-minutes", "1"),
                     ("--ci-only", "--pr", "325", "--wait", "--timeout-minutes", "0"),
                     ("320", "325", "--phase", "before", "--wait"), ("320", "325")):
            self.run_check(2, self.prepare_gh({}), SCRIPT, *args)
        self.pr["base"]["ref"] = "release/test"
        self.data[ROOT + "/branches/release%2Ftest"] = {"name": "release/test", "commit": {"sha": MERGE}}
        self.run_info["head_branch"] = "release/test"
        self.data[EXACT.replace("branch=reg", "branch=release%2Ftest")] = runs(self.run_info)
        for job in self.jobs:
            job["head_branch"] = "release/test"
        self.assertEqual(self.ci(0, "--branch", "release/test", "--json")["branch"], "release/test")

    def test_ci_only_does_not_repeat_identical_progress_when_jobs_change(self):
        self.run_info.update(status="in_progress", conclusion=None)
        self.data[JOBS] = {"sequence": [[{"total_count": 0, "jobs": []}], self.data[JOBS]]}
        self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        messages = self.stderr.splitlines()
        self.assertEqual(len(messages), len(set(messages)), messages)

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

    def test_merge_ci_changes_during_verification_require_a_fresh_check(self):
        for phase in ("before", "after"):
            for change, outcome in (({"run_attempt": 3, "conclusion": "failure"}, "失败"),
                                    ({"run_attempt": 3}, "成功"), ({"id": 82}, "成功"),
                                    ({"status": "in_progress", "conclusion": None}, "运行中"),
                                    ({"conclusion": "cancelled"}, "取消")):
                with self.subTest(phase=phase, change=change):
                    observed = {**self.run_info, **change}
                    self.data[SINCE_MERGE] = [{"total_count": 1, "workflow_runs": [observed]}]
                    report = self.check(1, phase)
                    self.assertIn("阻塞：合并提交 CI 在检查期间发生变化", report)
                    self.assertIn(f"{outcome} https://github.com/{REPO}/actions/runs/"
                                  f"{observed['id']}/attempts/{observed['run_attempt']}", report)
                    self.assertNotIn("合并提交 CI：成功", report)

    def test_known_run_failure_survives_job_lookup_error(self):
        self.run_info["conclusion"] = "failure"
        self.data[JOBS] = "denied"
        report = self.check(2)
        self.assertIn("阻塞：合并提交 CI：失败", report)
        self.assertIn("无法核实", report)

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
        self.data[SINCE_MERGE] = [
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

    def test_intermediate_runs_have_individual_relationships_even_without_tip_ci(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        middle, unrelated = "c" * 40, "d" * 40
        for commit in (HEAD, middle, unrelated):
            self.data[f"{ROOT}/compare/{MERGE}...{commit}?per_page=1"] = {
                "status": "diverged" if commit == unrelated else "ahead",
                "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[SINCE_MERGE] = [
            {"total_count": 3, "workflow_runs": [dict(self.run_info, id=83, head_sha=unrelated)]},
            {"total_count": 3, "workflow_runs": [dict(self.run_info, id=82, head_sha=middle), self.run_info]}]
        self.run_info["conclusion"] = "cancelled"
        report = self.check(1)
        self.assertIn("合并提交 CI：取消", report)
        self.assertIn("分支最新提交 CI：未运行", report)
        self.assertIn(f"替代候选：{middle} 包含合并提交", report)
        self.assertIn(f"替代候选：{unrelated} 未证实包含合并提交", report)
        self.assertIn("成功 https://github.com/example/project/actions/runs/82/attempts/2", report)
        self.assertIn("不能替代", report)

    def test_parent_only_cannot_vouch_for_undeclared_child_without_evidence(self):
        self.pr["body_html"] = "<p>Refs #320</p>"
        self.child["comments"] = 0
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[]]
        for phase in ("before", "after"):
            self.assertIn("待人工确认：未声明子工单归属：#322", self.check(1, phase))

    def test_only_explicit_declarations_define_delivery_scope(self):
        self.parent["sub_issues_summary"]["total"] = 2
        self.data[ROOT + "/issues/320/sub_issues?per_page=100"][0].append(issue(321))
        self.pr["body_html"] = ('<p>背景 #321</p><pre>Refs #321</pre><blockquote>Refs #321</blockquote>'
                                '<p>Refs <a href="https://github.com/example/project/issues/320">#320</a>'
                                '<br>Closes #322</p>')
        report = self.check(1)
        self.assertIn("PR 声明：#320、#322", report)
        self.assertIn("未声明：#321", report)
        self.assertIn("待人工确认：未声明子工单归属：#321", report)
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

    def test_thanks_do_not_replace_delivery_but_corrections_still_block(self):
        self.child["comments"] = 3
        later = dict(comment(322), id=423, body_html="谢谢，辛苦了！")
        thanks = dict(later, id=424)
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[self.comments[322]], [later, thanks]]
        self.assertIn("issuecomment-422", self.check(0))
        for note in ("撤回此前结论", "实测未通过", "原验收结论无效", "不认可此前交付", "仍有待办", "待补充证据",
                     "改动：补充校验，验证：回归测试通过"):
            with self.subTest(note=note):
                later["body_html"] = note
                self.assertIn("待人工确认：#322", self.check(1))
        later["body_html"] = comment(322)["body_html"]
        self.assertIn("issuecomment-423", self.check(0))

    def test_permalink_must_target_this_merge_or_a_commit_listed_in_this_pr(self):
        self.pr["commits"] = 2
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": "c" * 40}], [{"sha": HEAD}]]
        record = self.comments[322]
        original = record["body_html"]
        record["body_html"] = original.replace(MERGE, HEAD)
        self.assertIn(f"https://github.com/{REPO}/commit/{HEAD}", self.check(0))
        for invalid in (original.replace(MERGE, "d" * 40), original.replace(MERGE, MERGE[:7]),
                        original.replace(REPO, "other/project"), original.replace(MERGE, MERGE + "?x"),
                        original.replace("/commit/", "/blob/")):
            with self.subTest(invalid=invalid):
                record["body_html"] = invalid
                self.assertIn("#322 缺少本次交付的永久提交链接", self.check(1))
        for hidden in (f"<blockquote>{original}</blockquote>", f"<pre>{original}</pre>", f"<!--{original}-->"):
            record["body_html"] = hidden
            self.assertIn("#322 缺少可信交付记录", self.check(1))

    def test_change_summary_is_not_a_verification_result(self):
        record = self.comments[322]
        original = record["body_html"].replace("<p>验证：隔离回归测试通过。</p>", "")
        for phase in ("before", "after"):
            for summary in ("新增测试通过率统计", "调整 CI 通过后的通知", "记录回归测试通过"):
                with self.subTest(phase=phase, summary=summary):
                    record["body_html"] = original.replace("实现工单清单核对", summary)
                    self.assertIn("待人工确认：#322 验证说明", self.check(1, phase))

    def test_summary_and_verification_need_distinct_evidence(self):
        record = self.comments[322]
        original = record["body_html"].replace("验证：隔离回归测试通过。", "隔离回归测试通过。")
        for phase in ("before", "after"):
            with self.subTest(phase=phase):
                record["body_html"] = original.replace("实现工单清单核对", "新增测试通过率统计")
                self.assertIn("交付评论：", self.check(0, phase))
                record["body_html"] = original.replace("改动：实现工单清单核对。", "")
                self.assertIn("#322 缺少改动摘要", self.check(1, phase))
                record["body_html"] = original.replace("隔离回归测试通过。", "验证：统计测试通过率。")
                self.assertIn("#322 验证说明", self.check(1, phase))

    def test_partial_or_predicted_success_is_not_verification(self):
        record = self.comments[322]
        original = record["body_html"]
        for phase in ("before", "after"):
            for note in ("预计隔离测试通过，实际未执行", "单元测试通过，集成测试尚未执行", "测试通过，浏览器验收已跳过",
                         "预计隔离测试通过", "测试通过，但验收结论已撤销", "仅当 CI 通过，才发送通知。",
                         "验证：单元测试通过，集成测试没跑。", "验证：仅部分测试通过。", "回归通过，跳过用例：浏览器验收。",
                         "隔离测试通过。</p><p>集成测试还没执行。", "单元测试通过，浏览器验收未跑。",
                         "隔离测试通过（仅 3/5 项）。", "单元测试通过，集成测试未实际执行。",
                         "单元测试通过，集成测试只通过了一部分。", "改动：集成测试仅部分通过。</p><p>验证：单元测试通过。"):
                with self.subTest(phase=phase, note=note):
                    record["body_html"] = original.replace("验证：隔离回归测试通过。", note)
                    self.assertIn("待人工确认：#322 验证说明", self.check(1, phase))

    def test_complete_results_are_not_partial(self):
        record = self.comments[322]
        original = record["body_html"]
        for note in ("前后端两部分测试全部通过。", "隔离回归测试通过！", "测试通过（5/5 项）。",
                     "当前分支测试通过。", "回归测试通过，覆盖仅当 CI 通过才通知的场景。"):
            with self.subTest(note=note):
                record["body_html"] = original.replace("隔离回归测试通过。", note)
                self.assertIn("关单前检查通过", self.check(0))

    def test_summary_describing_cancelled_runs_is_not_a_cancelled_verification(self):
        record = self.comments[322]
        record["body_html"] = record["body_html"].replace("实现工单清单核对", "区分 CI 取消、跳过和替代运行")
        self.assertIn("关单前检查通过", self.check(0))
        record["body_html"] += "<p>浏览器验收已取消</p>"
        self.assertIn("待人工确认：#322 验证说明", self.check(1))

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
