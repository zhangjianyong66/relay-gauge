"""独立页面回放的入口与证据边界；不启动数据库。"""

import hashlib
from itertools import product
import json
from pathlib import Path
import tempfile
import unittest
from copy import deepcopy
from unittest.mock import patch

import check_db_traffic
import test_manifest
import db_traffic
import run_tests


LEGACY = dict(Client='state', Overview='legacy', History='legacy')
CURRENT = dict(Client='workbench', Overview='live', History='paged')


class TrafficViewTests(unittest.TestCase):
    def test_views_never_enter_the_weighted_schedule(self):
        args = run_tests.parse_args(['db-traffic', '--views', '--smoke'])
        self.assertTrue(args.views)
        for argv in (['quick'], ['db-traffic', '--smoke', '--mixed-only'],
                     ['db-traffic', '--formal', '--report', 'unused.json']):
            with self.assertRaises(SystemExit):
                run_tests.parse_args([*argv, '--views'])
        self.assertEqual(len(db_traffic.parameters(False, 8)['plan']), 50)
        plan = db_traffic.parameters(False, 8, views=True)['plan']
        self.assertEqual(len(plan), 40)
        for index, name in enumerate(('group-idle', 'group-generating', 'home', 'view-mix')):
            self.assertEqual(plan[index*10:index*10+10], [
                [name, pair, arm] for pair in range(1, 6) for arm in ('AB' if pair % 2 else 'BA')])

    def test_views_require_complete_timed_business_and_separate_verification(self):
        report = self.report(True)
        traffic = report['traffic']
        check_db_traffic.verify_report(report, smoke=True, views=True)
        with self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, smoke=True)
        self.assertEqual(traffic['verdict'], '不可判定')
        self.assertNotIn('overall', traffic['comparisons'])
        text = '\n'.join(check_db_traffic.markdown(traffic))
        for label in ('分组持续生成', '轮次 P95', '订阅', '最大贡献', 'state/legacy/legacy'):
            self.assertIn(label, text)
        window = traffic['windows'][3]
        for stage in ('Warmup', 'Work'):
            work = window[stage]
            for change in (dict(WatchMS=0), dict(WatchMS=work['WatchMS']+1001), dict(Generated=0),
                           dict(Page=dict(work['Page'], Calls=False)), dict(Page=dict(work['Page'], Visible=1)), dict(Page=dict(work['Page'], Progress=1)),
                           dict(Page=dict(work['Page'], MaxLagMS=1001)), dict(Page=dict(work['Page'], Works=0)),
                           dict(Workspace=dict(work['Workspace'], Started=0, Completed=0))):
                with patch.dict(work, change), patch.dict(report['go_runs'][-5], window=db_traffic.evidence(window, 1)):
                    with self.assertRaises(ValueError):
                        check_db_traffic.verify_report(report, views=True)

    def test_views_build_uses_candidate_source_without_rewriting_baseline(self):
        args = run_tests.parse_args(['db-traffic', '--views', '--baseline', 'HEAD'])
        frozen = dict(commits=dict(A='1'*40, B='2'*40))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            def source(root, commit, arm):
                tree = root / ('source-' + arm)
                pkg = tree / test_manifest.TRAFFIC_PACKAGE
                pkg.mkdir(parents=True)
                (tree / 'web').mkdir()
                (pkg / 'db_traffic_test.go').write_text('original')
                (pkg / 'db_traffic_workload_test.go').write_text('trafficWork{Contract: "workbench"}')
                api = '/api/state' if arm == 'A' else '/api/workbench/changes /api/workbench/config /api/workbench/summary /api/workbench/filter /api/workbench/events'
                overview = '/api/codex/overview/period /api/codex/requests /api/codex/channel-stats '
                if arm == 'A':
                    overview += '/api/codex/overview? /api/codex/overview/cache /api/codex/overview/latency'
                else:
                    overview += '/api/codex/overview/live /api/codex/overview/trend summary: "1" channelSnapshot'
                    api += ' rankingSnapshot query.Get("summary")'
                (tree / 'web/relay-overview.js').write_text(overview)
                (tree / 'web/app.js').write_text(api+' /api/group-rankings')
                for name in ('codex_channel_stats_http.go', 'group_rankings.go'):
                    (pkg / name).write_text('HistoryPage setHistoryPage' if arm == 'B' else '')
                api += ' '+overview+' /api/group-rankings'
                (pkg / 'http.go').write_text(api)
                (tree / 'testdata').mkdir()
                (tree / 'testdata/db_traffic_views_test.go').write_text(arm)
                return tree

            def compile_binary(path, env, source, *, flags):
                overlays = [value.split('=', 1)[1] for value in flags if value.startswith('-overlay=')]
                self.assertEqual(len(overlays), 1)
                files = json.loads(Path(overlays[0]).read_text())['Replace']
                self.assertIn('B', [Path(value).read_text() for value in files.values()])
                self.assertEqual((source / test_manifest.TRAFFIC_PACKAGE / 'db_traffic_test.go').read_text(), 'original')
                path.write_text(path.name)

            with patch.object(db_traffic, 'extract', source), patch.object(db_traffic, 'compile_test', compile_binary):
                db_traffic.build(root, {}, args, frozen)
            self.assertEqual(frozen['page_fixture'], hashlib.sha256(b'B').hexdigest())
            self.assertEqual(frozen['page_clients'], dict(A=LEGACY, B=CURRENT))
            self.assertIn('const pageOverview = "live"', (root / 'client-B.go').read_text())
            self.assertIn('const pageHistory = "paged"', (root / 'client-B.go').read_text())
            for arm in 'AB':
                self.assertIn('result.Contract = "workbench"', (root / f'client-{arm}.go').read_text())
            candidate = root / 'source-B'
            fixture = candidate / test_manifest.TRAFFIC_PACKAGE / 'db_traffic_workload_test.go'
            with self.assertRaises(RuntimeError):
                db_traffic.view_overlay(root, candidate, 'B', frozen, 'current')
            fixture.write_text('trafficWork{Contract: "current"}')
            db_traffic.view_overlay(root, candidate, 'B', frozen, 'current')
            adapter = (root / 'client-B.go').read_text()
            self.assertIn('result.Contract = "current"', adapter)
            self.assertIn('result.BillingCalls = work.billingCalls.Swap(0)', adapter)
            for path, marker in [('web/relay-overview.js', '/api/codex/overview/live'),
                                 ('web/app.js', 'rankingSnapshot'), ('internal/relaygauge/http.go', 'query.Get("summary")')]:
                original = (candidate / path).read_text()
                (candidate / path).write_text(original.replace(marker, ''))
                with self.assertRaises(RuntimeError):
                    db_traffic.view_overlay(root, candidate, 'B', frozen, 'current')
                (candidate / path).write_text(original)

    def test_page_window_must_use_the_shared_fixture(self):
        report = self.report(True)
        with patch.dict(report['traffic'], page_fixture='7'*64), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)
        for field, wrong in [('Overview', 'live'), ('History', 'paged')]:
            with patch.dict(report['traffic']['page_clients'], B=dict(LEGACY, **{field: wrong})), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report, views=True)
        run = report['go_runs'][-1]
        with patch.dict(run, test=test_manifest.TRAFFIC_WINDOW), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)

    def test_views_resume_rechecks_discarded_business_and_meter_coverage(self):
        from test_run_tests import TrafficTests
        replay = TrafficTests().replay
        windows = self.report(True)['traffic']['windows']
        with patch.dict(windows[0], MainReady=[True, False]):
            self.assertIn('main-ready', db_traffic.measure(windows[0], 'group-idle', 1, 'A', True)['gaps'])
        retry = deepcopy(windows[0])
        retry['Nodes'][1]['Rows'][1]['Pool'] = 'main'
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                replay(directory, [retry, windows[0], KeyboardInterrupt()], views=True)
            with self.assertRaisesRegex(RuntimeError, '不匹配'):
                replay(directory, windows, resume=True)
            report = replay(directory, windows[1:], resume=True, views=True)
        check_db_traffic.verify_report(report, views=True)
        traffic = report['traffic']
        self.assertEqual(traffic['restored_attempts'], 2)
        discarded, = traffic['discarded']
        self.assertIn('node.1.ranking', discarded['gaps'])
        discarded['Warmup']['Page']['Groups'] = 0
        report['go_runs'][-9]['window'] = db_traffic.evidence(discarded, 1)
        with self.assertRaisesRegex(ValueError, '非法补采'):
            check_db_traffic.verify_report(report, views=True)
        for node in windows[4]['Nodes']:
            node['Rows'][1]['Business'] = 'other'
        self.assertIn('node.1.overview', db_traffic.measure(windows[4], 'home', 1, 'A', True)['gaps'])
        for row in windows[6]['Nodes'][1]['Rows']:
            if row['Business'] in ('channels', 'history'):
                row['Business'] = 'other'
        self.assertCountEqual(db_traffic.measure(windows[6], 'view-mix', 1, 'A', True)['gaps'],
                              ['node.1.history', 'node.1.channels'])

    def report(self, smoke):
        from test_run_tests import TrafficTests
        report = TrafficTests().sample_report(smoke, no_billing='' if smoke else 'B')
        traffic = report['traffic']
        traffic.update(parameters=db_traffic.parameters(smoke, 8, views=True), page_fixture='9'*64,
                       page_clients={'A': LEGACY, 'B': LEGACY if smoke else CURRENT})
        old = traffic['windows']
        runs = report['go_runs'][:-len(old)]
        sample_run = report['go_runs'][-1]
        traffic['windows'] = []
        for scenario, pair, arm in traffic['parameters']['plan']:
            window = deepcopy(old[int(arm == 'B')])
            window.update(scenario=scenario, pair=pair, arm=arm, MainReady=[True, True])
            home = scenario in ('home', 'view-mix')
            groups = scenario != 'home'
            mix = scenario == 'view-mix'
            for node in window['Nodes']:
                row = node['Rows'][0]
                if groups:
                    node['Rows'].append(dict(row, Pool='ranking', Business='ranking'))
                if home:
                    node['Rows'].append(dict(row, Business='overview'))
                if mix:
                    node['Rows'].extend(dict(row, Business=name) for name in ('history', 'channels'))
                size = len(node['Rows'])
                node['Total'] = {key: value * size for key, value in node['Total'].items()}
            for key in ('Questions', 'Connections', 'Sent', 'Received'):
                window['After'][key] *= size
            works = 1002
            for phase, seconds in zip(('Warmup', 'Work'), db_traffic.durations(smoke)):
                work = window[phase]
                new = traffic['page_clients'][arm]['Client'] == 'workbench'
                generating = scenario == 'group-generating'
                due = (1 if smoke else seconds // 10) if generating else 0
                rounds = 3 if generating and smoke else seconds // 2 if generating else (
                    max(1, seconds // (15 if home else 30 if new else 5)))
                work.update(WatchMS=seconds*1000, Due=due, Generated=due, Page=dict(
                    Fixture='9'*64, Works=works, MaxLagMS=1, Progress=2*due, Visible=2*due, Calls=due,
                    Home=2*rounds*home, Groups=2*rounds*groups, Lists=2*rounds*mix, Channels=2*rounds*mix,
                    Rankings=2*(rounds if mix else int(groups)), **traffic['page_clients'][arm]))
                works += due
                for op, n in [('Workspace', 2*rounds), ('Subscriptions', 2*(home + (groups and new)))]:
                    work[op].update(Started=n, Completed=n, P95MS=1 if op == 'Workspace' else seconds*1000 if n else 0)
            window = db_traffic.measure(window, scenario, pair, arm, smoke)
            traffic['windows'].append(window)
            run = deepcopy(sample_run)
            run['test'] = 'TestDBTrafficViewsMySQL'
            run['tests'] = {test_manifest.TRAFFIC_GO_PACKAGE + '/' + run['test']: dict(status='pass')}
            run.update(build='B' if smoke else arm, window=db_traffic.evidence(window, 1))
            runs.append(run)
        traffic['batches'][0]['attempts'] = len(traffic['windows'])
        report['go_runs'] = runs
        report['orchestrator_passed'] += unittest.TestLoader().getTestCaseNames(TrafficViewTests)
        report['orchestrator_count'] = len(report['orchestrator_passed'])
        traffic['verdict'] = db_traffic.evaluate(traffic)
        return report

    def test_view_report_with_node_contracts_uses_only_page_trajectories(self):
        report = self.report(False)
        traffic = report['traffic']
        traffic.update(fixtures={'A': db_traffic.P3_FIXTURE, 'B': 'b' * 64},
                       contracts={'A': 'current', 'B': 'workbench'})
        runs = report['go_runs'][-len(traffic['windows']):]
        for window, run in zip(traffic['windows'], runs):
            for phase in ('Warmup', 'Work'):
                window[phase].update(Contract=traffic['contracts'][window['arm']], BillingCalls=0)
            run['window'] = db_traffic.evidence(window, 1)
        check_db_traffic.verify_report(report, views=True)
        self.assertIn('页面工作量', db_traffic.contract_summary(traffic))
        with patch.dict(traffic['parameters'], workbench_scenarios={}), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)
        with patch.dict(traffic['parameters']['scenarios'], home=[0, 0]), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)
        with patch.dict(traffic, waves=[]), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)

    def test_page_work_is_independent_of_billing_and_progress_contracts(self):
        report = self.report(False)
        traffic = report['traffic']
        self.assertNotIn('workbench_scenarios', db_traffic.parameters(False, 8, views=True, workbench=True))
        # The same client can run before or after a billing or node-scope change.
        for window in traffic['windows']:
            if window['pair'] != 1:
                continue
            client = db_traffic.page_client(traffic, window['arm'])
            for overview, history, contract in product(('legacy', 'live'), ('legacy', 'paged'),
                                                        ('p0', 'no-billing', 'current', 'workbench')):
                profile = dict(client, Overview=overview, History=history)
                for phase in ('Warmup', 'Work'):
                    work = window[phase]
                    work['Page'].update(profile)
                    work.pop('Contract', None)
                    work.pop('BillingCalls', None)
                    if contract != 'p0':
                        work.update(Contract=contract, BillingCalls=0)
                with self.subTest(scenario=window['scenario'], client=profile, contract=contract):
                    self.assertEqual(db_traffic.validate_work(window, False, contract, profile), [])
                    with patch.dict(window['Work'], BillingCalls=1):
                        self.assertIn('Work.billing', db_traffic.validate_work(window, False, contract, profile))
                    if contract in ('current', 'workbench'):
                        with patch.dict(window['Nodes'][1]['Rows'][1], Business='progress'):
                            self.assertIn('node.1.progress', db_traffic.validate_work(window, False, contract, profile))

    def test_page_thresholds_cannot_offset_each_other(self):
        report = self.report(False)
        traffic = report['traffic']
        check_db_traffic.verify_report(report, views=True)
        self.assertEqual(traffic['verdict'], '页面专项达标')
        for scenario, sql, volume in [('group-idle', 20, 5), ('group-generating', 50, 20), ('home', 50, 30), ('view-mix', 50, 30)]:
            for extra_sql, extra_bytes, verdict in [(0, 0, '达标'), (1, 0, '未达标'), (0, 1, '未达标')]:
                changed = deepcopy(traffic)
                for sample in changed['windows']:
                    if sample['scenario'] == scenario and sample['arm'] == 'B':
                        scale = 10 if scenario == 'view-mix' else 4
                        sample['total'].update(SQL=scale*(sql+extra_sql), Sent=scale*volume, Received=scale*(volume+extra_bytes))
                self.assertEqual(db_traffic.evaluate(changed), '页面专项'+verdict)
                self.assertEqual(changed['comparisons'][scenario]['verdict'], verdict)
        with patch.dict(traffic['comparisons']['home'], verdict='未达标'), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)
        traffic['builds']['A'] = traffic['builds']['B']
        self.assertEqual(db_traffic.evaluate(traffic), '同版基线')
