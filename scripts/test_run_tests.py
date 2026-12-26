#!/usr/bin/env python3
"""Regression tests for the test runner's affected-file and safety decisions."""

from contextlib import contextmanager, nullcontext, redirect_stdout
from copy import deepcopy
import errno
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
from types import SimpleNamespace

from check_mysql_faults import REQUIRED_SELF_TESTS
import check_db_traffic
from test_runner_coordination import CoordinationTests
from test_db_traffic_views import TrafficViewTests
from test_db_traffic_reads import ReadTrafficTests
from test_db_traffic_pools import PoolTrafficTests
import run_tests
import test_manifest
import db_traffic
import test_mysql_lifecycle as faults
from test_mysql_repeat import RepeatScenarios, synthetic_storage


class TrafficTests(unittest.TestCase):
    def test_formal_freeze_rejects_dirty_inputs_but_smoke_marks_them(self):
        with patch('subprocess.check_output', side_effect=['1' * 40, ' M internal/example.go']):
            with self.assertRaisesRegex(RuntimeError, '未提交'):
                db_traffic.freeze(None, False)
        with patch('subprocess.check_output', side_effect=['1' * 40, '?? scripts/example.py']):
            frozen = db_traffic.freeze(None, True)
        self.assertTrue(frozen['dirty'])
        self.assertEqual(frozen['commits'], dict(A='1' * 40, B='1' * 40))

    def test_checkpoint_rejects_mixed_versions_and_broken_sequences(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'traffic'
            manifest = dict(builds={'A': 'original'})
            checkpoint = db_traffic.Checkpoint(root, manifest, False)
            checkpoint.save(dict(window=1))
            checkpoint.save(dict(window=2))
            saved = db_traffic.Checkpoint(root, manifest, True)
            self.assertEqual(list(saved.records()), [dict(window=1), dict(window=2)])
            with self.assertRaisesRegex(RuntimeError, '不匹配'):
                db_traffic.Checkpoint(root, dict(builds={'A': 'changed'}), True)
            other = db_traffic.Checkpoint(Path(directory) / 'other', dict(builds={'A': 'changed'}), False)
            other.save(dict(window=1))
            (root / '001.json').write_bytes((other.root / '001.json').read_bytes())
            with self.assertRaisesRegex(RuntimeError, '损坏'):
                list(db_traffic.Checkpoint(root, manifest, True).records())
            (root / '001.json').unlink()
            with self.assertRaisesRegex(RuntimeError, '不连续'):
                list(db_traffic.Checkpoint(root, manifest, True).records())

    def test_checkpoint_options_are_exclusive(self):
        for args in [['full', '--resume', 'old'], ['db-traffic', '--resume', 'old', '--checkpoint', 'new']]:
            with self.assertRaises(SystemExit):
                run_tests.parse_args(args)

    def test_report_must_stay_outside_checkpoint_directory(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'traffic'
            root.mkdir()
            (root / 'manifest.json').write_text('{}')
            nested = root / 'nested'
            nested.mkdir()
            alias = Path(directory) / 'alias'
            alias.symlink_to(root, target_is_directory=True)
            fresh = Path(directory) / 'fresh'
            for option, checkpoint, report in [('--checkpoint', fresh, fresh),
                                               ('--resume', root, root / 'resume.json'),
                                               ('--resume', root, alias / 'nested' / 'report.json'),
                                               ('--resume', alias, nested / '..' / 'report.json')]:
                with self.subTest(option=option, report=report):
                    with self.assertRaises(SystemExit) as failure:
                        run_tests.parse_args(['db-traffic', option, str(checkpoint), '--report', str(report)])
                    self.assertEqual(failure.exception.code, 2)
            sibling = root.with_suffix('.json')
            args = run_tests.parse_args(['db-traffic', '--resume', str(alias), '--report', str(sibling)])
            self.assertEqual(args.report, sibling)
            with self.assertRaises(SystemExit):
                run_tests.parse_args(['db-traffic', '--formal', '--resume', str(root), '--report', str(sibling)])

    @staticmethod
    def phase(scenario, seconds, history):
        relay, reads, subscriptions, due, watch = db_traffic.expected(scenario, seconds)
        work = dict(History=history, Terminal=relay, TerminalErrors=0, Queued=relay, Matched=relay,
                    Due=due, Generated=due, GenerationErrors=0, WatchMS=watch, Drained=True,
                    BacklogBefore=0, BacklogAtStop=0, BacklogAfter=0, DrainMS=0)
        for name in db_traffic.OPERATIONS:
            count = {'Workspace': reads, 'Subscriptions': subscriptions}.get(name, relay)
            work[name] = dict(Started=count, Completed=count, Errors=0, P95MS=1 if count else 0)
        return work

    def sample_report(self, smoke=True, *, no_billing=''):
        stages = [dict(name=name, status='pass') for name in ('orchestrator', 'orchestrator_tests', 'db_traffic',
                                                              'mysql_lifecycle', 'mysql_startup', 'mysql_cleanup')]
        traffic = dict(smoke=smoke, dirty=False, paired_versions=not smoke, parameters=db_traffic.parameters(smoke, 8),
                       batches=[dict(status='pass', attempts=10 if smoke else 50, cleanup='pass')],
                       storage='tmpfs', interpolate=False, restored_attempts=0, errors=[], discarded=[], windows=[],
                       runner='a' * 64, builds=dict.fromkeys('AB', 'c' * 64), fixtures=dict.fromkeys('AB', 'd' * 64),
                       commits=dict.fromkeys('AB', 'b' * 40))
        traffic['contracts'] = dict.fromkeys('AB', 'p0')
        for arm in 'AB':
            if arm in no_billing:
                traffic['contracts'][arm] = 'no-billing'
                traffic['fixtures'][arm] = db_traffic.P1_FIXTURE
            else:
                traffic['fixtures'][arm] = '8aef127fc2e4f88c414c35d093556b4f17e7ad176c89b4493e0e581200fa6bec'
        before = dict(Questions=0, Sent=0, Received=0, Connections=0, Flush=0, Uptime=0)
        counts = dict(SQL=1, Sent=1, Received=1, Connect=1, Quit=0, Failed=0, Affected=0, BatchRows=0,
                      Prepare=0, Close=0, Ping=0, Turns=1)
        if not smoke:
            traffic['commits']['A'] = '1' * 40
            traffic['builds']['A'] = '2' * 64
        warmup_seconds, duration = db_traffic.durations(smoke)
        for scenario, pair, arm in db_traffic.schedule(smoke):
            warmup = self.phase(scenario, warmup_seconds, 16000)
            factor = 100 if not smoke and arm == 'A' else 1
            counts.update(SQL=factor, Received=factor, Sent=factor, Connect=factor)
            nodes = [dict(Total=counts.copy(), Rows=[dict(counts, Pool='main', Business='lease', Kind='read')])
                     for index in range(2)]
            if scenario in ('workspace', 'mixed'):
                for node in nodes[:1] if smoke else nodes:
                    node['Rows'].append(dict(counts, Pool='ranking', Business='ranking', Kind='read'))
                    node['Total'] = {key: value * 2 for key, value in counts.items()}
            size = sum(len(node['Rows']) for node in nodes) * factor
            raw = dict(Seconds=duration, Before=before.copy(), After=dict(before, Questions=size, Sent=size,
                       Received=size, Connections=size), Nodes=nodes, Checks=dict.fromkeys(counts, 0),
                       Warmup=warmup, Work=self.phase(scenario, duration, 16000 + warmup['Terminal']))
            if arm in no_billing:
                for phase in ('Warmup', 'Work'):
                    raw[phase].update(Contract='no-billing', BillingCalls=0, Queued=0, Matched=0)
            traffic['windows'].append(db_traffic.measure(raw, scenario, pair, arm, smoke))
        traffic['verdict'] = db_traffic.evaluate(traffic)
        tests = [(arm, name) for arm in ('B' if smoke else 'AB') for name in test_manifest.TRAFFIC_CALIBRATIONS]
        tests.extend(('B' if smoke else window['arm'], test_manifest.TRAFFIC_WINDOW) for window in traffic['windows'])
        runs = [dict(build=arm, test=name, phases=dict(create_database=1, drop_database=1, drop_user=1),
                     stages=[dict(name='go_tests', status='pass')],
                     tests={test_manifest.TRAFFIC_GO_PACKAGE + '/' + name: dict(status='pass')}) for arm, name in tests]
        for run, window in zip(runs[-len(traffic['windows']):], traffic['windows']):
            run['window'] = db_traffic.evidence(window, 1)
        passed = sorted(REQUIRED_SELF_TESTS) + unittest.TestLoader().getTestCaseNames(TrafficTests)
        return dict(mode='db-traffic', status='pass', cleanup='pass', mysql_storage='tmpfs', parallel=8,
                    orchestrator_passed=passed, orchestrator_count=len(passed),
                    stages=stages, traffic=traffic, go_runs=runs)

    def test_report_binds_billing_contract_to_each_build(self):
        report = self.sample_report(False, no_billing='B')
        traffic = report['traffic']
        check_db_traffic.verify_report(report)
        for contracts in (None, dict(A='p0'), dict(A='no-billing', B='p0'), dict(A='p0', B='unknown')):
            with self.subTest(contracts=contracts), patch.dict(traffic, contracts=contracts), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        for key in ('builds', 'fixtures', 'commits'):
            verdict = traffic['verdict'] if key == 'fixtures' else '同版基线'
            with (self.subTest(key=key), patch.dict(traffic[key], A=traffic[key]['B']),
                  patch.dict(traffic, verdict=verdict), self.assertRaises(ValueError)):
                check_db_traffic.verify_report(report)

    def test_replay_separates_removed_billing_from_retained_work(self):
        windows = self.sample_report(False, no_billing='B')['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, windows, smoke=False, no_billing='B')
        check_db_traffic.verify_report(report)
        summary = '\n'.join(check_db_traffic.markdown(report['traffic']))
        self.assertIn('A=p0，B=no-billing', summary)
        self.assertIn('非同范围调度收益', summary)
        self.assertIn('SQL/s 降幅 99.00%，双向字节降幅 99.00%', summary)

    def test_legacy_reports_still_require_p0_billing(self):
        report = self.sample_report()
        traffic = report['traffic']
        traffic['parameters']['protocol'] = 2
        del traffic['contracts']
        passed = report['orchestrator_passed']
        passed.remove('test_report_binds_billing_contract_to_each_build')
        report['orchestrator_count'] = len(passed)
        check_db_traffic.verify_report(report, True)
        window = traffic['windows'][-1]
        for changes in [dict(Queued=0, Matched=0), dict(Contract='no-billing', BillingCalls=0)]:
            with patch.dict(window['Work'], changes), self.assertRaises(ValueError):
                with patch.dict(report['go_runs'][-1], window=db_traffic.evidence(window, 1)):
                    check_db_traffic.verify_report(report)
        with patch.dict(traffic, contracts=dict.fromkeys('AB', 'no-billing')), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        traffic['parameters']['protocol'] = 3
        traffic['contracts'] = dict.fromkeys('AB', 'p0')
        with self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)

    def test_report_requires_consistent_stages_and_self_tests(self):
        report = self.sample_report()
        passed = report['orchestrator_passed']
        stages = report['stages']
        for changes in [dict(orchestrator_passed=[], orchestrator_count=0), dict(orchestrator_count=1),
                        dict(orchestrator_passed=passed[:-1] + [passed[0]]),
                        dict(orchestrator_passed=sorted(REQUIRED_SELF_TESTS), orchestrator_count=len(REQUIRED_SELF_TESTS)),
                        dict(stages=stages + [dict(name='other', status='fail')]), dict(stages=stages + stages[:1]),
                        dict(stages=stages[1:])]:
            with self.subTest(keys=list(changes)), patch.dict(report, changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_smoke_evidence_requires_actual_runs_cleanup_and_recomputed_totals(self):
        report = self.sample_report()
        traffic = report['traffic']
        check_db_traffic.verify_report(report, True)
        self.assertIn('短窗诊断：不可判定', '\n'.join(check_db_traffic.markdown(traffic)))
        for target, changes in [(report, dict(cleanup='fail')), (report, dict(go_runs=report['go_runs'][1:])),
                                (report['go_runs'][0], dict(stages=[])), (traffic, dict(discarded=[None])),
                                (report['go_runs'][0], dict(phases=dict(create_database=1, drop_database=None))),
                                (traffic, dict(restored_attempts=1)), (traffic, dict(verdict='达标')),
                                (traffic, dict(windows=traffic['windows'][:-1])),
                                (traffic['windows'][0]['After'], dict(Sent=10)),
                                (traffic['comparisons']['overall']['B'], dict(bytes=0))]:
            with self.subTest(keys=list(changes)), patch.dict(target, changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report, True)

    def replay(self, directory, samples, resume=False, cleanup_error=False, smoke=True, interrupted_exit=None,
               mixed_only=False, no_billing='', views=False):
        source = TrafficViewTests().report(smoke) if views else self.sample_report(smoke, no_billing=no_billing)
        mode = ['--smoke'] if smoke else ['--baseline', 'HEAD']
        options = ['--mixed-only'] if mixed_only else ['--resume' if resume else '--checkpoint',
                                                       str(Path(directory) / 'traffic')]
        if views:
            options.append('--views')
        args = run_tests.parse_args(['db-traffic', *mode, *options])
        report = dict(mode=args.mode, parallel=args.parallel, status='pass', baseline=args.baseline)
        samples = iter(samples)

        @contextmanager
        def mysql(env, disk):
            env['RELAYGAUGE_TEST_MYSQL_STORAGE'] = 'tmpfs'
            yield None, None
            if cleanup_error:
                raise RuntimeError('清理失败')

        def events(test, process):
            def event(action, output=''):
                return json.dumps(dict(Package=test_manifest.TRAFFIC_GO_PACKAGE, Test=test, Action=action, Output=output))

            yield event('output', 'test_phase create_database 1000\n')
            if test == (test_manifest.TRAFFIC_VIEWS if views else test_manifest.TRAFFIC_WINDOW):
                window = next(samples)
                if isinstance(window, KeyboardInterrupt):
                    process.poll = lambda: interrupted_exit
                if isinstance(window, BaseException):
                    raise window
                yield event('output', 'DB_TRAFFIC ' + json.dumps(window) + '\n')
            yield event('output', 'test_phase drop_database 1000\n')
            yield event('output', 'test_phase drop_user 1000\n')
            yield event('pass')

        def launch(command, **options):
            test = command[command.index('-test.run') + 1].strip('^$')
            process = SimpleNamespace(pid=12345, returncode=0, wait=lambda: 0, poll=lambda: 0,
                                      communicate=lambda timeout: ('', None))
            process.stdout = events(test, process)
            return process

        frozen = {key: source['traffic'][key] for key in ('dirty', 'commits', 'runner', 'builds', 'fixtures')}
        if views:
            frozen.update({key: source['traffic'][key] for key in ('page_fixture', 'page_clients')})
        binaries = {'A': Path('B' if smoke else 'A'), 'B': Path('B')}
        with (redirect_stdout(None), patch.object(run_tests, 'temporary_mysql', mysql),
              patch.object(run_tests, 'snapshot', return_value=()), patch.object(run_tests, 'create_table_seconds', return_value=0),
              patch.object(subprocess, 'Popen', launch), patch.object(os, 'killpg'),
              patch.object(run_tests.evidence, 'checkpoint'),
              patch.object(run_tests, 'run_framework_tests', return_value=source['orchestrator_passed']),
              patch.object(db_traffic, 'freeze', return_value=frozen),
              patch.object(db_traffic, 'build', return_value=binaries)):
            with run_tests.measured_stage(report, 'orchestrator'):
                run_tests.execute(args, None, {}, report)
        return report

    def test_no_billing_resume_preserves_contract_for_discarded_and_retained_attempts(self):
        windows = self.sample_report(no_billing='AB')['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, windows[0], KeyboardInterrupt()], no_billing='AB')
            with self.assertRaisesRegex(RuntimeError, '不匹配'):
                self.replay(directory, windows[1:], resume=True)
            report = self.replay(directory, windows[1:], resume=True, no_billing='AB')
        traffic = report['traffic']
        self.assertEqual(traffic['contracts'], dict(A='no-billing', B='no-billing'))
        self.assertEqual(traffic['restored_attempts'], 2)
        check_db_traffic.verify_report(report)
        for window, run in [(traffic['discarded'][0], report['go_runs'][-11]),
                            (traffic['windows'][-1], report['go_runs'][-1])]:
            for phase in ('Warmup', 'Work'):
                for field, value in [('BillingCalls', 1), ('BillingCalls', False), ('BillingCalls', 0.0),
                                     ('BillingCalls', None), ('Queued', 1), ('Matched', 1), ('Contract', 'p0'),
                                     ('Contract', None), ('Terminal', 1)]:
                    with self.subTest(phase=phase, field=field, value=value), patch.dict(window[phase]):
                        if value is None:
                            del window[phase][field]
                        else:
                            window[phase][field] = value
                        with patch.dict(run, window=db_traffic.evidence(window, 1)), self.assertRaises(ValueError):
                            check_db_traffic.verify_report(report)

    def test_no_billing_failure_cannot_be_resampled_or_erased_on_resume(self):
        windows = self.sample_report(no_billing='AB')['traffic']['windows']
        failed = deepcopy(windows[0])
        failed['After']['Sent'] += 1
        failed['Warmup']['BillingCalls'] = 1
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, '业务失败'):
                self.replay(directory, [failed, *windows], no_billing='AB')
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows, resume=True, no_billing='AB')

    def test_no_billing_diagnosis_reports_calls_separately(self):
        report = self.sample_report(no_billing='AB')
        report['status'] = 'fail'
        report['traffic']['windows'][-1]['Work']['BillingCalls'] = 3
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            result = subprocess.run([sys.executable, '-I', check_db_traffic.__file__, path, '--diagnose'],
                                    capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn('Work.billing', result.stdout)
        self.assertIn('主动调用(预热/采样) 0/3', result.stdout)

    def test_mixed_only_uses_original_windows_without_certifying_a_smoke_run(self):
        windows = self.sample_report()['traffic']['windows'][-4:]
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=122))
        with tempfile.TemporaryDirectory() as directory, patch.object(os, 'sched_getaffinity', return_value={1}, create=True):
            report = self.replay(directory, [retry, *windows], mixed_only=True)
            traffic = report['traffic']
            self.assertIs(traffic['mixed_only'], True)
            self.assertEqual(traffic['available_cpus'], 1)
            self.assertEqual(traffic['parameters']['plan'], [['mixed', 1, 'A'], ['mixed', 1, 'B'],
                                                            ['mixed', 2, 'B'], ['mixed', 2, 'A']])
            self.assertEqual(traffic['windows'], windows)
            self.assertEqual(len(traffic['discarded']), 1)
            self.assertEqual(traffic['verdict'], '不可判定')
            self.assertNotIn('comparisons', traffic)
            self.assertEqual([run['test'] for run in report['go_runs']],
                             [*test_manifest.TRAFFIC_CALIBRATIONS, *[test_manifest.TRAFFIC_WINDOW] * 5])
            for smoke in (False, True):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report, smoke)
            with self.assertRaisesRegex(RuntimeError, '业务失败'):
                self.replay(directory, [dict(retry, Seconds=6.000001)], mixed_only=True)
            with self.assertRaisesRegex(RuntimeError, '计量缺口'):
                self.replay(directory, [retry] * 3, mixed_only=True)

    def test_mixed_only_requires_standalone_smoke(self):
        for options in (['full'], ['db-traffic'], ['db-traffic', '--smoke', '--baseline', 'HEAD'],
                        ['db-traffic', '--smoke', '--checkpoint', 'new'], ['db-traffic', '--smoke', '--resume', 'old']):
            with self.subTest(options=options), self.assertRaises(SystemExit):
                run_tests.parse_args([*options, '--mixed-only'])

    def test_resume_cannot_replace_interrupted_business_result(self):
        windows = self.sample_report(False)['traffic']['windows']
        failed = dict(windows[30], Work=dict(windows[30]['Work'], Drained=False))
        decode = json.loads

        def interrupt_result(payload, *args, **kwargs):
            result = decode(payload, *args, **kwargs)
            if result == failed:
                raise KeyboardInterrupt
            return result

        with tempfile.TemporaryDirectory() as directory:
            with patch.object(json, 'loads', interrupt_result), self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:30], failed], smoke=False)
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows[30:], resume=True, smoke=False)

    def test_resume_cannot_erase_failed_go_window(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, 'Go'):
                self.replay(directory, [*windows[:7], RuntimeError('Go 失败')])
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows[7:], resume=True)

    def test_resume_rejects_interruption_after_go_exit(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [KeyboardInterrupt()], interrupted_exit=1)
            with self.assertRaisesRegex(RuntimeError, '批次'):
                self.replay(directory, windows, resume=True)

    def test_failed_work_stops_even_when_measurement_is_incomplete(self):
        window = self.sample_report()['traffic']['windows'][0]
        window['Work']['Drained'] = False
        for gap in (False, True):
            if gap:
                window['After']['Sent'] += 1
            with self.subTest(gap=gap), tempfile.TemporaryDirectory() as directory:
                with self.assertRaisesRegex(RuntimeError, '业务失败'):
                    self.replay(directory, [window])
                with self.assertRaisesRegex(RuntimeError, '批次'):
                    self.replay(directory, [], resume=True)

    def test_incomplete_metering_requires_new_sample(self):
        windows = self.sample_report()['traffic']['windows']
        for field in ('Total', 'Rows', 'Checks', 'Before', 'After'):
            for value in (None, -1, False):
                invalid = deepcopy(windows[0])
                node = invalid['Nodes'][0]
                counter = {'Total': node['Total'], 'Rows': node['Rows'][0]}.get(field, invalid.get(field))
                key = 'Flush' if field in ('Before', 'After') else 'Failed'
                if value is None:
                    del counter[key]
                else:
                    counter[key] = value
                with self.subTest(field=field, value=value), tempfile.TemporaryDirectory() as directory:
                    report = self.replay(directory, [invalid, *windows])
                    self.assertEqual(len(report['traffic']['discarded']), 1)
                    check_db_traffic.verify_report(report)
        invalid = deepcopy(windows[0])
        del invalid['Nodes'][0]['Total']['SQL']
        invalid['After']['Questions'] = 1
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, [invalid, *windows])
            self.assertEqual(report['traffic']['discarded'][0]['total']['SQL'], 2)
            check_db_traffic.verify_report(report)

    def test_batch_counts_require_integers_in_checkpoints_and_reports(self):
        report = self.sample_report()
        traffic = report['traffic']
        traffic['restored_attempts'] = 1
        for count in (True, 1.0):
            batch = dict(status='interrupted', attempts=count, cleanup='pass')
            with self.subTest(source='report', count=count), patch.dict(traffic, batches=[batch, *traffic['batches']]):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
            with self.subTest(source='checkpoint', count=count), tempfile.TemporaryDirectory() as directory:
                root = Path(directory) / 'traffic'
                checkpoint = db_traffic.Checkpoint(root, {}, False)
                checkpoint.begin([])
                checkpoint.save(dict(window=traffic['windows'][0], run=report['go_runs'][-10]))
                checkpoint.save(dict(end=batch))
                with self.assertRaisesRegex(RuntimeError, '批次'):
                    db_traffic.Checkpoint(root, {}, True).begin([])

    def test_resume_requires_confirmed_cleanup_for_every_batch(self):
        windows = self.sample_report()['traffic']['windows']
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(RuntimeError, '清理失败'):
                self.replay(directory, [*windows[:2], KeyboardInterrupt()], cleanup_error=True)
            original = list(Path(directory, 'traffic').iterdir())
            with self.assertRaisesRegex(RuntimeError, '清理'):
                self.replay(directory, windows[2:], resume=True)
            self.assertCountEqual(original, Path(directory, 'traffic').iterdir())
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:2], KeyboardInterrupt()])
            report = self.replay(directory, windows[2:], resume=True)
            batches = report['traffic']['batches']
            for changes in [dict(cleanup='unverified'), dict(cleanup='fail'), dict(status='fail'), dict(attempts=1)]:
                with patch.dict(batches[0], changes), self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
            batches.pop(0)
            with self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_resume_replays_saved_attempts_and_only_collects_missing_windows(self):
        windows = self.sample_report()['traffic']['windows']
        retry = db_traffic.measure(dict(windows[0], After=dict(windows[0]['After'], Sent=3)), 'idle', 1, 'A', True)

        with tempfile.TemporaryDirectory() as directory, redirect_stdout(None):
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, *windows[:2], KeyboardInterrupt()])
            report = self.replay(directory, windows[2:], resume=True)
            check_db_traffic.verify_report(report)
            self.assertEqual(report['traffic']['restored_attempts'], 3)
            self.assertEqual(report['traffic']['discarded'], [retry])

    def test_resumed_summary_counts_attempts_not_just_valid_windows(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[3], After=dict(windows[3]['After'], Sent=122))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [*windows[:3], retry, *windows[3:5], KeyboardInterrupt()])
            report = self.replay(directory, windows[5:], resume=True)
            path = Path(directory) / 'report.json'
            path.write_text(json.dumps(report))
            summary = path.with_suffix('.md')
            output = subprocess.check_output([sys.executable, '-I', check_db_traffic.__file__, path,
                                              '--markdown', summary], text=True)
            for text in (output, summary.read_text()):
                self.assertIn('有效窗 10，废弃尝试 1，累计尝试 11，恢复尝试 6，本批新增 5', text)

    def test_diagnosis_explains_failed_attempt_without_certifying_it(self):
        report = self.sample_report()
        traffic = report['traffic']
        failed = traffic['windows'][-1]
        retry = deepcopy(failed)
        retry['Checks']['Received'] = 4
        retry['After']['Sent'] += 123
        retry['gaps'] = ['Sent']
        failed['Seconds'] = 7.985128
        failed['Work'].update(DrainMS=6950, BacklogAtStop=3)
        failed['Work']['RouteWrite']['P95MS'] = 24.5
        traffic.update(discarded=[retry], errors=['private-detail'], verdict='private-verdict')
        report['status'] = 'fail'
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            command = [sys.executable, '-I', check_db_traffic.__file__, path]
            result = subprocess.run([*command, '--diagnose'], capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            for value in ('仅诊断', '废弃 mixed.2.A #1', 'Sent=+119', '记录 mixed.2.A #2', 'duration',
                          '7.985128s', '排空 6950ms', '积压 3→0', '中转/终态/入队/匹配 2/2/2/2',
                          '写入P95(ms) 1/24.5/1'):
                self.assertIn(value, result.stdout)
            self.assertNotIn('private-', result.stdout + result.stderr)
            self.assertNotIn('回放证据完整', result.stdout)
            summary = path.with_suffix('.md')
            for options in (['--markdown', summary], ['--diagnose', '--markdown', summary], ['--diagnose', '--smoke']):
                rejected = subprocess.run([*command, *options], capture_output=True)
                self.assertEqual(rejected.returncode, 2 if '--diagnose' in options else 1)
                self.assertFalse(summary.exists())

    def test_diagnosis_keeps_calibration_failure_distinct_from_sampling(self):
        report = self.sample_report()
        report.update(status='fail', go_runs=report['go_runs'][:1])
        report['traffic'].update(windows=[], errors=['private-detail'])
        del report['traffic']['restored_attempts']
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'failed.json'
            path.write_text(json.dumps(report))
            result = subprocess.run([sys.executable, '-I', check_db_traffic.__file__, path, '--diagnose'],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 1)
            self.assertIn('最后执行：校准', result.stdout)
            self.assertIn('无窗口记录', result.stdout)
            self.assertNotIn('排空', result.stdout)
            self.assertNotIn('private-', result.stdout + result.stderr)

    def test_business_failure_cannot_be_discarded_as_gap(self):
        report = self.sample_report()
        traffic = report['traffic']
        first = traffic['windows'][0]
        retry = db_traffic.measure(dict(first, After=dict(first['After'], Sent=3)), 'idle', 1, 'A', True)
        traffic['discarded'].append(retry)
        traffic['batches'][0]['attempts'] += 1
        runs = report['go_runs']
        runs[-10]['window'] = db_traffic.evidence(first, 2)
        runs.insert(-10, dict(runs[-10], window=db_traffic.evidence(retry, 1)))
        check_db_traffic.verify_report(report, True)
        retry['Work'] = dict(retry['Work'], Drained=False)
        with self.assertRaisesRegex(ValueError, '补采'):
            check_db_traffic.verify_report(report, True)

    def test_invalid_work_types_rejected_even_in_discarded_attempts(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            report = self.replay(directory, [retry, *windows])
        for window, run in [(report['traffic']['discarded'][0], report['go_runs'][-11]),
                            (report['traffic']['windows'][-1], report['go_runs'][-1])]:
            for key, value in [('Drained', 'false'), ('TerminalErrors', False), ('GenerationErrors', 0.0),
                               ('Due', bool(window['Work']['Due'])), ('DrainMS', -1), ('Errors', None), ('P95MS', True)]:
                work = window['Work']
                target = work['Relay'] if key in work['Relay'] else work
                with self.subTest(key=key), patch.dict(target, {key: value}):
                    with patch.dict(run, window=db_traffic.evidence(window, 1)), self.assertRaises(ValueError):
                        check_db_traffic.verify_report(report)

    def test_same_commit_or_build_is_only_a_baseline(self):
        report = self.sample_report(False)
        traffic = report['traffic']
        check_db_traffic.verify_report(report)
        for key in ('commits', 'builds'):
            with patch.dict(traffic[key], A=traffic[key]['B']):
                with self.assertRaises(ValueError):
                    check_db_traffic.verify_report(report)
                self.assertEqual(db_traffic.evaluate(traffic), '同版基线')
                with patch.dict(traffic, verdict='同版基线'):
                    check_db_traffic.verify_report(report)

    def test_go_evidence_belongs_to_the_exact_attempt(self):
        windows = self.sample_report()['traffic']['windows']
        retry = dict(windows[0], After=dict(windows[0]['After'], Sent=3))
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaises(KeyboardInterrupt):
                self.replay(directory, [retry, windows[0], KeyboardInterrupt()])
            report = self.replay(directory, windows[1:], resume=True)
        check_db_traffic.verify_report(report)
        runs = report['go_runs']
        for destination, source in [(-4, -10), (-11, -10), (-10, -11), (-2, -3)]:
            with self.subTest(slot=destination), patch.dict(runs[destination], runs[source]), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        for changes in [dict(pair=True), dict(attempt=True)]:
            with patch.dict(runs[-11]['window'], changes), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        with patch.dict(report['traffic']['windows'][0]['Work'], DrainMS=5), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)

    def test_views_overlay_is_not_an_ordinary_go_test_package(self):
        files = ((db_traffic.VIEW_SOURCE, test_manifest.TRAFFIC_VIEWS),
                 (db_traffic.VIEW_SOURCE, 'TestTrafficPageSlowRankingMySQL'),
                 ('internal/relaygauge/db_traffic_reads_test.go', test_manifest.TRAFFIC_READS),
                 ('internal/relaygauge/db_traffic_workload_test.go', test_manifest.TRAFFIC_WINDOW))
        definitions = ''.join(f'HEAD:{path}\0func {name}(t *testing.T) {{}}\n' for path, name in files)
        with patch.object(run_tests.evidence, 'git', return_value=definitions):
            actual = run_tests.evidence.expected_go('full', None, SimpleNamespace(commit='HEAD'))
            race = run_tests.evidence.expected_go('race', None, SimpleNamespace(commit='HEAD'))
        prefix = test_manifest.TRAFFIC_GO_PACKAGE + '/'
        self.assertEqual(actual, {prefix + name for _, name in files[2:]})
        self.assertEqual(race, {prefix + name for _, name in files})
        self.assertIsNone(run_tests.evidence.expected_skip(prefix + 'TestTrafficPageSlowRankingMySQL', 'race', ()))
        self.assertEqual(run_tests.evidence.expected_skip(prefix + test_manifest.TRAFFIC_VIEWS, 'race', ()), 'benchmark')
        self.assertIsNone(run_tests.evidence.expected_skip(prefix + test_manifest.TRAFFIC_VIEWS, 'db-traffic', ()))

    def test_race_mounts_page_regressions_without_filtering_the_package(self):
        with tempfile.TemporaryDirectory() as directory, redirect_stdout(None), patch.object(run_tests, 'execute_go') as go:
            run_tests.run_go(run_tests.parse_args(['race']), {'TMPDIR': directory}, None, {})
            command = go.call_args.args[0]
            self.assertIn('-race', command)
            self.assertFalse(any(arg.startswith(('-run', '-skip')) for arg in command))
            overlay, = [Path(arg.split('=', 1)[1]) for arg in command if arg.startswith('-overlay=')]
            files = json.loads(overlay.read_text())['Replace']
            target = Path(test_manifest.TRAFFIC_PACKAGE).resolve() / 'db_traffic_views_test.go'
            self.assertEqual(Path(files[str(target)]).read_bytes(), Path(db_traffic.VIEW_SOURCE).read_bytes())

    def test_pool_experiments_are_not_ordinary_or_formal_runs(self):
        self.assertTrue(run_tests.parse_args(['db-traffic', '--pools', '--preflight']).pools)
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'pools.json'
            for extra in (['full'], ['db-traffic', '--formal'], ['db-traffic', '--views'],
                          ['db-traffic', '--reads'], ['db-traffic', '--baseline', 'HEAD'],
                          ['db-traffic', '--smoke', '--mixed-only']):
                with self.subTest(extra=extra), self.assertRaises(SystemExit):
                    run_tests.parse_args([*extra, '--pools', '--report', str(path)])
            with self.assertRaises(run_tests.evidence.Rejected):
                run_tests.evidence.verify_traffic(dict(traffic=dict(parameters=dict(protocol='pools-1'))))
            path.write_text(json.dumps(TrafficViewTests().report(True)))
            for flags, code in [([], 1), (['--reads'], 2), (['--views'], 2), (['--diagnose'], 2)]:
                result = subprocess.run([sys.executable, '-I', '-B', check_db_traffic.__file__,
                                         '--pools', str(path), *flags], capture_output=True, text=True)
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertNotIn('Traceback', result.stderr)

    def test_traffic_modes_are_exclusive_at_collection_and_verification(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'views.json'
            for args in (['--preflight'], ['--smoke', '--report', str(path)]):
                with self.assertRaises(SystemExit):
                    run_tests.parse_args(['db-traffic', '--views', '--reads', *args])
            views = TrafficViewTests().report(True)
            for protocol in (4, 'reads-2'):
                with self.assertRaises(run_tests.evidence.Rejected):
                    run_tests.evidence.verify_traffic(dict(baseline=None, traffic=dict(parameters=dict(protocol=protocol))))
            path.write_text(json.dumps(views))
            command = [sys.executable, '-I', '-B', check_db_traffic.__file__, '--smoke', str(path)]
            for flags, code in [([], 1), (['--views'], 0), (['--reads'], 1), (['--views', '--reads'], 2)]:
                result = subprocess.run([*command, *flags], capture_output=True, text=True)
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertNotIn('Traceback', result.stderr)

    def test_weighted_report_binds_workbench_trajectory_only_to_new_fixture(self):
        report = self.sample_report(False, no_billing='AB')
        traffic = report['traffic']
        traffic.update(fixtures={'A': db_traffic.P3_FIXTURE, 'B': 'b' * 64},
                       contracts={'A': 'current', 'B': 'workbench'}, parameters=db_traffic.parameters(False, 8, workbench=True))
        for window, run in zip(traffic['windows'], report['go_runs'][-50:]):
            contract = traffic['contracts'][window['arm']]
            for phase, count in [('Warmup', 192), ('Work', 480)]:
                window[phase]['Contract'] = contract
                if contract == 'workbench' and window['scenario'] in ('workspace', 'mixed'):
                    window[phase]['Workspace'].update(Started=count, Completed=count)
            run['window'] = db_traffic.evidence(window, 1)
        check_db_traffic.verify_report(report)
        self.assertIn('同一实时节点范围', db_traffic.contract_summary(traffic))
        # 7d0ddc7 removed priceWake initialization without changing the reading schedule.
        fixtures = {'A': '1694fe22acc9de3a6a910b1f668e885269c76d398d1da37b852cd542cecb4878',
                    'B': '6a4f79e0bf007f327a27fa793586dad47b555ffadacae621bb881e8647e3fb25'}
        with patch.dict(traffic, fixtures=fixtures):
            check_db_traffic.verify_report(report)
            with patch.dict(traffic['contracts'], A='workbench'), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)
        with patch.dict(traffic, parameters=db_traffic.parameters(False, 8)), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        with patch.dict(traffic, page_clients={}), self.assertRaises(ValueError):
            check_db_traffic.verify_report(report)
        with self.assertRaises(ValueError):
            check_db_traffic.verify_report(report, views=True)

    def test_workbench_trajectory_preserves_viewing_and_both_scope_guards(self):
        report = self.sample_report(True, no_billing='AB')['traffic']
        window = next(row for row in report['windows'] if row['scenario'] == 'mixed')
        for phase in ('Warmup', 'Work'):
            window[phase]['Contract'] = 'workbench'
        self.assertIn('Work.workload', db_traffic.validate_work(window, True, 'workbench'))
        for phase in ('Warmup', 'Work'):
            window[phase]['Workspace'].update(Started=10, Completed=10)
        self.assertEqual(db_traffic.validate_work(window, True, 'workbench'), [])
        self.assertEqual(db_traffic.expected('mixed', 300, 'workbench'), (592, 480, 2, 1, 300000))
        self.assertEqual(db_traffic.build_contracts({'A': db_traffic.P3_FIXTURE, 'B': 'b' * 64}),
                         {'A': 'current', 'B': 'workbench'})
        window['Nodes'][1]['Rows'][0]['Business'] = 'progress'
        window['Work']['BillingCalls'] = 1
        window['Warmup']['WatchMS'] -= 1
        errors = db_traffic.validate_work(window, True, 'workbench')
        self.assertEqual(set(errors), {'node.1.progress', 'Work.billing', 'Warmup.workload'})

    def test_current_scope_requires_no_progress_queries_and_proven_quiet_nodes(self):
        window = self.sample_report(True, no_billing='AB')['traffic']['windows'][0]
        for phase in ('Warmup', 'Work'):
            window[phase]['Contract'] = 'current'
        self.assertEqual(db_traffic.validate_work(window, True, 'current'), [])
        node = window['Nodes'][1]
        node['Rows'][0]['Business'] = 'progress'
        self.assertIn('node.1.progress', db_traffic.validate_work(window, True, 'current'))
        node.update(Total=dict.fromkeys(db_traffic.COUNTS, 0), Rows=[])
        window['After'].update(Questions=1, Sent=1, Received=1, Connections=1)
        def gaps():
            return db_traffic.measure(window, 'idle', 1, 'B', True)['gaps']
        self.assertIn('node.1.main', gaps())
        window['MainReady'] = [True, True]
        self.assertEqual(gaps(), [])
        window['Work']['Contract'] = 'no-billing'
        self.assertIn('node.1.main', gaps())

    def test_pool_coverage_matches_work_assigned_to_each_node(self):
        for smoke, scenario, index, pool in [(True, 'idle', 1, 'main'), (True, 'workspace', 0, 'ranking'),
                                            (False, 'mixed', 1, 'ranking'), (False, 'relay', 0, 'main')]:
            report = self.sample_report(smoke)
            traffic = report['traffic']
            check_db_traffic.verify_report(report)
            windows = traffic['windows']
            position = next(offset for offset, item in enumerate(windows) if item['scenario'] == scenario)
            window = windows[position]
            rows = window['Nodes'][index]['Rows']
            row = next(item for item in rows if item['Pool'] == pool)
            row['Pool'] = 'ranking' if pool == 'main' else 'main'
            report['go_runs'][position - len(windows)]['window'] = db_traffic.evidence(window, 1)
            traffic['verdict'] = db_traffic.evaluate(traffic)
            with self.subTest(scenario=scenario), self.assertRaises(ValueError):
                check_db_traffic.verify_report(report)

    def test_paired_verdict_rejects_incomplete_measurement_and_lost_work(self):
        traffic = self.sample_report(False)['traffic']
        windows = traffic['windows']

        def verdict():
            return db_traffic.evaluate(dict(traffic, errors=[]))

        self.assertEqual(verdict(), '整体及空闲流量达标')
        candidate = next(window for window in windows if window['arm'] == 'B' and window['scenario'] == 'mixed')
        with patch.dict(candidate, gaps=['Questions']):
            self.assertEqual(verdict(), '不可判定')
        with patch.dict(candidate, Nodes=[candidate['Nodes'][0], dict(Total={}, Rows=[])]):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate, Seconds=302, gaps=['duration']):
            self.assertIn('duration', db_traffic.validate_work(candidate, False, 'p0'))
            self.assertEqual(verdict(), '业务失败')
        unrelated = next(window for window in windows if window['arm'] == 'A' and
                         window['scenario'] == 'mixed' and window['pair'] != candidate['pair'])
        unrelated['Work']['StartWrite']['P95MS'] = 5
        with patch.dict(candidate['Work']['StartWrite'], P95MS=1.2):
            self.assertEqual(verdict(), 'P95 回归')
        with patch.dict(candidate['Work'], Queued=0, Matched=0):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate['Warmup']['Relay'], Errors=1):
            self.assertEqual(verdict(), '业务失败')

    def test_incomplete_pairs_and_missing_work_never_pass(self):
        traffic = dict(windows=[], smoke=False, paired_versions=True, errors=[])
        self.assertEqual(db_traffic.evaluate(traffic), '不可判定')
        self.assertEqual(db_traffic.expected('mixed', 300), (592, 540, 2, 1, 300000))
        self.assertEqual(db_traffic.expected('idle', 300), (0, 0, 0, 0, 0))

    def test_business_failure_cannot_hide_behind_traffic_reduction(self):
        operations = dict(Started=1, Completed=1, Errors=0, P95MS=1)
        work = {key: operations for key in db_traffic.OPERATIONS}
        work.update(Terminal=1, TerminalErrors=0, GenerationErrors=0, Generated=1, Due=1,
                    Drained=True, BacklogBefore=0, BacklogAfter=0, BacklogAtStop=0, DrainMS=0)
        self.assertFalse(db_traffic.failures(work))
        for key, value in [('Terminal', 0), ('BacklogAfter', 1), ('Drained', False), ('Generated', 0),
                           ('Workspace', dict(operations, Errors=1))]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.failures(dict(work, **{key: value})))

    def test_aggregate_first_instead_of_averaging_reductions(self):
        def window(arm, count):
            return dict(Seconds=300, total=dict(SQL=count, Sent=count, Received=0), Nodes=[], arm=arm)
        result = db_traffic.compare([window('A', 900), window('A', 100), window('B', 300), window('B', 100)])
        self.assertAlmostEqual(result['sql']['reduction'], .6)
        self.assertAlmostEqual(result['bytes']['reduction'], .6)

    def test_traffic_schedule_and_totals(self):
        plan = list(db_traffic.schedule(False))
        self.assertEqual(len(plan), 50)
        self.assertEqual([arm for scenario, pair, arm in plan if scenario == 'idle'][:4], ['A', 'B', 'B', 'A'])
        self.assertEqual(sum(scenario == 'mixed' for scenario, _, _ in plan), 20)
        self.assertEqual(db_traffic.change(0, 20), {'added': 20})
        self.assertAlmostEqual(db_traffic.change(1000, 400)['reduction'], .6)

    def test_server_disagreement_and_reset_are_not_passes(self):
        before = dict(Questions=10, Received=100, Sent=50, Connections=5, Flush=2, Uptime=1)
        after = dict(Questions=15, Received=150, Sent=90, Connections=6, Flush=2, Uptime=301)
        measured = dict(SQL=4, Quit=1, Sent=50, Received=40, Connect=1)
        self.assertFalse(db_traffic.gaps(before, after, measured))
        for key, value in [('Flush', 3), ('Uptime', 0), ('Questions', 14), ('Received', 90), ('Sent', 91)]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.gaps(before, {**after, key: value}, measured))


class MySQLLifecycleTests(unittest.TestCase):
    def setUp(self):
        parent = next(path for path in (tempfile.gettempdir(), "/tmp", "/var/tmp", "/dev/shm")
                      if os.access(path, os.W_OK | os.X_OK) and not os.statvfs(path).f_flag & os.ST_NOEXEC)
        directory = tempfile.TemporaryDirectory(dir=parent)
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        binary = self.root / "mysqld"
        binary.write_text(f"#!{sys.executable}\n" + '''
import signal, socket, sys, time
from pathlib import Path

options = dict(arg.split("=", 1) for arg in sys.argv if "=" in arg)
if "--log-error" in options:
    Path(options["--log-error"]).write_bytes(b"x" * 262144)
else:
    sys.stderr.buffer.write(b"x" * 262144)
if "--initialize-insecure" in sys.argv:
    if Path(__file__).with_name("stall").exists():
        time.sleep(5)
    sys.exit(0)

def stop(signum, frame):
    time.sleep(0.1)
    if Path(options["--datadir"]).is_dir():
        Path(__file__).with_name("stopped").touch()
    sys.exit(0)

signal.signal(signal.SIGTERM, signal.SIG_IGN if Path(__file__).with_name("ignore").exists() else stop)
server = socket.socket(socket.AF_UNIX)
# 入口以 socket 文件出现为就绪事件，监听成功后再原子发布。
path = Path(options["--socket"])
pending = path.with_name("pending")
server.bind(str(pending))
server.listen()
pending.rename(path)
time.sleep(5)
''')
        binary.chmod(0o700)
        self.env = {"PATH": str(self.root)}
        storage = patch.object(run_tests, "storage_root", return_value=(self.root, "磁盘"))
        storage.start()
        self.addCleanup(storage.stop)
        client = patch.object(run_tests, "mysql")
        client.start()
        self.addCleanup(client.stop)
        output = patch("builtins.print")
        output.start()
        self.addCleanup(output.stop)

    def test_repeated_interrupt_waits_before_removing_directory(self):
        previous = signal.signal(signal.SIGTERM, run_tests.interrupt)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        terminate = run_tests.MySQLProcess.terminate

        def interrupt_shutdown(process):
            terminate(process)
            os.kill(os.getpid(), signal.SIGTERM)

        with patch.object(run_tests.MySQLProcess, "terminate", interrupt_shutdown), self.assertRaises(KeyboardInterrupt):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                os.kill(os.getpid(), signal.SIGTERM)
        self.assertTrue((self.root / "stopped").exists())
        self.assertFalse(Path(f"/proc/{pid}").exists())
        self.assertFalse(data.parent.exists())

    def test_error_flood_does_not_create_disk_log(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                run_tests.temporary_mysql(self.env, True) as (data, pid):
            self.assertFalse((data.parent / "mysqld.log").exists())
        self.assertEqual(instance.tail, b"x" * 2000)

    def test_diagnostics_only_emit_error_codes(self):
        def fail(instance, *args):
            instance.tail = b"[MY-010119] synthetic private detail"
            raise RuntimeError("fixture")

        with patch.object(run_tests, "initialize_mysql", fail), patch("builtins.print") as output, \
                self.assertRaisesRegex(RuntimeError, "fixture"), run_tests.temporary_mysql(self.env, True):
            self.fail("初始化失败后不应继续")
        output.assert_called_once_with("临时 MySQL 错误码:", "MY-010119", file=sys.stderr)

    def test_interrupts_deferred_through_pid_handoff(self):
        receive_pid = run_tests.MySQLProcess.receive_pid
        masks = []

        def receive(process):
            receive_pid(process)
            masks.append(signal.pthread_sigmask(signal.SIG_BLOCK, set()))

        with patch.object(run_tests.MySQLProcess, "receive_pid", receive), run_tests.temporary_mysql(self.env, True):
            self.assertEqual(len(masks), 2)
            self.assertTrue(all({signal.SIGINT, signal.SIGTERM, signal.SIGHUP} <= mask for mask in masks))

    def test_shutdown_timeout_kills_and_reaps_before_cleanup(self):
        (self.root / "ignore").touch()
        instance = run_tests.MySQLProcess()
        wait = subprocess.Popen.wait
        killed = []

        def timeout_shutdown(process, timeout=None):
            if timeout == 20:
                killed.append(process)
                raise subprocess.TimeoutExpired(process.args, timeout)
            return wait(process, timeout)

        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                patch.object(subprocess.Popen, "wait", timeout_shutdown), self.assertRaises(subprocess.TimeoutExpired):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                started = time.monotonic()
        self.assertLess(time.monotonic() - started, 3)
        self.assertEqual(instance.tail, b"x" * 2000)
        self.assertEqual(killed[0].returncode, 0)
        self.assertFalse(Path(f"/proc/{pid}").exists())
        self.assertFalse(data.parent.exists())

    def test_unconfirmed_exit_preserves_directory(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                patch.object(instance, "shutdown_confirmed", return_value=False), \
                self.assertRaisesRegex(RuntimeError, "保留本轮目录"):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                pass
        self.assertTrue(data.is_dir())

    def test_stalled_guard_is_reaped_without_disk_retry(self):
        (self.root / "stall").touch()
        wait = subprocess.Popen.wait
        stalled = []

        def shorten_timeout(process, timeout=None):
            if timeout == 60 and not stalled:
                process.send_signal(signal.SIGSTOP)
                os.waitpid(process.pid, os.WUNTRACED)
                stalled.append(process)
            if stalled and process is stalled[0] and timeout in (60, 10):
                timeout = 0.2
            return wait(process, timeout)

        try:
            with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                    patch.object(subprocess.Popen, "wait", shorten_timeout), self.assertRaises(RuntimeError):
                with run_tests.temporary_mysql(self.env, False):
                    self.fail("清理超时不能回退到磁盘")
            self.assertIsNotNone(stalled[0].poll())
            self.assertFalse(list(self.root.glob("relaygauge-test-*")))
        finally:
            for guard in stalled:
                guard.kill()
                guard.wait(timeout=3)

    def test_stopped_guard_before_pid_handoff_processes_disconnect(self):
        launch = subprocess.Popen
        wait = launch.wait
        guards = []

        def pause_before_handoff(*args, **kwargs):
            guard = launch(*args, **kwargs)
            guards.append(guard)
            guard.send_signal(signal.SIGSTOP)
            os.waitpid(guard.pid, os.WUNTRACED)
            return guard

        try:
            with patch.object(launch, "wait", lambda proc, timeout=None: wait(proc, 0.1 if timeout == 10 else timeout)), \
                    patch.object(subprocess, "Popen", pause_before_handoff), patch("select.select", return_value=([], [], [])), \
                    self.assertRaises(RuntimeError), run_tests.temporary_mysql(self.env, True):
                self.fail("PID 未交接不能启动测试")
            self.assertEqual(guards[0].poll(), 0)
            self.assertFalse(list(self.root.glob("relaygauge-test-*")))
        finally:
            for guard in guards:
                guard.send_signal(signal.SIGCONT)
                guard.wait(timeout=3)

    def test_unexpected_clean_exit_fails(self):
        instance = run_tests.MySQLProcess()
        with patch.object(run_tests, "MySQLProcess", return_value=instance), \
                self.assertRaisesRegex(RuntimeError, "异常退出"):
            with run_tests.temporary_mysql(self.env, True) as (data, pid):
                os.kill(pid, signal.SIGTERM)
                instance.guard.wait(timeout=3)
        self.assertFalse(data.parent.exists())

    def test_guard_interruption_reaps_server(self):
        for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            instance = run_tests.MySQLProcess()
            with self.subTest(signal=signum), patch.object(run_tests, "MySQLProcess", return_value=instance), \
                    self.assertRaisesRegex(RuntimeError, "异常退出"):
                with run_tests.temporary_mysql(self.env, True) as (data, pid):
                    instance.guard.send_signal(signum)
                    instance.guard.wait(timeout=3)
                    self.assertFalse(Path(f"/proc/{pid}").exists())

    def test_tmpfs_directory_full_retries_on_disk(self):
        create = tempfile.mkdtemp
        with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                patch.object(tempfile, "mkdtemp", side_effect=[OSError(errno.ENOSPC, "full"), create(dir=self.root)]), \
                run_tests.temporary_mysql(self.env, False):
            self.assertEqual(self.env["RELAYGAUGE_TEST_MYSQL_STORAGE"], "磁盘")

    def test_tmpfs_failed_cleanup_prevents_disk_start(self):
        with patch.object(run_tests, "storage_root", side_effect=[(self.root, "tmpfs"), (self.root, "磁盘")]), \
                patch.object(run_tests, "initialize_mysql", side_effect=[False, True]), \
                patch("shutil.rmtree", side_effect=OSError(errno.EIO, "fixture")), self.assertRaises(OSError):
            with run_tests.temporary_mysql(self.env, False):
                self.fail("原目录尚未清理就启动了磁盘实例")
        self.assertEqual(self.env["RELAYGAUGE_TEST_MYSQL_STORAGE"], "tmpfs")

    def run_checker(self, setup, phase="guard", disk=True):
        client = self.root / "mysql"
        client.write_text(f"#!{sys.executable}\n" + '''
import os, socket, sys
sql = sys.stdin.read()
if "@@hostname" in sql:
    print(socket.gethostname(), sys.argv[sys.argv.index("-S")+1], "fixture",
          sys.argv[-1]+"@localhost", os.environ["TMPDIR"]+"/data", "1", sep="\\t")
elif "@@log_error" in sql:
    print("stderr")
''')
        client.chmod(0o700)
        script = '''
import os, sys, signal, time, run_tests, test_mysql_lifecycle as faults
from pathlib import Path
root = Path(sys.argv[1])
run_tests.storage_root = lambda disk: (root, "磁盘")
''' + setup + f"\nfaults.check({phase!r}, {disk!r})"
        return subprocess.run([sys.executable, "-c", script, str(self.root)], env=self.env,
                              cwd=Path(__file__).parent, capture_output=True, text=True, timeout=15)

    def test_fault_diagnostics_are_classified_and_redacted(self):
        for fault, code in [('RuntimeError("private-marker")', 'UNEXPECTED'),
                            ('ProcessLookupError()', 'PROCESS_EXITED_EARLY'),
                            ('faults.Fault(faults.Code.STOP_TIMEOUT)', 'STOP_TIMEOUT')]:
            result = self.run_checker(f'''
def fail(*args):
    raise {fault}
faults.run_victim = fail
''', phase="initialize")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(code, result.stderr)
            self.assertNotIn('private-marker', result.stderr)
        self.assertEqual(faults.fault_code(TimeoutError()), faults.Code.RECOVERY_TIMEOUT)

    def test_guard_recovery_deadline_starts_at_injection(self):
        result = self.run_checker('''
parent = os.getpid()
clock = time.monotonic
time.monotonic = lambda: clock() - (6 if os.getpid() != parent else 0)
''')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("回收超时", result.stderr)
        self.assertIn("RECOVERY_TIMEOUT", result.stderr)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_faults_cannot_silently_change_storage(self):
        result = self.run_checker("", disk=False)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("介质", result.stderr)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_checker_rejects_silently_skipped_directory_cleanup(self):
        result = self.run_checker("import shutil; shutil.rmtree = lambda path: None", phase="running")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("目录残留", result.stderr)

    def test_interrupted_final_cleanup_cannot_issue_success(self):
        result = self.run_checker('''
import shutil
signal.pthread_sigmask(signal.SIG_BLOCK, run_tests.INTERRUPTS)
remove = shutil.rmtree
def interrupt_cleanup(path):
    remove(path)
    if Path(path).name.startswith("rg-fault-"):
        os.kill(os.getpid(), signal.SIGHUP)
shutil.rmtree = interrupt_cleanup
''')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("故障注入通过", result.stdout)
        self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_interrupted_checker_removes_private_directory(self):
        for signum in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            with self.subTest(signum=signum):
                result = self.run_checker(f'''
fork = os.fork
def interrupt_at_fork():
    os.kill(os.getpid(), {int(signum)})
    return fork()
os.fork = interrupt_at_fork
''')
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(list(self.root.glob("rg-fault-*")))

    def test_killed_runner_does_not_leave_running_server(self):
        runner = '''
import os, signal, sys, run_tests
from pathlib import Path
root = Path(sys.argv[1])
run_tests.storage_root = lambda disk: (root, "磁盘")
run_tests.mysql = lambda *args, **kwargs: None
with run_tests.temporary_mysql({"PATH": str(root)}, True) as (data, pid):
    (root / "server.pid").write_text(str(pid))
    os.kill(os.getpid(), signal.SIGKILL)
'''
        result = subprocess.run([sys.executable, "-c", runner, str(self.root)], cwd=Path(__file__).parent,
                                env=self.env, stdout=subprocess.DEVNULL, timeout=10)
        self.assertEqual(result.returncode, -signal.SIGKILL)
        pid = int((self.root / "server.pid").read_text())
        deadline = time.monotonic() + 2
        while time.monotonic() < deadline:
            if not Path(f"/proc/{pid}").exists():
                return
            time.sleep(0.02)
        self.fail("编排器被强杀后临时实例仍在运行")


class FaultInjectionTests(unittest.TestCase):
    def test_completed_initialization_is_not_a_successful_injection(self):
        with tempfile.TemporaryDirectory() as work, subprocess.Popen(
                [sys.executable, "-c", "pass", "--initialize-insecure"]) as server:
            root = Path(work)
            data = root / "data"
            data.mkdir()
            (data / "started").touch()
            descriptor = run_tests.pidfd_call("pidfd_open", server.pid, 0)
            self.addCleanup(os.close, descriptor)
            os.waitid(os.P_PID, server.pid, os.WEXITED | os.WNOWAIT)
            instance = SimpleNamespace(pid=server.pid, pidfd=descriptor)
            with patch.object(Path, "read_bytes", return_value=b"--initialize-insecure\0"), \
                    patch("os.kill") as kill, self.assertRaises(RuntimeError):
                faults.inject(root, "initialize", instance, data)
            kill.assert_not_called()
            self.assertFalse((root / "injection.json").exists())


class ArgumentTests(unittest.TestCase):
    def test_default_and_explicit_parallelism(self):
        self.assertEqual(run_tests.parse_args(["full"]).parallel, 8)
        for count in (1, 2, 4, 8):
            with self.subTest(count=count):
                args = run_tests.parse_args(["full", "--parallel", str(count)])
                self.assertEqual(args.parallel, count)

    def test_unsupported_parallelism_is_rejected(self):
        with patch("sys.stderr"), self.assertRaises(SystemExit) as error:
            run_tests.parse_args(["full", "--parallel", "16"])
        self.assertEqual(error.exception.code, 2)


class StageTimingTests(unittest.TestCase):
    def test_stage_records_utc_boundaries_duration_and_status(self):
        report = {}
        with run_tests.measured_stage(report, "node_tests"):
            pass
        stage = report["stages"][0]
        self.assertEqual(stage["name"], "node_tests")
        self.assertEqual(stage["status"], "pass")
        self.assertRegex(stage["started_at"], r"Z$")
        self.assertRegex(stage["finished_at"], r"Z$")
        self.assertGreaterEqual(stage["duration_seconds"], 0)

    def test_failed_stage_is_recorded_before_error_propagates(self):
        report = {}
        with self.assertRaisesRegex(RuntimeError, "stage failure"):
            with run_tests.measured_stage(report, "go_tests"):
                raise RuntimeError("stage failure")
        self.assertEqual(report["stages"][0]["status"], "fail")
        self.assertIn("finished_at", report["stages"][0])


class ExecutionPolicyTests(unittest.TestCase):
    @staticmethod
    def receipt(phase):
        guard = phase == "guard"
        return dict(phase=phase, storage="磁盘", state="T", cleanup="pass", recovery_ms=75,
                    runner_exit=0 if guard else -9, guard_exit=-9 if guard else 0, server_exit=-9 if guard else None)

    def test_ci_requires_verified_faults_not_just_phase_names(self):
        phases = ["initialize", "running", "guard"]
        receipts = [self.receipt(phase) for phase in phases]
        report = dict(mode="full", status="pass", cleanup="pass", mysql_storage="磁盘", mysql_faults=phases,
                      mysql_fault_evidence=receipts, mysql_fault_cleanup="pass",
                      orchestrator_passed=sorted(REQUIRED_SELF_TESTS),
                      stages=[dict(name="orchestrator_tests", status="pass"), dict(name="mysql_fault_tests", status="pass")])
        with tempfile.TemporaryDirectory() as work:
            path = Path(work) / "report.json"
            command = [sys.executable, "-I", str(Path(__file__).with_name("check_mysql_faults.py")), str(path)]

            def gate(**changes):
                path.write_text(json.dumps({**report, **changes}))
                return subprocess.run(command, capture_output=True, timeout=5).returncode

            self.assertEqual(gate(), 0)
            for mode in ("affected", "disk"):
                self.assertNotEqual(gate(mode=mode), 0)
            self.assertNotEqual(gate(stages=report["stages"][1:]), 0)
            self.assertNotEqual(gate(orchestrator_passed=[]), 0)
            self.assertNotEqual(gate(orchestrator_passed=sorted(REQUIRED_SELF_TESTS - {"test_error_flood_does_not_create_disk_log"})), 0)
            for index, key, value in ((0, "server_exit", 7), (1, "server_exit", 7),
                                      (1, "guard_exit", False), (2, "runner_exit", False), (2, "server_exit", -9.0)):
                with self.subTest(index=index, key=key):
                    invalid = [item.copy() for item in receipts]
                    del invalid[index][key]
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)
                    invalid[index][key] = value
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)
            for key, value in (("mysql_faults", phases[:2]), ("mysql_fault_evidence", []),
                               ("mysql_fault_evidence", receipts[::-1]), ("stages", []),
                               ("cleanup", "unverified"), ("mysql_fault_cleanup", "unverified")):
                with self.subTest(key=key, value=value):
                    self.assertNotEqual(gate(**{key: value}), 0)
            for key, value in (("recovery_ms", 5001), ("state", "Z"), ("storage", "tmpfs"),
                               ("server_exit", 0), ("guard_exit", 0), ("cleanup", "unverified")):
                with self.subTest(key=key):
                    invalid = [*receipts[:2], {**receipts[2], key: value}]
                    self.assertNotEqual(gate(mysql_fault_evidence=invalid), 0)

    def test_empty_successful_checker_is_not_coverage(self):
        run = subprocess.run
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline"), \
                patch.object(subprocess, "run", side_effect=lambda args, **opts: run([sys.executable, "-c", "pass"], **opts)), \
                self.assertRaisesRegex(RuntimeError, "凭证"), \
                run_tests.database("full", {"RELAYGAUGE_TEST_MYSQL_STORAGE": "磁盘"}, report, fault_tests=True):
            self.fail("零退出码不能证明执行了故障注入")
        self.assertEqual(report["mysql_faults"], [])
        self.assertEqual(report["cleanup"], "unverified")

    def test_failed_checker_cannot_claim_clean_database(self):
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline"), \
                patch.object(subprocess, "run", side_effect=subprocess.CalledProcessError(1, ["checker", "private-fixture"])), \
                self.assertRaises(subprocess.CalledProcessError) as failure, run_tests.database("full", {}, report, fault_tests=True):
            self.fail("故障实例清理失败后不应继续")
        self.assertEqual(report["cleanup"], "unverified")
        self.assertNotIn("private-fixture", str(failure.exception))
        self.assertIn("initialize", str(failure.exception))
        self.assertEqual(report['mysql_fault_failure']['code'], 'RUNNER_EXIT')
        self.assertEqual(report['mysql_fault_failure']['phase'], 'initialize')
        self.assertGreaterEqual(report['mysql_fault_failure']['elapsed_ms'], 0)

    def test_interrupted_orchestrator_waits_for_checker_cleanup(self):
        previous = signal.signal(signal.SIGTERM, run_tests.interrupt)
        self.addCleanup(signal.signal, signal.SIGTERM, previous)
        run = subprocess.run
        checker = '''
import os, signal, sys, time
from pathlib import Path
assert os.getppid() == int(sys.argv[1])
os.kill(os.getppid(), signal.SIGTERM)
time.sleep(0.35)
Path(sys.argv[2]).touch()
'''
        with tempfile.TemporaryDirectory() as work:
            cleaned = Path(work) / "cleaned"
            command = [sys.executable, "-c", checker, str(os.getpid()), str(cleaned)]
            with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                    patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                    patch.object(run_tests, "snapshot", return_value="baseline"), \
                    patch.object(subprocess, "run", side_effect=lambda args, **opts: run(command, **opts)), \
                    self.assertRaises(KeyboardInterrupt), run_tests.database("full", {}, {}, fault_tests=True):
                self.fail("中断后不能继续执行测试")
            self.assertTrue(cleaned.exists())

    def test_real_mysql_faults_run_on_full_suites_only(self):
        tap = 'TAP version 13\n# Subtest: fixture\nok 1 - fixture\n1..1\n# tests 1\n# pass 1\n# fail 0\n# skipped 0\n# cancelled 0\n# todo 0\n'
        for mode, path, expected in (("quick", None, False), ("full", None, True), ("disk", None, True),
                                     ("affected", "go.mod", True),
                                     ("affected", "internal/relaygauge/group_rankings.go", False)):
            selection = run_tests.affected_selection([path]) if path else None
            with self.subTest(mode=mode, path=path), patch.object(run_tests, "run_framework_tests"), \
                    patch.object(run_tests, "database") as database, patch.object(run_tests, "local_upstream"), \
                    patch.object(run_tests, "run_go"), patch.object(run_tests, "check_changed_scripts"), \
                    patch.object(run_tests, "captured", return_value=SimpleNamespace(returncode=0, stdout=tap)):
                run_tests.execute(SimpleNamespace(mode=mode), selection, {}, {})
                self.assertEqual("mysql_fault_tests" in run_tests.evidence.stages(mode, selection), expected)
                self.assertEqual(database.call_args.kwargs["fault_tests"], expected)

    def test_fault_injection_checks_control_instance_after_each_phase(self):
        report = {}
        env = {"RELAYGAUGE_TEST_MYSQL_STORAGE": "磁盘"}

        def produce_receipt(command, **opts):
            Path(command[command.index("--receipt") + 1]).write_text(json.dumps(self.receipt(command[2])))

        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", side_effect=["baseline"] * 3 + ["changed", "baseline"]), \
                patch.object(subprocess, "run", side_effect=produce_receipt) as run, self.assertRaisesRegex(RuntimeError, "并行实例"), \
                run_tests.database("full", env, report, fault_tests=True):
            self.fail("故障注入失败后不应执行项目测试")
        self.assertEqual([call.args[0][2] for call in run.call_args_list], ["initialize", "running", "guard"])
        self.assertTrue(all(call.kwargs["check"] for call in run.call_args_list))
        self.assertEqual(report["mysql_faults"], ["initialize", "running"])
        self.assertIn(("mysql_fault_tests", "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def test_framework_suite_runs_once_for_each_non_dry_run_entry(self):
        selection = run_tests.affected_selection([])
        with patch.object(run_tests, "run_framework_tests") as framework_tests:
            run_tests.execute(SimpleNamespace(mode="affected"), selection, {}, {})
            run_tests.execute(SimpleNamespace(mode="affected"), selection, {}, {})
        self.assertEqual(framework_tests.call_count, 2)

    def test_successful_empty_framework_suite_is_rejected(self):
        run = subprocess.run
        with patch.object(subprocess, "run", side_effect=lambda args, **opts: run([sys.executable, "-c", "pass"], **opts)), \
                self.assertRaisesRegex(RuntimeError, "自测"):
            run_tests.run_framework_tests()

    def test_framework_rejects_unexpected_skips(self):
        script = '''
import runpy, sys, unittest
def skip_fixture(self):
    self.skipTest("fixture")
unittest.TestCase.setUp = skip_fixture
sys.argv = ["test_run_tests.py", "ArgumentTests.test_default_and_explicit_parallelism"]
runpy.run_path(sys.argv[0], run_name="__main__")
'''
        result = subprocess.run([sys.executable, "-c", script], cwd=Path(__file__).parent,
                                capture_output=True, text=True, timeout=5)
        self.assertIn("skipped=1", result.stderr)
        self.assertNotEqual(result.returncode, 0)


class DeliverySelectionTests(RepeatScenarios, unittest.TestCase):
    preflight = "scripts/test_preflight_check.py"
    github = {"scripts/test_issue_check.py", "scripts/test_delivery_check.py", preflight}
    security = {"scripts/test_check_sensitive.py", "scripts/test_security_hooks.py",
                "scripts/test_security_hooks_repair.py", preflight}

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.repo = Path(temporary.name)
        self.env = {key: value for key, value in os.environ.items()
                    if not key.startswith(("GIT_", "RELAYGAUGE_", "PELICAN_", "MYSQL_"))}
        self.env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, PYTHONDONTWRITEBYTECODE="1")
        self.git("init", "-q")
        self.tools = self.repo / ".git/bin"
        self.tools.mkdir()
        for tool in ("bash", "dirname", "git", "python3"):
            (self.tools / tool).symlink_to(sys.executable if tool == 'python3' else shutil.which(tool))
        self.env["PATH"] = str(self.tools)
        scripts = self.repo / "scripts"
        scripts.mkdir()
        for name in ("test.sh", "run_tests.py", "test_manifest.py", "check_mysql_faults.py", "exec_test_mysql.py",
                     "db_traffic_pools.py", "test_db_traffic_pools.py",
                     "db_traffic_reads.py", "test_db_traffic_reads.py",
                     "db_traffic.py", "check_db_traffic.py", "test_db_traffic_views.py",
                     "security_hooks.py", "test_mysql_lifecycle.py", "run_python_suite.py",
                     "runner_preflight.py", "runner_evidence.py", "mysql_repeat.py", "test_mysql_repeat.py",
                     "runner_coordination.py", "test_runner_coordination.py"):
            shutil.copy2(Path("scripts") / name, scripts / name)
        synthetic_storage(scripts)
        (self.repo / "scripts/test_run_tests.py").write_text(f'print({json.dumps(sorted(REQUIRED_SELF_TESTS))!r})\n')
        for name in ("gh_fixture.py", "issue_check.py", "delivery_check.py", "codex-catalog.py"):
            (scripts / name).touch()
        for path in Path("scripts").rglob("test_*.py"):
            target = self.repo / path
            if not target.exists():
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(f'''import unittest
class Example(unittest.TestCase):
    def test_selected(self):
        print("executed {path}")
''')
        self.git("add", "scripts")
        self.base = self.git("write-tree")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env, text=True).strip()

    def command(self, *args):
        return subprocess.run(["./scripts/test.sh", *args], cwd=self.repo, env=self.env, text=True,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=20)

    def test_invalid_arguments_do_not_echo_values(self):
        for args in (("mysql-repeat", "TestFixture", "--count"), ("quick", "--parallel"),
                     ("verify-report", "--report", "file", "--commit", "HEAD"), ("cli-smoke",), ("private-marker",)):
            with self.subTest(mode=args[0]):
                result = self.command(*args, "private-marker")
                self.assertEqual(result.returncode, 2)
                self.assertNotIn("private-marker", result.stdout)

    def commit(self):
        (self.repo / ".gitignore").write_text("__pycache__/\n.venv/\n")
        self.git("add", "-A")
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "fixture", "--allow-empty")
        return self.git("rev-parse", "HEAD")

    def test_formal_requires_explicit_clean_revision_and_new_report(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        self.git("checkout", "-q", "--detach")
        command = ("affected", "--base", base)
        result, report = self.reported(*command)
        self.assertEqual(result.returncode, 0)
        self.assertFalse(report["formal"])
        self.assertFalse(report["evidence"]["valid"])
        self.verify(dict(report, formal=True, evidence={"valid": True, "reasons": []}), commit, code=1)
        result, report = self.reported(*command, "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["commit"], commit)
        self.assertEqual(report["tree"], self.git("rev-parse", "HEAD^{tree}"))
        self.assertEqual(report["base"], base)
        self.assertTrue(report["evidence"]["valid"])
        path = self.tools / "report.json"
        for flags in ((), ("--report", path)):
            self.assertNotEqual(self.command(*command, "--formal", *flags).returncode, 0)
        self.assertEqual(json.loads(path.read_text()), report)
        for flags in ((), ("--base", "HEAD"), ("--base", self.base), ("--base", "missing")):
            target = self.tools / "new.json"
            target.unlink(missing_ok=True)
            self.assertNotEqual(self.command("affected", "--formal", *flags, "--report", target).returncode, 0)

    def test_git_checks_stop_formal_execution_between_suites(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        suite = self.repo / "scripts/test_delivery_check.py"
        with suite.open("a") as stream:
            stream.write('        import subprocess\n        subprocess.run(["git", "checkout", "-q", "--detach", "HEAD^"], check=True)\n')
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        self.commit()
        result, report = self.reported("affected", "--base", base, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("executed scripts/test_delivery_check.py", result.stdout)
        self.assertNotIn("executed scripts/test_issue_check.py", result.stdout)
        self.assertIn("revision_changed", report["evidence"]["reasons"])
        self.assertEqual(report["checkpoints"][-1]["commit"], base)

    def test_final_stage_drift_invalidates_successful_stages(self):
        base = self.commit()
        with (self.repo / "scripts/test_issue_check.py").open("a") as stream:
            stream.write('        from pathlib import Path\n        Path("late-change.md").touch()\n')
        self.commit()
        result, report = self.reported("affected", "--base", base, "--formal")
        self.assertEqual(result.returncode, 1)
        self.assertTrue(all(stage["status"] == "pass" for stage in report["stages"]))
        self.assertIn("dirty", report["evidence"]["reasons"])
        self.verify(dict(report, status="pass", evidence={"valid": True, "reasons": []}), "HEAD", code=1)

    def verify(self, report, commit, *flags, code=0):
        path = self.tools / "review.json"
        data = json.dumps(report) if not isinstance(report, str) else report
        path.write_text(data)
        result = self.command("verify-report", "--report", path, "--commit", commit, *flags)
        self.assertEqual(result.returncode, code, result.stdout)
        self.assertNotIn("executed ", result.stdout)
        self.assertEqual(path.read_text(), data)
        return result.stdout

    def test_verification_binds_original_commit_base_and_conditions(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        result, report = self.reported("affected", "--base", base, "--formal", "--parallel", "2")
        self.assertEqual(result.returncode, 0, result.stdout)
        other = self.commit()
        output = self.verify(report, commit, "--mode", "affected", "--base", base, "--parallel", "2")
        self.assertIn("MySQL 故障凭证：未选中", output)
        self.assertIn("同树", self.verify(report, other, code=1))
        self.assertIn("树不同", self.verify(report, base, code=1))
        for flags in (("--mode", "full"), ("--base", other), ("--parallel", "4"), ("--require-browser",)):
            self.verify(report, commit, *flags, code=1)
        self.verify(report, "missing", code=2)
        self.verify("{", commit, code=2)
        self.verify({}, commit, code=2)
        self.verify(dict(report, formal=False), commit, code=1)

    def test_formal_replays_selection_and_requires_completed_stages(self):
        self.gitleaks("8.30.1")
        base = self.commit()
        (self.repo / "README.md").touch()
        self.commit()
        command = ("affected", "--base", base, "--formal")
        result, report = self.reported(*command)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])
        (self.repo / "scripts/issue_check.py").write_text("pass\n")
        commit = self.commit()
        result, report = self.reported(*command)
        self.assertEqual(result.returncode, 0, result.stdout)
        self.verify(report, commit)
        for change in (dict(selection=dict(report["selection"], paths=[])),
                       dict(selection=dict(report["selection"], python_tests=[], reasons=[])),
                       dict(stages=report["stages"][:-1]), dict(stages=report["stages"] * 2),
                       dict(stages=[*report["stages"][:-1], dict(report["stages"][-1], status="skip")]),
                       dict(orchestrator_passed=[]), dict(preflight={}), dict(python_counts={}),
                       dict(checkpoints=report["checkpoints"][:-1]), dict(checked_scripts=[])):
            self.verify(dict(report, **change), commit, code=1)
        (self.repo / "scripts/run_python_suite.py").write_text("pass\n")
        rollback = self.commit()
        (self.repo / "scripts/issue_check.py").write_text("# change\n")
        self.commit()
        result, report = self.reported("affected", "--base", rollback, "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(report["evidence"]["valid"])

    def go_fixture(self, events, checks=""):
        self.quick_tools()
        (self.repo / "go.mod").write_text("module relaygauge\n\ngo 1.25.7\n")
        package = self.repo / "internal/relaygauge"
        package.mkdir(parents=True)
        tests = {item["Test"] for item in events if "Test" in item and "/" not in item["Test"]}
        (package / "fixture_test.go").write_text("".join(f"func {test}(t *testing.T) {{}}\n" for test in sorted(tests)))
        data = "\n".join(json.dumps(dict(Package="relaygauge/internal/relaygauge", **item)) for item in events)
        self.tool("go", f'''if test "$1" = version; then echo 'go version go1.25.7 linux/amd64'; exit; fi
{checks}
printf '%s\\n' '{data}' ''')
        (self.repo / "web").mkdir()
        (self.repo / "web/fixture.test.cjs").touch()
        self.tool("node", '''case "$1" in
--test) test "$3" = --help || echo 'TAP version 13
# Subtest: first
ok 1 - first
# Subtest: second
ok 2 - second
1..2
# tests 2
# pass 2
# fail 0
# skipped 0
# cancelled 0
# todo 0';;
*) echo v24.0.0;; esac''')

    def test_cli_smoke_requires_actual_cases_and_clean_exit(self):
        names = ("TestAstraCLI", "TestAstraCLI/offline_features", "TestAstraCLI/high")
        checks = '''test "$GOPROXY:$GOSUMDB:$GOVCS" = 'off:off:*:off' || exit 1
test "$*" = 'test -json -count=1 -timeout=2m -run ^TestAstraCLI$/^(offline_features|high)$ ./internal/relaygauge' || exit 1'''
        self.go_fixture([*[dict(Action="run", Test=name) for name in names],
                         *[dict(Action="pass", Test=name) for name in reversed(names)], dict(Action="pass")], checks)
        self.assertNotEqual(self.command("cli-smoke").returncode, 0)
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("private-marker", "echo codex-cli 0.179.0")
        self.assertEqual(self.command("cli-smoke", "--formal").returncode, 2)
        tool = self.tools / "go"
        original = tool.read_text()
        result = self.command("cli-smoke")
        self.assertEqual(result.returncode, 0, result.stdout)
        start = '"Action": "run"'
        for invalid in (original.replace("/high", "/missing"), original.replace('"pass"', '"skip"'),
                        original.replace(start, '"Action": "output"'), original.replace('"pass"', '"run"', 1),
                        original + "\nexit 1\n"):
            tool.write_text(invalid)
            result = self.command("cli-smoke")
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertNotIn("private-marker", result.stdout)
        for redirect in (" >/dev/null 2>&1", ""):
            tool.write_text(original + f"\npython3 -c 'import time; time.sleep(5)'{redirect} &\n")
            result = self.command("cli-smoke")
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertIn("残留子进程", result.stdout)
            self.assertNotIn("private-marker", result.stdout)

    def test_cli_smoke_cleans_private_build_directory_after_timeout_and_interrupt(self):
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("client", "exit 1")
        marker = self.tools / "temp-root"
        for action in ('kill -TERM "$PPID"', '''exec python3 -c 'import time; time.sleep(5)' '''):
            self.tool("go", f'''test -n "$TMPDIR" && test "$TMPDIR" = "$GOTMPDIR" || exit 1
echo "$TMPDIR" > "{marker}"
echo fixture > "$TMPDIR/artifact"
{action}''')
            if action.startswith("kill"):
                self.assertEqual(self.command("cli-smoke").returncode, 130)
            else:
                with patch.dict(os.environ, self.env, clear=True), patch.object(run_tests, "CLI_SMOKE_TIMEOUT", 1):
                    with self.assertRaisesRegex(RuntimeError, "超时"):
                        run_tests.cli_smoke([])
            self.assertFalse(Path(marker.read_text().strip()).exists())
            marker.unlink()

    def test_node_each_file_needs_a_real_test(self):
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"), dict(Action="pass")])
        for name in ("second", "third"):
            (self.repo / f"web/{name}.test.cjs").touch()
        self.commit()
        self.tool("node", '''case "$*" in
*--help) exit 0;;
--test*) name="$3"; test "$3" != web/fixture.test.cjs || name=example
echo "TAP version 13
# Subtest: $name
ok 1 - $name
1..1
# tests 1
# pass 1
# fail 0
# skipped 0
# cancelled 0
# todo 0";;
*) echo v24.0.0;; esac''')
        for flags in ((), ("--formal",)):
            result, report = self.reported("quick", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["node"], "fail")
            self.assertNotIn("go_started", report)

    def test_formal_requires_actual_go_and_node_results(self):
        self.go_fixture([dict(Action="output", Output="-test.shuffle 1234\n"),
                         dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="run", Test="TestSecond"), dict(Action="pass", Test="TestSecond"),
                         dict(Action="pass")])
        (self.repo / "web/second.test.cjs").touch()
        commit = self.commit()
        result, report = self.reported("quick", "--formal", "--shuffle")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.verify(report, commit, "--shuffle")
        self.verify(dict(report, node_results=report["node_results"][:1]), commit, code=1)
        self.verify(dict(report, node_counts=dict(report["node_counts"], tests=1, **{"pass": 1})), commit, code=1)
        self.assertEqual(report["shuffle_seeds"], {"relaygauge/internal/relaygauge": 1234})
        invalid_go = dict(report["preflight"]["go"], version="1.0.0")
        self.verify(dict(report, preflight=dict(report["preflight"], go=invalid_go)), commit, code=1)
        for change in (dict(parallel=1), dict(node="fail"), dict(node_files=[]), dict(node_counts={}), dict(go_exit=1),
                       dict(shuffle_seeds={}), dict(tests={}), dict(tests=dict(list(report["tests"].items())[:1]))):
            self.verify(dict(report, **change), commit, code=1)
        for state in ("fail", "skip", "not_run"):
            report["tests"]["relaygauge/internal/relaygauge/TestFirst"]["status"] = state
            self.verify(report, commit, code=1)
        self.tool("node", 'test "$1" = --test || echo v24.0.0')
        result, report = self.reported("quick", "--formal")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("tests", report)

    def test_conditional_skip_cannot_be_promoted_or_hide_missing_cli(self):
        name = "TestAstraCLI"
        self.go_fixture([dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                         dict(Action="run", Test=name), dict(Action="output", Test=name, Output="    private-marker"),
                         dict(Action="skip", Test=name), dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0)
        self.assertNotIn("private-marker", json.dumps(report))
        self.verify(report, "HEAD")
        item = report["tests"]["relaygauge/internal/relaygauge/" + name]
        item["status"] = "pass"
        self.verify(report, "HEAD", code=1)
        item.clear()
        item.update(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)

    def test_quick_rejects_unexpected_skips_and_impossible_passes(self):
        parser, live = "TestParseOfficialPrices", "TestFetchOfficialPricesLive"
        self.go_fixture([dict(Action="run", Test=parser), dict(Action="pass", Test=parser),
                         dict(Action="run", Test=live), dict(Action="skip", Test=live), dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0)
        self.verify(report, "HEAD")
        tests = report["tests"]
        tests[run_tests.evidence.GO_PREFIX + live] = dict(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)
        tests[run_tests.evidence.GO_PREFIX + parser] = dict(status="skip", seconds=0, reason="quick_mysql",
                                                           skip_category="quick_mysql")
        self.verify(report, "HEAD", code=1)
        tool = self.tools / "go"
        tool.write_text(tool.read_text().replace('"Action": "pass", "Test"', '"Action": "skip", "Test"'))
        result, report = self.reported("quick")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["tests"][run_tests.evidence.GO_PREFIX + parser]["reason"], "unexpected_skip")

    def test_effective_options_and_cli_are_bound_to_actual_execution(self):
        self.mysql_tools()
        self.env['TZ'] = 'private-marker'
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE="0", RELAYGAUGE_RANKING_WRITES="0", RELAYGAUGE_RANKING_ROWS="1000")
        result, small = self.reported("full", "--preflight")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(small["optional_inputs"], ["RELAYGAUGE_RANKING_ROWS"])
        self.assertEqual(small["ranking_rows"], 1000)
        self.assertEqual(small['mysql_environment'], dict(timezone='UTC', default_binding='prepared'))
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE="1", RELAYGAUGE_RANKING_ROWS="100000")
        self.env["RELAYGAUGE_TEST_CODEX"] = self.tool("private-marker", "echo codex-cli 0.179.0")
        result, large = self.reported("full", "--preflight")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(large["ranking_rows"], 100000)
        self.assertIn("RELAYGAUGE_TEST_INTERPOLATE", large["optional_inputs"])
        self.assertEqual(large['mysql_environment'], dict(timezone='UTC', default_binding='interpolated'))
        self.assertNotIn("private-marker", json.dumps(large))
        report = self.mysql_report(extra=("TestAstraCLI", "TestGroupRankingsWriteGateMySQL"))
        report.update(optional_inputs=large["optional_inputs"], ranking_rows=large["ranking_rows"])
        report['mysql_environment'] = large['mysql_environment']
        report["preflight"]["codex"] = large["preflight"]["codex"]
        self.verify(report, "HEAD", code=1)
        item = report["tests"][run_tests.evidence.GO_PREFIX + "TestAstraCLI"]
        item.clear()
        item.update(status="pass", seconds=1)
        self.verify(report, "HEAD")
        self.verify(dict(report, ranking_rows=None), "HEAD", code=1)
        self.verify(dict(report, mysql_environment=small['mysql_environment']), 'HEAD', code=1)
        self.verify(dict(report, optional_inputs=[*report["optional_inputs"], "RELAYGAUGE_RANKING_WRITES"]), "HEAD", code=1)

    def test_database_options_are_absent_without_selected_mysql(self):
        self.env.update(RELAYGAUGE_TEST_INTERPOLATE='1', RELAYGAUGE_RANKING_ROWS='1000', RELAYGAUGE_RANKING_WRITES='1')
        self.go_fixture([dict(Action='run', Test='TestFirst'), dict(Action='pass', Test='TestFirst'), dict(Action='pass')])
        self.commit()
        tool = self.tools / 'go'
        tool.write_text(tool.read_text().replace('printf', '''test -z "$RELAYGAUGE_RANKING_ROWS$RELAYGAUGE_RANKING_WRITES$RELAYGAUGE_TEST_INTERPOLATE" || exit 1
printf'''))
        result, report = self.reported('quick', '--formal')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(report['optional_inputs'], [])
        self.assertIsNone(report['ranking_rows'])
        self.verify(report, 'HEAD')
        self.verify(dict(report, optional_inputs=['RELAYGAUGE_TEST_INTERPOLATE']), 'HEAD', code=1)
        (self.repo / 'README.md').touch()
        result, report = self.reported('affected', '--base', 'HEAD', '--preflight')
        self.assertEqual(result.returncode, 0)
        self.assertEqual(report['optional_inputs'], [])
        self.assertIsNone(report['ranking_rows'])

    def test_quick_mysql_needs_fixture_evidence_including_subtests(self):
        sql = "TestCodexModelRouteMigrationMySQL"
        other = "TestDiscoverSavedStationUsesDirect"
        events = [dict(Action="run", Test=sql)]
        for name in (sql + "/database", other):
            events.extend([dict(Action="run", Test=name), dict(Action="output", Test=name,
                           Output="    fixture.go:1: run ./scripts/test.sh full for a disposable MySQL instance\n"),
                           dict(Action="skip", Test=name)])
        self.go_fixture([*events, dict(Action="pass", Test=sql), dict(Action="pass")])
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.verify(report, "HEAD")
        report["tests"][run_tests.evidence.GO_PREFIX + other] = dict(status="pass", seconds=0)
        self.verify(report, "HEAD", code=1)

    def mysql_report(self, extra=()):
        name = "TestLocalWorkspaceMySQL"
        events = [dict(Action="run", Test="TestFirst"), dict(Action="pass", Test="TestFirst"),
                  dict(Action="run", Test=name), dict(Action="output", Test=name,
                       Output="run ./scripts/test.sh full for a disposable MySQL instance"), dict(Action="skip", Test=name)]
        for test in extra:
            events.extend([dict(Action="run", Test=test), dict(Action="skip", Test=test)])
        self.go_fixture([*events, dict(Action="pass")])
        (self.repo / "requirements.txt").write_text("playwright==1.66.1\n")
        self.commit()
        result, report = self.reported("quick", "--formal")
        self.assertEqual(result.returncode, 0, result.stdout)
        phases = dict(create_database=0.01, drop_database=0.02, drop_user=0.01)
        report.update(mode="full", cleanup="pass", mysql_storage="磁盘", mysql_identity="pass", mysql_inventory="pass",
                      mysql_environment=dict(timezone='UTC', default_binding='prepared'),
                      coordination=dict(status="acquired", parallel_verification=False, wait_seconds=0,
                                        previous_cleanup_unverified=False),
                      phases=phases, create_table_seconds=0.0, mysql_faults=["initialize", "running", "guard"],
                      mysql_fault_cleanup="pass")
        report["tests"]["relaygauge/internal/relaygauge/" + name] = dict(status="pass", seconds=1, phases=phases)
        report["mysql_fault_evidence"] = [ExecutionPolicyTests.receipt(phase) for phase in report["mysql_faults"]]
        probe = dict(status="pass", reason="可用", hint="fixture", duration_seconds=0.01)
        report["preflight"].update(mysql=dict(probe, version="8.4.0"), mysqld=dict(probe, version="8.4.0"),
                                    mysql_storage=dict(probe, storage="磁盘"), mysql_identity=probe)
        self.record_stages(report, ["node_tests", "mysql_lifecycle", "mysql_startup", "mysql_fault_tests",
                                    "go_tests", "mysql_cleanup"])
        return report

    def record_stages(self, report, stages):
        names = ["orchestrator", "preflight", "orchestrator_tests", *stages]
        report["planned_stages"] = names
        report["stages"] = [dict(report["stages"][0], name=name) for name in names]
        points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
        report["checkpoints"] = [dict(report["checkpoints"][0], point=point) for point in points]

    def test_verify_requires_mysql_identity_inventory_faults_and_cleanup(self):
        report = self.mysql_report()
        self.assertIn("MySQL 故障凭证：已核验", self.verify(report, "HEAD", "--require-mysql"))
        for change in (dict(process_cleanup="unverified"), dict(cleanup="unverified"),
                       dict(mysql_identity="fail"), dict(mysql_inventory="fail"),
                       dict(mysql_fault_evidence=[]), dict(mysql_fault_cleanup="unverified"), dict(mysql_storage="unknown"),
                       dict(phases={}), dict(phases=dict(report["phases"], create_database=0))):
            self.verify(dict(report, **change), "HEAD", code=1)

    def test_formal_requires_normal_heavy_coordination(self):
        report = self.mysql_report()
        self.verify(report, "HEAD")
        for change in (dict(status="not_required"), dict(parallel_verification=True), dict(wait_seconds=-1)):
            self.verify(dict(report, coordination=dict(report["coordination"], **change)), "HEAD", code=1)
        del report["coordination"]
        self.verify(report, "HEAD", code=2)

    def add_browser_evidence(self, report):
        versions = dict(version="142.0.0.0", playwright_version="1.66.1")
        report["preflight"]["chromium"] = dict(status="pass", reason="可用", hint="fixture", duration_seconds=0.01,
                                               cleanup="pass", channel="chromium", **versions)
        scenarios = [dict(scenario=name, **versions) for name in ("workspace", "route")]
        report.update(accept="pass", browser=dict(selected=True, status="pass", scenarios=scenarios))
        return scenarios

    def test_verify_affected_full_selection_requires_mysql_fault_evidence(self):
        self.base = self.commit()
        report = self.mysql_report()
        paths = self.git("diff", "--name-only", self.base, "HEAD").splitlines()
        selection = dict(self.preview(), paths=paths)
        self.assertTrue(selection["full"])
        report.update(mode="affected", base=self.base, selection=selection)
        self.add_browser_evidence(report)
        flags = ("--mode", "affected", "--base", self.base, "--require-mysql", "--require-browser")
        self.assertIn("MySQL 故障凭证：已核验", self.verify(report, "HEAD", *flags))
        for change in (dict(mysql_fault_evidence=[]), dict(mysql_fault_cleanup="unverified")):
            self.verify(dict(report, **change), "HEAD", *flags, code=1)

    def test_browser_requires_both_executed_scenarios_and_versions(self):
        report = self.mysql_report()
        for key in ("node", "node_counts", "node_files", "mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence"):
            del report[key]
        del report["preflight"]["node"]
        scenarios = self.add_browser_evidence(report)
        report["mode"] = "accept"
        report["go_started"].remove(run_tests.evidence.GO_PREFIX + "TestFirst")
        del report["tests"][run_tests.evidence.GO_PREFIX + "TestFirst"]
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "go_tests", "mysql_cleanup"])
        self.verify(report, "HEAD", "--require-browser")
        for change in (dict(accept="not_run"), dict(browser=dict(report["browser"], scenarios=scenarios[:1])),
                       dict(browser=dict(report["browser"], selected=False))):
            self.verify(dict(report, **change), "HEAD", code=1)
        scenarios[1]["version"] = "120.0.0.0"
        self.verify(report, "HEAD", code=1)

    def test_traffic_cannot_claim_calibration_and_windows_by_stage_alone(self):
        report = self.mysql_report()
        for key in ("node", "node_counts", "node_files", "mysql_faults", "mysql_fault_cleanup", "mysql_fault_evidence",
                    "go_started", "go_packages", "go_seconds", "go_exit", "shuffle_seeds", "tests", "phases", "go_parallel"):
            del report[key]
        del report["preflight"]["node"]
        report.update(mode="db-traffic", go_runs=[], traffic=dict(smoke=False, windows=[], errors=[], discarded=[],
                                                              paired_versions=False, verdict="同版基线"))
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "db_traffic", "mysql_cleanup"])
        self.verify(report, "HEAD", code=1)

    def test_traffic_rebuilds_raw_windows_and_contributions(self):
        report = self.mysql_report()
        del report["preflight"]["node"]
        sample = TrafficTests().sample_report(False)
        traffic = sample["traffic"]
        traffic.update(paired_versions=False, builds=dict.fromkeys("AB", "a" * 64),
                       commits=dict.fromkeys("AB", report["commit"]), parameters=db_traffic.parameters(False, report["parallel"]),
                       storage=report["mysql_storage"])
        report.update(mode="db-traffic", go_runs=[], traffic=traffic, orchestrator_passed=sample["orchestrator_passed"],
                      orchestrator_count=sample["orchestrator_count"])
        self.record_stages(report, ["mysql_lifecycle", "mysql_startup", "db_traffic", "mysql_cleanup"])

        def run(name):
            key = run_tests.evidence.GO_PREFIX + name
            report["go_runs"].append(dict(test=name, build="B", stages=[dict(report["stages"][0], name="go_tests")],
                                          go_started=[key], tests={key: dict(status="pass", seconds=1, phases=report["phases"])},
                                          **{field: report[field] for field in ("phases", "create_table_seconds", "go_packages",
                                             "go_parallel", "go_seconds", "go_exit", "shuffle_seeds")}))
            report["checkpoints"].insert(-3, dict(report["checkpoints"][0], point="traffic_run"))

        for name in test_manifest.TRAFFIC_CALIBRATIONS:
            run(name)
        for window in traffic["windows"]:
            run(test_manifest.TRAFFIC_WINDOW)
            window["Start"] = "2026-01-01T00:00:00Z"
            report["go_runs"][-1]["window"] = db_traffic.evidence(window, 1)
        traffic["verdict"] = db_traffic.evaluate(traffic)
        self.assertEqual(traffic["verdict"], "同版基线")
        self.verify(report, "HEAD")
        with patch.dict(traffic, commits=dict.fromkeys("AB", "0" * 40)):
            self.verify(report, "HEAD", code=1)
        with patch.dict(traffic, batches=[dict(attempts=0, cleanup="pass", status="interrupted"), *traffic["batches"]]):
            self.verify(report, "HEAD", code=1)
        with patch.dict(report["go_runs"][-1]["window"], attempt=2):
            self.verify(report, "HEAD", code=1)
        window = traffic["windows"][0]
        for key, value in (("Seconds", 1), ("Nodes", []), ("After", dict(window["After"], Questions=11)),
                           ("Checks", dict(window["Checks"], SQL=1)), ("total", dict(window["total"], Sent=30))):
            with self.subTest(key=key), patch.dict(window, {key: value}):
                self.verify(report, "HEAD", code=1)
        with patch.dict(window["Nodes"][0]["Rows"][0], Received=2):
            self.verify(report, "HEAD", code=1)
        with patch.dict(traffic, comparisons={}):
            self.verify(report, "HEAD", code=1)
        for key in ("Before", "After", "Checks"):
            with patch.dict(window):
                del window[key]
                self.verify(report, "HEAD", code=2)
        run(test_manifest.TRAFFIC_WINDOW)
        runs = report["go_runs"]
        index = len(test_manifest.TRAFFIC_CALIBRATIONS)
        runs.insert(index, runs.pop())
        runs[index + 1]["window"] = db_traffic.evidence(window, 2)
        traffic["batches"][0]["attempts"] += 1
        traffic["discarded"] = [dict(window, gaps=["Questions"])]
        runs[index]["window"] = db_traffic.evidence(traffic["discarded"][0], 1)
        self.verify(report, "HEAD", code=1)
        traffic["discarded"][0]["After"] = dict(window["After"], Questions=11)
        runs[index]["window"] = db_traffic.evidence(traffic["discarded"][0], 1)
        self.verify(report, "HEAD")

    def test_formal_git_states_and_development_warning(self):
        self.gitleaks("8.30.1")
        commit = self.commit()
        (self.repo / ".venv").mkdir()
        (self.repo / ".venv/cache").touch()

        def rejected(state):
            result, report = self.reported("delivery", "--formal")
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["worktree"], state)
            self.assertNotIn("orchestrator_passed", report)

        untracked = self.repo / "notes.md"
        untracked.touch()
        rejected("dirty")
        untracked.unlink()
        script = self.repo / "scripts/issue_check.py"
        script.write_text("pass\n")
        rejected("dirty")
        self.git("add", "scripts")
        rejected("dirty")
        self.git("restore", "--source=HEAD", "--staged", "--worktree", "scripts")
        for marker in ("MERGE_HEAD", "rebase-merge"):
            pending = self.repo / ".git" / marker
            pending.write_text(commit) if marker == "MERGE_HEAD" else pending.mkdir()
            rejected("operation")
            result, report = self.reported("delivery")
            self.assertEqual(result.returncode, 0)
            self.assertIn("operation", result.stdout)
            self.assertFalse(report["evidence"]["valid"])
            pending.unlink() if pending.is_file() else pending.rmdir()
        self.env["GIT_INDEX_FILE"] = str(self.tools / "other-index")
        self.git("read-tree", "HEAD")
        rejected("unknown")
        del self.env["GIT_INDEX_FILE"]
        self.git("checkout", "-qb", "other")
        script.write_text("# other\n")
        other = self.commit()
        self.git("checkout", "-q", "--detach", commit)
        script.write_text("# ours\n")
        self.commit()
        with self.assertRaises(subprocess.CalledProcessError):
            self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org", "merge", other)
        rejected("conflict")

    def preview(self):
        result = self.command("affected", "--base", self.base, "--dry-run")
        self.assertEqual(result.returncode, 0, result.stdout)
        return json.loads(result.stdout.splitlines()[-1])

    def assert_sample_selection(self, plan, expected):
        sample = self.github | self.security
        self.assertCountEqual([suite for suite in plan["python_tests"] if suite in sample], expected)

    def test_preflight_requires_its_own_source_and_hook_fixture(self):
        for source in ("scripts/preflight_check.py", self.preflight, "scripts/test_security_hooks.py",
                       "scripts/commit_preflight.py", "scripts/security_hooks.py"):
            with self.subTest(source=source):
                path = self.repo / source
                original = path.read_bytes() if path.exists() else None
                path.write_text("pass\n")
                expected = {self.preflight} if source in (self.preflight, "scripts/preflight_check.py") else (
                    self.security - {"scripts/test_check_sensitive.py"})
                plan = self.preview()
                self.assert_sample_selection(plan, expected)
                self.assertTrue(any(source in reason and self.preflight in reason for reason in plan["reasons"]))
                if original is None:
                    path.unlink()
                else:
                    path.write_bytes(original)

    def test_shared_github_changes_explain_all_suites_once(self):
        for source in ("scripts/gh_fixture.py", "scripts/issue_check.py"):
            (self.repo / source).unlink()
        plan = self.preview()
        self.assert_sample_selection(plan, self.github)
        for source in ("scripts/gh_fixture.py", "scripts/issue_check.py"):
            for suite in self.github:
                self.assertTrue(any(source in reason and suite in reason for reason in plan["reasons"]))

    def test_rename_keeps_old_dependency_and_test_shared_by_repair(self):
        self.git("mv", "scripts/issue_check.py", "moved.py")
        (self.repo / "scripts/test_security_hooks.py").write_text("pass\n")
        self.assert_sample_selection(self.preview(), self.github | {
            "scripts/test_security_hooks.py", "scripts/test_security_hooks_repair.py"})

    def test_affected_executes_preview_and_reports_failure(self):
        suite = "scripts/test_delivery_check.py"
        (self.repo / suite).write_text(f'print("executed {suite}")\nraise SystemExit(1)\n')
        (self.repo / "scripts/delivery_check.py").unlink()
        plan = self.preview()
        self.assert_sample_selection(plan, [suite])
        result = self.command("affected", "--base", self.base, "--report", "result.json")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertEqual(result.stdout.splitlines().count(f"executed {suite}"), 1)
        report = json.loads((self.repo / "result.json").read_text())
        self.assertEqual(report["status"], "fail")
        self.assertEqual(report["selection"]["python_tests"], plan["python_tests"])
        stages = [stage for stage in report["stages"] if stage["name"] == suite]
        self.assertEqual([stage["status"] for stage in stages], ["fail"])
        self.assertGreaterEqual(stages[0]["duration_seconds"], 0)

    def test_affected_and_ci_reject_skipped_cases(self):
        suite = "scripts/test_delivery_check.py"
        (self.repo / suite).write_text('''import unittest
class Example(unittest.TestCase):
    def test_unavailable(self):
        self.skipTest("fixture")
if __name__ == "__main__":
    unittest.main()
''')
        self.gitleaks("8.30.1")
        for args in (("affected", "--base", self.base), ("delivery",)):
            with self.subTest(args=args):
                output = self.repo / f"{args[0]}.json"
                result = self.command(*args, "--report", str(output))
                self.assertIn("skipped=1", result.stdout)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                report = json.loads(output.read_text())
                self.assertIn((suite, "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def test_affected_and_ci_reject_clean_exit_during_suite_loading(self):
        suite = "scripts/test_delivery_check.py"
        self.gitleaks("8.30.1")
        for phase, source in (("import", "import sys\nsys.exit(0)\n"),
                              ("load_tests", "def load_tests(loader, tests, pattern):\n    raise SystemExit(0)\n")):
            (self.repo / suite).write_text(source)
            for args in (("affected", "--base", self.base), ("delivery",)):
                with self.subTest(phase=phase, mode=args[0]):
                    output = self.repo / f"{phase}-{args[0]}.json"
                    result = self.command(*args, "--report", str(output))
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    report = json.loads(output.read_text())
                    self.assertEqual(report["status"], "fail")
                    self.assertIn((suite, "fail"), [(stage["name"], stage["status"]) for stage in report["stages"]])

    def unused_suite_path(self, name):
        path = Path("scripts") / name
        while (self.repo / path).exists():
            path = path.with_stem(path.stem + "_")
        return path.as_posix()

    def test_affected_and_ci_reject_unregistered_and_stale_suites(self):
        stale = "scripts/test_delivery_check.py"
        renamed = self.unused_suite_path("test_new_delivery.py")
        extra = self.unused_suite_path("test_new_guard.py")
        (self.repo / stale).rename(self.repo / renamed)
        (self.repo / extra).write_text("pass\n")
        for args in (("affected", "--base", self.base, "--dry-run"), ("delivery",)):
            with self.subTest(args=args):
                result = self.command(*args)
                self.assertNotEqual(result.returncode, 0)
                for item in (stale, renamed, extra, "归属", "依赖"):
                    self.assertIn(item, result.stdout)

    def test_registering_another_shared_suite_unblocks_selection_and_execution(self):
        extra = self.unused_suite_path("test_extra_guard.py")
        (self.repo / extra).write_text(f'''import unittest
class Extra(unittest.TestCase):
    def test_extra(self):
        print("executed {extra}")
''')
        for args in (("affected", "--base", self.base), ("delivery",)):
            result = self.command(*args)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(extra, result.stdout)
        with (self.repo / "scripts/test_manifest.py").open("a") as manifest:
            manifest.write(f'\nPYTHON_SUITES["{extra}"] = {{"scripts/gh_fixture.py"}}\n')
        self.git("add", "scripts")
        self.base = self.git("write-tree")
        (self.repo / "scripts/gh_fixture.py").write_text("pass\n")
        plan = self.preview()
        self.assertTrue(self.github | {extra} <= set(plan["python_tests"]))
        for args in (("affected", "--base", self.base), ("delivery",)):
            self.gitleaks("8.30.1")
            result = self.command(*args)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(result.stdout.splitlines().count(f"executed {extra}"), 1)
        shutil.copy2("scripts/test_run_tests.py", self.repo / "scripts/test_run_tests.py")
        check = subprocess.run([sys.executable, "scripts/test_run_tests.py",
                                "DeliverySelectionTests.test_shared_github_changes_explain_all_suites_once"],
                               cwd=self.repo, env=self.env, text=True, capture_output=True, timeout=20)
        self.assertEqual(check.returncode, 0, check.stderr)

    def gitleaks(self, version):
        tool = self.tools / "gitleaks"
        tool.write_text(f"#!/bin/sh\necho {version}\n")
        tool.chmod(0o700)

    def reported(self, *args):
        report = self.tools / "report.json"
        report.unlink(missing_ok=True)
        result = self.command(*args, "--report", report)
        self.assertTrue(report.is_file(), result.stdout)
        return result, json.loads(report.read_text())

    def tool(self, name, body):
        tool = self.tools / name
        tool.write_text("#!/bin/sh\n" + body + "\n")
        tool.chmod(0o700)
        return str(tool)

    def quick_tools(self):
        (self.repo / "go.mod").write_text("module example\n\ngo 1.25.7\n")
        self.tool("go", '''test "$GOPROXY" = off && test "$1" = version || exit 1
echo 'go version go1.25.7 linux/amd64' ''')
        self.tool("node", '''case "$1" in
--test) test "$*" = '--test --test-reporter=tap --help' || exit 1;;
*) echo v24.0.0;; esac''')

    def test_quick_probes_tools_before_tests_but_not_for_docs(self):
        (self.repo / "README.md").touch()
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git"})
        for flags in ((), ("--preflight",)):
            result, report = self.reported("quick", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn("orchestrator_passed", report)
            for name in ("go", "node"):
                probe = report["preflight"][name]
                self.assertEqual(probe["status"], "fail")
                self.assertTrue(probe["reason"] and probe["hint"])
                self.assertGreaterEqual(probe["duration_seconds"], 0)
        self.quick_tools()
        result, report = self.reported("quick", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(set(report["preflight"]), {"python", "git", "node", "go"})
        self.tool("node", 'test "$1" != --test || exit 1; echo v24.0.0')
        self.tool("go", "echo 'go version go1.25.6 linux/amd64'; echo private-marker >&2")
        result, report = self.reported("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("private-marker", result.stdout + json.dumps(report))
        self.assertEqual(report["preflight"]["node"]["status"], "fail")
        self.assertEqual(report["preflight"]["go"]["status"], "fail")

    def test_preflight_only_is_not_a_test_or_reusable_pass(self):
        self.gitleaks("8.30.1")
        result, report = self.reported("delivery", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn("executed ", result.stdout)
        self.assertNotIn("orchestrator_passed", report)
        self.assertEqual(report["status"], "preflight_only")
        self.assertEqual(report["cleanup"], "not_started")
        self.assertEqual(report["preflight"]["gitleaks"]["status"], "pass")
        self.gitleaks("8.30.0")
        for flags in ((), ("--preflight",)):
            result, report = self.reported("delivery", *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(report["status"], "fail")
            self.assertNotIn("orchestrator_passed", report)
            self.assertEqual(report["preflight"]["gitleaks"]["status"], "fail")
            self.assertIn("8.30.1", report["preflight"]["gitleaks"]["hint"])
            self.assertNotIn("executed ", result.stdout)

    def test_probe_timeout_reaps_detached_child_and_reports_other_failures(self):
        self.tool("node", '''exec python3 -c '
import subprocess, sys
from pathlib import Path
child = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(9)"], start_new_session=True)
Path(".git/child").write_text(str(child.pid))
child.wait()' ''')
        result, report = self.reported("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        child = int((self.repo / ".git/child").read_text())
        self.assertFalse(Path(f"/proc/{child}").exists())
        self.assertIn("超时", report["preflight"]["node"]["reason"])
        self.assertEqual(report["preflight"]["go"]["status"], "fail")

    def mysql_tools(self):
        self.quick_tools()
        for tool in ("mysqld", "mysql"):
            self.tool(tool, f'''test "$*" = "--no-defaults --version" || {{ echo unsafe >.git/started; exit 1; }}
echo "{tool}  Ver 8.4.0"''')
        self.tool("stat", "echo ext4")

    def test_mysql_preflight_is_static_and_honors_disk_policy(self):
        self.mysql_tools()
        with (self.repo / "scripts/exec_test_mysql.py").open("a") as stream:
            stream.write("\nfrom types import SimpleNamespace\nshutil = SimpleNamespace(disk_usage=lambda path: SimpleNamespace(free=0))\n")
        result, report = self.reported("disk", "--preflight")
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertEqual(report["preflight"]["mysql_storage"]["storage"], "磁盘")
        self.tool("stat", "echo tmpfs")
        result, report = self.reported("disk", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        probes = report["preflight"]
        self.assertEqual(probes["mysql_storage"]["status"], "fail")
        for name in ("mysql", "mysqld", "mysql_identity"):
            self.assertEqual(probes[name]["status"], "pass", result.stdout)
        self.assertNotIn("chromium", probes)
        self.assertFalse((self.repo / ".git/started").exists())
        (self.tools / "mysql").unlink()
        (self.tools / "mysqld").unlink()
        result, report = self.reported("serve", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("mysql", "mysqld"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.assertNotIn("chromium", report["preflight"])
        self.assertNotIn("node", report["preflight"])

    def test_race_requires_both_cgo_and_c_compilation(self):
        self.mysql_tools()
        self.tool("go", '''case "$*" in
version) echo 'go version go1.25.7 linux/amd64';;
'env CGO_ENABLED') echo "$CGO_ENABLED";;
'env CC') echo cc;; esac''')
        self.env["CGO_ENABLED"] = "0"
        result, report = self.reported("race", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("cgo", "cc"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.env["CGO_ENABLED"] = "1"
        self.tool("cc", "read source; test -n \"$source\"")
        result, report = self.reported("race", "--preflight")
        for name in ("cgo", "cc"):
            self.assertEqual(report["preflight"][name]["status"], "pass", result.stdout)

    def test_traffic_rejects_non_commit_before_mysql(self):
        self.mysql_tools()
        self.commit()
        result, report = self.reported("db-traffic", "--baseline", self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("orchestrator_passed", report)
        self.assertEqual(report["preflight"]["baseline"]["status"], "fail")
        self.assertFalse((self.repo / ".git/started").exists())
        result, report = self.reported("db-traffic", "--preflight")
        self.assertNotIn("baseline", report["preflight"])

    def test_preflight_requires_tap_and_all_baseline_calibrations(self):
        self.mysql_tools()
        self.tool("node", 'case "$*" in *--test-reporter=tap*) exit 1;; *) echo v24.0.0;; esac')
        package = self.repo / "internal/relaygauge"
        package.mkdir(parents=True)
        fixture = package / "traffic_test.go"
        fixture.write_text("func TestDBTrafficWindowMySQL(t *testing.T) {}\n")
        baseline = self.commit()
        for mode, probe, flags in (("quick", "node", ()), ("db-traffic", "baseline", ("--baseline", baseline))):
            with self.subTest(probe=probe):
                result, report = self.reported(mode, "--preflight", *flags)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(report["preflight"][probe]["status"], "fail")
        with fixture.open("a") as stream:
            for test in ("TestDBTrafficMySQL", "TestDBTrafficLogMySQL", "TestDBTrafficRankingFallbackMySQL"):
                stream.write(f"func {test}(t *testing.T) {{}}\n")
        result, report = self.reported("db-traffic", "--preflight", "--baseline", self.commit())
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_only_full_validates_explicit_cli_and_version(self):
        self.mysql_tools()
        self.env["RELAYGAUGE_TEST_CODEX"] = str(self.tools / "private-marker")
        for version in (None, "0.178.9", "0.179.0-rc.1", "invalid", "0.179.0"):
            if version:
                self.tool("private-marker", f'test "$*" = --version || exit 1; echo "codex-cli {version}"')
            result, report = self.reported("full", "--preflight")
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            expected = "pass" if version == "0.179.0" else "fail"
            self.assertEqual(report["preflight"]["codex"]["status"], expected)
            self.assertNotIn("chromium", report["preflight"])
            self.assertNotIn("mysqldump", report["preflight"])
        self.env["RELAYGAUGE_TEST_CODEX"] = "absent"
        result, report = self.reported("disk", "--preflight")
        self.assertNotIn("codex", report["preflight"])

    def test_upgrade_inputs_are_checked_only_when_enabled(self):
        self.mysql_tools()
        candidate = self.tool("candidate", "echo unsafe >.git/started")
        self.env.update(PELICAN_TEST_WORKBENCH_A=candidate, PELICAN_TEST_WORKBENCH_C="absent",
                        PELICAN_TEST_WORKBENCH_PRE_STREAMING="absent", PELICAN_TEST_BACKUP_DIR="absent")
        result, report = self.reported("full", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        for name in ("workbench_b", "workbench_c", "workbench_pre_streaming"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        self.assertNotIn("backup", report["preflight"])
        self.assertNotIn("mysqldump", report["preflight"])
        self.env.update(PELICAN_TEST_WORKBENCH_LEGACY=candidate, PELICAN_TEST_WORKBENCH_PRE_RETIREMENT="absent")
        result, report = self.reported("full", "--preflight")
        for name in ("backup", "mysqldump", "workbench_b", "workbench_pre_retirement"):
            self.assertEqual(report["preflight"][name]["status"], "fail")
        with tempfile.TemporaryDirectory() as backup:
            self.env.update(PELICAN_TEST_BACKUP_DIR=backup, PELICAN_TEST_WORKBENCH_B=candidate,
                            PELICAN_TEST_WORKBENCH_PRE_RETIREMENT=candidate, PELICAN_TEST_WORKBENCH_C=candidate,
                            PELICAN_TEST_WORKBENCH_PRE_STREAMING=candidate)
            self.tool("mysqldump", 'test "$*" = "--no-defaults --version" || exit 1; echo "mysqldump  Ver 8.4.0"')
            result, report = self.reported("full", "--preflight")
            for name in ("backup", "mysqldump", "workbench_a", "workbench_b", "workbench_legacy"):
                self.assertEqual(report["preflight"][name]["status"], "pass", result.stdout)
            self.assertEqual(list(Path(backup).iterdir()), [])
            self.assertNotIn(backup, result.stdout + json.dumps(report))
            self.assertFalse((self.repo / ".git/started").exists())
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertTrue(report["selection"]["full"])
        self.assertNotIn("backup", report["preflight"])
        self.assertNotIn("workbench_legacy", report["preflight"])

    def browser_fixture(self):
        self.mysql_tools()
        self.env["PYTHONPATH"] = str(self.tools)
        (self.repo / "requirements.txt").write_text("playwright==1.66.1\n")
        metadata = self.tools / "playwright-1.66.1.dist-info"
        metadata.mkdir()
        (metadata / "METADATA").write_text("Name: playwright\nVersion: 1.66.1\n")
        package = self.tools / "playwright"
        package.mkdir()
        (package / "__init__.py").touch()
        (package / "sync_api.py").write_text('''
from pathlib import Path
from types import SimpleNamespace
class sync_playwright:
    def __enter__(self):
        self.chromium = self
        return self
    def __exit__(self, *args): pass
    def launch_persistent_context(self, user_data_dir, *, channel, headless, args):
        assert channel == "chromium" and headless and any("~NOTFOUND" in arg for arg in args)
        Path(user_data_dir).mkdir(exist_ok=True)
        Path(".git/profile").write_text(str(user_data_dir))
        if Path(".git/block").exists():
            import os, time
            Path(".git/browser").write_text(str(os.getpid()))
            time.sleep(20)
        if Path(".git/unavailable").exists(): raise RuntimeError("private-marker")
        self.browser = SimpleNamespace(version="142.0.0.0")
        return self
    def new_page(self):
        Path(".git/opened").touch()
        return SimpleNamespace(url="about:blank", close=lambda: None)
    def close(self): Path(".git/closed").touch()
''')

    def test_browser_launch_fails_before_business_tests_or_mysql(self):
        self.browser_fixture()
        self.commit()
        (self.repo / ".git/unavailable").touch()
        self.assertTrue(self.preview()["accept"])
        profile = self.repo / ".git/profile"
        self.assertFalse(profile.exists())
        for flags in ((), ("--preflight",)):
            result, report = self.reported("affected", "--base", self.base, *flags)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn("private-marker", result.stdout + json.dumps(report))
            self.assertNotIn("orchestrator_passed", report)
            self.assertEqual(report["preflight"]["chromium"]["status"], "fail")
            self.assertIn("启动", report["preflight"]["chromium"]["reason"])
            self.assertEqual(report["preflight_only"], bool(flags))
            self.assertFalse(Path(profile.read_text()).exists())
            self.assertFalse((self.repo / ".git/started").exists())
        (self.repo / ".git/unavailable").unlink()
        result, report = self.reported("accept", "--preflight")
        self.assertEqual(report["preflight"]["chromium"]["status"], "pass", result.stdout)
        self.assertTrue((self.repo / ".git/opened").exists())
        self.assertTrue((self.repo / ".git/closed").exists())
        self.assertFalse(Path(profile.read_text()).exists())
        (self.repo / "requirements.txt").write_text("playwright==1.66.2\n")
        result, report = self.reported("accept", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report["preflight"]["chromium"]["status"], "fail")

    def test_interrupt_during_browser_preflight_cleans_profile_and_process(self):
        self.browser_fixture()
        (self.repo / ".git/block").touch()
        marker = self.repo / ".git/browser"
        report = self.tools / "report.json"
        with subprocess.Popen(["./scripts/test.sh", "accept", "--preflight", "--report", report], cwd=self.repo,
                              env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as runner:
            try:
                deadline = time.monotonic() + 8
                while not marker.exists() and runner.poll() is None and time.monotonic() < deadline:
                    time.sleep(0.02)
                self.assertTrue(marker.exists())
            finally:
                runner.terminate()
            self.assertEqual(runner.wait(timeout=6), 130)
        self.assertFalse(Path(f"/proc/{int(marker.read_text())}").exists())
        self.assertFalse(Path((self.repo / ".git/profile").read_text()).exists())
        self.assertEqual(json.loads(report.read_text())["status"], "interrupted")

    def test_affected_preflight_follows_runner_and_playwright_inputs(self):
        (self.repo / "requirements.txt").write_text("playwright==0.0.0\n")
        self.assertTrue(self.preview()["accept"])
        result, report = self.reported("affected", "--base", self.base, "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("chromium", report["preflight"])
        self.assertNotIn("node", report["preflight"])
        with (self.repo / "scripts/runner_preflight.py").open("a") as stream:
            stream.write("\n")
        plan = self.preview()
        self.assertTrue(plan["full"])
        self.assert_sample_selection(plan, self.github | self.security)

    def test_preflight_bootstrap_does_not_disclose_failed_git_input(self):
        result = self.command("affected", "--preflight", "--base", "private-marker")
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("private-marker", result.stdout)
        self.assertIn("--base", result.stdout)
        (self.tools / "git").unlink()
        self.tool("git", "exit 0")
        result, report = self.reported("quick", "--preflight")
        self.assertEqual(report["preflight"]["git"]["status"], "fail")
        self.assertEqual(report["preflight"]["go"]["status"], "fail")
        (self.tools / "python3").unlink()
        result = self.command("quick", "--preflight")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Python 3.9", result.stdout)

    def test_ci_executes_all_delivery_suites_once(self):
        self.gitleaks("8.30.1")
        result = self.command("delivery")
        self.assertEqual(result.returncode, 0, result.stdout)
        executed = [line.removeprefix("executed ") for line in result.stdout.splitlines() if line.startswith("executed ")]
        self.assertTrue(self.github | self.security <= set(executed))
        self.assertEqual(len(executed), len(set(executed)))

    def test_version_probe_uses_filtered_test_environment(self):
        self.env.update(MYSQL_HOST="fixture", HTTPS_PROXY="fixture", RELAYGAUGE_LIVE_PRICE_TEST="fixture")
        self.gitleaks("8.30.1")
        with (self.tools / "gitleaks").open("a") as tool:
            tool.write('test -z "$MYSQL_HOST$HTTPS_PROXY$RELAYGAUGE_LIVE_PRICE_TEST"\n')
        result = self.command("delivery")
        self.assertEqual(result.returncode, 0, result.stdout)

    def test_scanner_dependencies_require_pinned_tool_only_at_execution(self):
        for source in ("scripts/check_sensitive.py", ".gitleaks.toml", "scripts/reviewed-lines.json"):
            (self.repo / source).write_text("\n")
        plan = self.preview()
        self.assert_sample_selection(plan, self.security)
        for version in (None, "8.30.0"):
            if version:
                self.gitleaks(version)
            with self.subTest(version=version):
                result = self.command("affected", "--base", self.base)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("Gitleaks 8.30.1", result.stdout)
                self.assertIn("docs/deployment.md", result.stdout)
                self.assertNotIn("executed ", result.stdout)
                self.assertEqual((self.tools / "gitleaks").exists(), bool(version))

    def test_only_runner_fallback_includes_full_browser_regression(self):
        helper = self.repo / "scripts/codex-catalog.py"
        helper.write_text("pass\n")
        self.assertEqual(self.preview()["python_tests"], [])
        result = self.command("affected", "--base", self.base)
        self.assertEqual(result.returncode, 0, result.stdout)
        for name, full in (("release_guard.sh", False), ("test_manifest.py", True), ("check_db_traffic.py", True),
                           ("run_tests.py", True), ("test_mysql_lifecycle.py", True)):
            path = self.repo / "scripts" / name
            with self.subTest(name=name):
                with path.open("a") as script:
                    script.write("\n")
                plan = self.preview()
                self.assertTrue(self.github | self.security <= set(plan["python_tests"]))
                self.assertEqual(plan["full"], full)
                self.assertEqual(plan["accept"], full)
            if full:
                self.git("restore", str(path))
            else:
                path.unlink()


class AffectedSelectionTests(unittest.TestCase):
    def select(self, *paths):
        return run_tests.affected_selection(list(paths))

    def test_web_changes_run_node_tests(self):
        selected = self.select("web/codex_routes_ui.js")
        self.assertTrue(selected["node"])
        self.assertFalse(selected["node_all"])
        self.assertEqual(selected["node_files"], {"web/codex_routes_ui.test.cjs"})
        self.assertTrue(selected["accept"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_regex"], ["^TestLocalWorkspaceMySQL$"])

    def test_web_changes_without_same_stem_node_test_run_all_node_tests(self):
        selected = self.select("web/index.html")
        self.assertTrue(selected["node"])
        self.assertTrue(selected["node_all"])
        self.assertEqual(selected["node_files"], set())

    def test_go_change_with_same_stem_test_runs_only_companion_test_names(self):
        selected = self.select("internal/relaygauge/official_price_parser.go")
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/official_price_parser_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestFetchOfficialPricesLive|TestParseOfficialPrices|TestParseOfficialPricesRejectInvalid|"
            "TestSeedPricesRetainLegacySnapshots)$"
        ])

    def test_go_change_with_companion_runs_only_its_tests(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])
        self.assertTrue(selected["needs_mysql"])

    def test_go_change_without_companion_uses_existing_test_domain(self):
        selected = self.select("internal/relaygauge/official_price_sync.go")
        self.assertEqual(selected["go_test_files"], set())
        self.assertEqual(selected["go_regex"], [run_tests.FILTERS["billing"]])
        self.assertTrue(selected["needs_mysql"])

    def test_standalone_go_package_change_runs_that_package(self):
        selected = self.select("internal/responses/proxy.go")
        self.assertEqual(selected["go_packages"], {"./internal/responses"})
        self.assertFalse(selected["needs_mysql"])

    def test_known_relaygauge_area_selects_mysql_specialty(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])

    def test_unknown_relaygauge_change_fails_safe_to_full_mysql_package(self):
        selected = self.select("internal/relaygauge/unclassified_feature.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_regex"], [])

    def test_shared_go_dependency_change_runs_full_go_and_node_suites(self):
        selected = self.select("go.mod")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["node"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./..."})

    def test_meter_changes_run_mysql_calibration(self):
        selected = self.select('internal/dbtraffic/mysql.go')
        self.assertTrue(selected['needs_mysql'])
        self.assertIn('./internal/relaygauge', selected['go_packages'])
        self.assertTrue(not selected['go_regex'] or any('DBTraffic' in regex for regex in selected['go_regex']))

    def test_traffic_runner_requires_full_suite_and_opt_in_windows(self):
        for path in ('scripts/db_traffic.py', 'scripts/db_traffic_reads.py', 'scripts/db_traffic_pools.py', db_traffic.VIEW_SOURCE):
            self.assertTrue(self.select(path)['full'])
        for name in (test_manifest.TRAFFIC_WINDOW, test_manifest.TRAFFIC_READS, test_manifest.TRAFFIC_POOLS):
            self.assertEqual(test_manifest.OPTIONAL_TESTS[name], 'benchmark')
        self.assertTrue(set(test_manifest.TRAFFIC_CALIBRATIONS).isdisjoint(test_manifest.OPTIONAL_TESTS))

    def test_traffic_scope_covers_cumulative_changes_and_comparison_errors(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            env = dict(PATH=os.environ['PATH'], HOME=directory, GIT_CONFIG_NOSYSTEM='1')

            def command(*args):
                return subprocess.check_output(args, cwd=root, env=env, text=True, stderr=subprocess.PIPE).strip()

            def git(*args):
                return command('git', '-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', *args)

            def scope(expected):
                result = command(sys.executable, '-I', test_manifest.__file__, '--traffic-scope')
                self.assertEqual(result, 'traffic=' + expected)

            git('init', '-q')
            git('commit', '-qm', 'base', '--allow-empty')
            scope('true')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            (root / 'README.md').touch()
            git('add', '.')
            git('commit', '-qm', 'docs')
            scope('false')
            (root / 'scripts').mkdir()
            (root / 'scripts/check_db_traffic.py').touch()
            git('add', '.')
            git('commit', '-qm', 'checker')
            scope('true')
            (root / 'README.md').write_text('docs')
            git('commit', '-qam', 'later docs')
            scope('true')
            git('update-ref', 'refs/remotes/origin/main', 'HEAD')
            (root / 'internal/dbtraffic').mkdir(parents=True)
            (root / 'internal/dbtraffic/meter.go').touch()
            git('add', '.')
            git('commit', '-qm', 'meter')
            scope('true')
            package = root / 'internal/relaygauge'
            package.mkdir()
            for name in ('store.go', 'http.go', 'codex_billing.go'):
                with self.subTest(path=name):
                    git('update-ref', 'refs/remotes/origin/main', 'HEAD')
                    (package / name).touch()
                    git('add', '.')
                    git('commit', '-qm', name)
                    scope('true')

    def test_runner_change_runs_full_suite(self):
        selected = self.select("scripts/run_tests.py")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["go"])
        self.assertEqual(selected["go_packages"], {"./..."})
        self.assertTrue(selected["tooling"])
        self.assertTrue(selected["needs_mysql"])

    def test_docs_only_change_does_not_select_code_suites(self):
        selected = self.select("docs/mysql-test-environment.md")
        self.assertFalse(selected["node"])
        self.assertFalse(selected["go"])
        self.assertFalse(selected["needs_mysql"])

    def test_route_code_does_not_fall_into_general_relay_filter(self):
        selected = self.select("internal/relaygauge/codex_routes_store.go")
        self.assertTrue(selected["accept"])
        self.assertEqual(selected["go_regex"], [
            "^(TestCodexOrderedChannelsSkipFrozenPrimary|TestCodexRouteCredentials|"
            "TestCodexRouteReviewAndAvailabilityMySQL|TestResponsesLegacyGroupAfterRouteRemoval)$"
            "|^TestLocalWorkspaceMySQL$"
        ])

    def test_browser_coverage_and_full_package_are_not_lost(self):
        for path in ("web/index.html", "browser-extension/worker.js", "scripts/accept-route.py",
                     "scripts/seed-codex-overview-fixture.py", "internal/relaygauge/site_egress.go",
                     "scripts/run_tests.py", "scripts/exec_test_mysql.py", "scripts/test_mysql_lifecycle.py",
                     "scripts/check_mysql_faults.py", "cmd/relaygauge/main.go"):
            with self.subTest(path=path):
                self.assertTrue(self.select(path)["accept"])
                self.assertEqual(self.select("internal/relaygauge/unknown.go", path)["go_regex"], [])
        for path in ("docs/example.md", "internal/relaygauge/group_rankings.go"):
            self.assertFalse(self.select(path)["accept"])

    def test_inherited_database_and_external_settings_are_not_used(self):
        source = dict(PELICAN_TEST_MYSQL_SOCKET="unexpected", RELAYGAUGE_LIVE_PRICE_TEST="1",
                      MYSQL_PWD="unexpected", RELAYGAUGE_TEST_MYSQL_PID="unexpected", RELAYGAUGE_DATABASE="unexpected",
                      RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS="unexpected", RELAYGAUGE_TEST_SESSION="serve",
                      HTTPS_PROXY="unexpected", http_proxy="unexpected", RELAYGAUGE_REMOTE_HOST="unexpected")
        optional = dict(RELAYGAUGE_TEST_CODEX="fixture-cli", PELICAN_TEST_WORKBENCH_A="fixture-a",
                        PELICAN_TEST_WORKBENCH_LEGACY="fixture-legacy", PELICAN_TEST_BACKUP_DIR="fixture-dir")
        source.update(optional)
        for mode in ("quick", "affected", "accept", "serve", "disk", "race", *run_tests.FILTERS):
            with self.subTest(mode=mode):
                self.assertEqual(run_tests.test_environment(source, mode), {"GOFLAGS": "", "TZ": "UTC"})
        self.assertEqual(run_tests.test_environment(source, "full"), {**optional, "GOFLAGS": "", "TZ": "UTC"})

    def test_socket_must_belong_to_this_run(self):
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind("")  # Linux assigns a unique abstract socket.
            listener.listen()
            address = listener.getsockname()
            run_tests.check_socket(address, os.getpid())
            with self.assertRaisesRegex(RuntimeError, "mysqld"):
                run_tests.check_socket(address, os.getpid() + 1)

    def test_failed_suite_still_verifies_and_reports_cleanup(self):
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline") as snapshot:
            with self.assertRaisesRegex(RuntimeError, "test failure"):
                with run_tests.database("full", {}, report):
                    raise RuntimeError("test failure")
            self.assertEqual(snapshot.call_count, 2)
            self.assertEqual(report["cleanup"], "pass")

    def test_database_mismatch_never_counts_as_success(self):
        report = {}
        with patch("os.getuid", return_value=1000), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))) as factory, \
                patch.object(run_tests, "snapshot", side_effect=["baseline", "unexpected"]):
            with self.assertRaisesRegex(RuntimeError, "清单不一致"):
                with run_tests.database("disk", {}, report):
                    pass
            factory.assert_called_once_with({}, True)
            self.assertNotEqual(report["cleanup"], "pass")

    def test_tmpfs_initialization_failures_allow_private_disk_fallback(self):
        instance = run_tests.MySQLProcess()
        with patch.object(instance, "run", side_effect=subprocess.TimeoutExpired(["mysqld"], 60)):
            self.assertFalse(run_tests.initialize_mysql(instance, [], {}, "tmpfs"))
        with patch.object(instance, "run", side_effect=OSError("fixture")):
            self.assertFalse(run_tests.initialize_mysql(instance, [], {}, "tmpfs"))
            with self.assertRaises(OSError):
                run_tests.initialize_mysql(instance, [], {}, "磁盘")

    def test_storage_prefers_executable_tmpfs_unless_disk_requested(self):
        with patch("os.access", return_value=True), patch("os.statvfs", return_value=SimpleNamespace(f_flag=0)), \
                patch("shutil.disk_usage", return_value=SimpleNamespace(free=2**31)), \
                patch("subprocess.check_output", side_effect=lambda cmd, **kwargs: "tmpfs" if cmd[-1]=="/dev/shm" else "ext4"):
            self.assertEqual(run_tests.storage_root(False), ("/dev/shm", "tmpfs"))
            self.assertEqual(run_tests.storage_root(True), ("/tmp", "磁盘"))

    def test_manifest_owns_route_billing_relay_and_shared_packages(self):
        cases = {
            "internal/relaygauge/codex_routes_store.go": "route",
            "internal/relaygauge/official_price_store.go": "billing",
            "internal/relaygauge/relay_sync_test.go": "relay",
            "internal/relaygauge/http.go": "relaygauge_core",
            "internal/openai/client.go": "openai",
            "internal/responses/proxy.go": "responses",
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                domain = test_manifest.classify_go_path(path)
                self.assertIsNotNone(domain)
                self.assertEqual(domain["name"], expected)

    def test_every_specialty_domain_has_one_name_and_a_regex(self):
        names = [domain["name"] for domain in test_manifest.TEST_DOMAINS]
        self.assertEqual(len(names), len(set(names)))
        for domain in test_manifest.TEST_DOMAINS:
            if domain["kind"] == "relaygauge" and domain["name"] != "relaygauge_core":
                self.assertTrue(domain["regex"])

    def test_unexpected_skips_fail_closed_but_declared_optional_skips_are_allowed(self):
        tests = {
            "relaygauge/internal/relaygauge/TestFetchOfficialPricesLive": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestUnexpectedSkip": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestPass": {"status": "pass"},
        }
        self.assertEqual(run_tests.unexpected_skips(tests),
                         ["relaygauge/internal/relaygauge/TestUnexpectedSkip"])

    def test_optional_skips_have_a_report_category(self):
        expected = {"benchmark", "external_service", "external_cli", "historical_binary"}
        self.assertTrue(test_manifest.OPTIONAL_TESTS)
        self.assertTrue(set(test_manifest.OPTIONAL_TESTS.values()) <= expected)
        self.assertEqual(set(test_manifest.OPTIONAL_TESTS), run_tests.OPTIONAL)

    def test_manifest_change_forces_full_regression(self):
        selected = self.select("scripts/test_manifest.py")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./..."})

    def test_framework_test_change_forces_full_regression(self):
        for path in test_manifest.FULL_RUNNER_PATHS:
            selected = self.select(path)
            self.assertTrue(selected["full"])
            self.assertTrue(selected["needs_mysql"])


class CoverageResult(unittest.TextTestResult):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.passed = []

    def addSuccess(self, test):
        self.passed.append(test.id().rsplit(".", 1)[-1])
        super().addSuccess(test)


if __name__ == "__main__":
    runner = unittest.TextTestRunner(verbosity=2, resultclass=CoverageResult)
    with redirect_stdout(sys.stderr):
        result = unittest.main(testRunner=runner, exit=False).result
    if result.skipped:
        sys.exit("编排器自测不允许跳过")
    if not result.wasSuccessful():
        sys.exit(1)
    json.dump(result.passed, sys.stdout)
