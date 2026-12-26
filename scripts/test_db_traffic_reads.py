"""独立读取专项的入口和报告契约。"""

from contextlib import redirect_stderr
from io import StringIO
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import run_tests


class ReadTrafficTests(unittest.TestCase):
    def test_reads_cannot_replace_paired_traffic(self):
        self.assertTrue(run_tests.parse_args(['db-traffic', '--reads', '--preflight']).reads)
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        path = str(Path(root.name) / 'reads.json')
        for extra in ([], ['--smoke']):
            self.assertTrue(run_tests.parse_args(['db-traffic', '--reads', '--report', path, *extra]).reads)
        for invalid in (['full'], ['db-traffic', '--formal'], ['db-traffic', '--baseline', 'HEAD'],
                        ['db-traffic', '--checkpoint', 'checkpoint'], ['db-traffic', '--smoke', '--mixed-only']):
            with self.subTest(invalid=invalid), redirect_stderr(StringIO()), self.assertRaises(SystemExit):
                run_tests.parse_args([*invalid, '--reads', '--report', path])

    def test_reads_budgets_use_entire_wave_and_nearest_rank(self):
        import db_traffic_reads as reads
        waves = [dict(NS=[100_000_000] * 5, Counts=dict(SQL=5, Sent=5000, Received=145000)) for _ in range(4)]
        waves[-1]['NS'][-1] = 500_000_000
        row = reads.summarize('history', 16000, 5, 'cold', waves)
        self.assertEqual((row['p95_ns'], row['max_wave_bytes'], row['failures']), (100_000_000, 150000, []))
        waves[-1]['NS'][0] = 200_000_001
        waves[0]['Counts']['Sent'] += 1
        self.assertEqual(reads.summarize('history', 16000, 5, 'hot', waves)['failures'], ['bytes', 'p95'])
        self.assertEqual(reads.summarize('progress', 16000, 5, 'hot', waves)['failures'], ['bytes'])
        self.assertEqual(reads.summarize('all', 16000, 5, 'cold', waves)['failures'], [])
        waves[-1]['NS'][-1] = 100_000_000
        waves[0]['NS'][0] = 350_000_001
        self.assertEqual(reads.summarize('ranking', 16000, 5, 'cold', waves)['failures'], ['first'])

    def test_reads_scale_and_coverage_are_not_averaged(self):
        import db_traffic_reads as reads
        self.assertEqual(list(reads.sizes(False)), [16000, 100000, 1000000])
        self.assertEqual(list(reads.levels(False)), [1, 5, 10, 50])
        self.assertEqual(reads.scale_failure('history', 100, 120), False)
        self.assertEqual(reads.scale_failure('history', 100, 121), True)
        self.assertTrue(reads.scale_failure('channels', 0, 1))
        self.assertFalse(reads.scale_failure('all', 100, 121))

    def test_reads_verify_complete_raw_evidence(self):
        import db_traffic_reads as reads
        import db_traffic
        import check_db_traffic
        from check_mysql_faults import REQUIRED_SELF_TESTS
        from test_manifest import TRAFFIC_CALIBRATIONS, TRAFFIC_GO_PACKAGE
        from unittest.mock import patch
        waves = []
        for scene in ('overview', 'trend', 'ranking', 'today', 'history', 'page200', 'channels', 'scopes', 'detail',
                      'groups', 'works', 'unchanged', 'progress', 'all'):
            for users in (1, 5):
                for phase in ('cold', 'hot'):
                    before = dict(Questions=1, Sent=1, Received=1, Connections=2, Flush=0, Uptime=1)
                    counts = dict.fromkeys(db_traffic.COUNTS, 0)
                    hot = phase == 'hot' and scene == 'history'
                    if not hot:
                        counts.update(SQL=1, Sent=100, Received=400, Turns=1)
                    after = before if hot else dict(before, Questions=2, Received=101, Sent=401)
                    rows = None if hot else [dict(counts, Pool='ranking' if scene == 'ranking' else 'main',
                                                 Business='unknown', Kind='read')]
                    waves.append(dict(History=200, Works=40, Users=users, Pair=1, Scene=scene, Phase=phase,
                                      Before=before, After=after, Counts=counts, Rows=rows, NS=[1] * users,
                                      Parts=['unchanged', 'config', 'filter', 'summary'] if scene == 'groups' else [scene],
                                      Matched=users, HTTPFailures=0, UnauthorizedDenied=True))
        runs = []
        for name in (*TRAFFIC_CALIBRATIONS, 'TestDBTrafficReadsMySQL'):
            test = TRAFFIC_GO_PACKAGE + '/' + name
            runs.append(dict(build='B', test=name, go_exit=0, go_started=[test], go_parallel=8,
                             go_packages={TRAFFIC_GO_PACKAGE: 'pass'}, tests={test: dict(status='pass')},
                             phases=dict(create_database=1, drop_database=1, drop_user=1),
                             stages=[dict(name='go_tests', status='pass')]))
        runs[-1]['reads'] = dict(history=200, sha256=db_traffic.checksum(waves))
        passed = sorted(REQUIRED_SELF_TESTS | check_db_traffic.REQUIRED_TRAFFIC_TESTS | set(
            unittest.TestLoader().getTestCaseNames(ReadTrafficTests)))
        stages = [dict(name=name, status='pass') for name in ('orchestrator', 'orchestrator_tests', 'db_traffic',
                                                              'mysql_lifecycle', 'mysql_startup', 'mysql_cleanup')]
        traffic = dict(smoke=True, dirty=True, commit='b'*40, runner='c'*64, fixture='d'*64, build='e'*64,
                       parameters=reads.parameters(True, 8), waves=waves, **reads.evaluate(waves, True))
        report = dict(mode='db-traffic', baseline=None, commit=traffic['commit'], status='pass', cleanup='pass',
                      mysql_storage='tmpfs', mysql_identity='pass', mysql_inventory='pass', parallel=8,
                      orchestrator_passed=passed, orchestrator_count=len(passed), stages=stages, traffic=traffic, go_runs=runs)
        reads.verify_report(report, True)
        for extra in (dict(windows=[]), dict(page_clients={}), dict(mixed_only=True)):
            with patch.dict(traffic, extra), self.assertRaises(ValueError):
                reads.verify_report(report, True)
        self.assertEqual(traffic['verdict'], '不可判定')
        self.assertEqual(len(traffic['results']), 56)
        self.assertEqual(sum(row['zero_db_waves'] for row in traffic['results']), 2)
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / 'report.json'
            path.write_text(json.dumps(report))
            command = [sys.executable, '-I', '-B', check_db_traffic.__file__, '--reads', '--smoke', str(path)]
            summary = path.with_suffix('.md')
            checked = subprocess.run([*command, '--markdown', summary], capture_output=True, text=True)
            self.assertEqual(checked.returncode, 0, checked.stderr)
            self.assertIn('不可判定', summary.read_text())
            self.assertNotEqual(subprocess.run([*command, '--markdown', summary], capture_output=True).returncode, 0)
            self.assertNotEqual(subprocess.run([arg for arg in command if arg != '--reads'], capture_output=True).returncode, 0)
        with self.assertRaises(ValueError):
            reads.verify_report(report, False)
        for target, changes in ((traffic, dict(waves=waves[:-1])), (report, dict(cleanup='fail')),
                                (report, dict(go_runs=runs[1:])), (traffic, dict(verdict='达标')),
                                (runs[-1], dict(go_exit=1)), (traffic['results'][0], dict(p95_ns=10))):
            with patch.dict(target, changes), self.assertRaises(ValueError):
                reads.verify_report(report, True)
        for changes in (dict(Matched=True), dict(UnauthorizedDenied=False), dict(History=1000000),
                        dict(Parts=[]), dict(NS=[0]), dict(After=waves[0]['Before']), dict(Rows=[]), dict(HTTPFailures=1)):
            with patch.dict(waves[0], changes), patch.dict(runs[-1]['reads'], sha256=db_traffic.checksum(waves)), self.assertRaises(ValueError):
                reads.verify_report(report, True)

        for wave in waves:
            if wave['Scene'] == 'groups':
                with patch.dict(wave, Parts=['summary']), self.assertRaises(ValueError):
                    reads.evaluate(waves, True)
            if wave['Scene'] == 'scopes' and wave['Phase'] == 'hot':
                with patch.dict(wave, Counts=dict.fromkeys(db_traffic.COUNTS, 0), Rows=None, After=wave['Before']):
                    self.assertIn('pool', [e['issue'] for e in reads.evaluate(waves, True)['errors']])

        # Expand the small synthetic waveform, not the MySQL fixture. Only one
        # size/concurrency/phase exceeds scale; no other row can offset it.
        full = []
        for slot in reads.plan(False):
            users = slot['Users']
            source = next(w for w in waves if w['Scene'] == slot['Scene'] and w['Phase'] == slot['Phase'])
            wave = dict(source, **slot, NS=[1] * users, Matched=users)
            if (slot['Scene'], slot['History'], users, slot['Phase']) == ('history', 1000000, 10, 'cold'):
                wave.update(Rows=[dict(source['Rows'][0], Received=501)], Counts=dict(source['Counts'], Received=501),
                            After=dict(source['After'], Sent=502))
            full.append(wave)
        result = reads.evaluate(full, False)
        self.assertEqual(result['verdict'], '读取专项未达标')
        self.assertEqual(len(result['results']), 336)
        self.assertEqual([row['failures'] for row in result['results'] if row['failures']], [['scale']])
        self.assertTrue(all(row['p95_samples'] >= 20 for row in result['results']))
        self.assertEqual(next(r for r in result['results'] if r['scene'] == 'ranking')['p95_samples'], 30)
        self.assertEqual(result['results'][2]['max_wave_reads'], 1)
        self.assertFalse(result['results'][2]['above_single_reads'])
        full_report = dict(report, go_runs=runs[:-1], traffic=dict(traffic, dirty=False, smoke=False,
                           parameters=reads.parameters(False, 8), waves=full, **result))
        for size in reads.sizes(False):
            batch = [wave for wave in full if wave['History'] == size]
            record = dict(history=size, sha256=db_traffic.checksum(batch))
            full_report['go_runs'].append(dict(runs[-1], reads=record))
        reads.verify_report(full_report, False)
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / 'full.json'
            path.write_text(json.dumps(full_report))
            command = [sys.executable, '-I', '-B', check_db_traffic.__file__, '--reads', str(path)]
            summary = path.with_suffix('.md')
            checked = subprocess.run([*command, '--markdown', summary], capture_output=True, text=True)
            self.assertEqual(checked.returncode, 1)
            self.assertIn('读取专项未达标', summary.read_text())
            self.assertIn('scale', summary.read_text())
