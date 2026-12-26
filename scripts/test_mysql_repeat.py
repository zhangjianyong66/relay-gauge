"""从统一入口验证隔离诊断，不启动真实数据库。"""

import json
from pathlib import Path
import subprocess
import sys
import time

from test_manifest import OPTIONAL_TESTS


def synthetic_storage(scripts):
    with (scripts / 'exec_test_mysql.py').open('a') as stream:
        stream.write('\nimport tempfile\ndef storage_candidates():\n    yield tempfile.gettempdir()\n')


class RepeatScenarios:
    def repeat_tools(self, *scenarios):
        self.mysql_tools()
        (self.repo / 'internal/relaygauge').mkdir(parents=True)
        program = self.tools / 'go'
        program.write_text(f'#!{sys.executable}\n' + '''
import os, sys
from pathlib import Path
args = sys.argv[1:]
if args == ['version']:
    print('go version go1.25.7 linux/amd64')
elif args[:3] == ['test', '-c', '-o'] and args[4:] == ['./internal/relaygauge']:
    Path(__file__).with_name('compiled').touch(exist_ok=False)
    if Path(__file__).with_name('slow_build').exists():
        import subprocess
        child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(4)'])
        Path(__file__).with_name('compiler').write_text(str(child.pid))
        child.wait()
    Path(args[3]).symlink_to(Path(__file__).with_name('binary'))
elif args[:2] == ['tool', 'test2json']:
    os.execv(args[5], args[5:])
else:
    sys.exit(1)
''')
        self.env['FIXTURE'] = str(self.tools)
        (self.tools / 'scenarios').write_text(json.dumps(scenarios))
        self.python_tool('mysqld', '''
import signal, socket
if '--version' in sys.argv:
    print('mysqld  Ver 8.4.0')
    sys.exit()
if '--initialize-insecure' in sys.argv:
    sys.exit()
root.joinpath('instance').write_text(os.environ['TMPDIR'])
if (root/'slow_start').exists():
    import time
    time.sleep(4)
server = socket.socket(socket.AF_UNIX)
server.bind(os.environ['PELICAN_TEST_MYSQL_SOCKET'])
server.listen()
while True:
    server.accept()[0].close()
''')
        self.python_tool('mysql', '''
import socket
if '--version' in sys.argv:
    print('mysql  Ver 8.4.0')
    sys.exit()
query = sys.stdin.read()
if '@@hostname' in query:
    if (root/'offline').exists():
        print('private-marker', file=sys.stderr)
        sys.exit(1)
    print(socket.gethostname(), os.environ['PELICAN_TEST_MYSQL_SOCKET'], 'fixture',
          'relaygauge_test_admin@localhost', os.environ['TMPDIR']+'/data', 1, sep='\\t')
elif 'SHOW DATABASES' in query:
    print('mysql')
    if (root/'database').exists():
        print('pelican_test_0000000000000000')
elif 'mysql.user' in query:
    print('admin')
    if (root/'late').exists():
        (root/'account').touch()
        (root/'late').unlink()
        sys.exit()
    if (root/'account').exists():
        print('fixture')
''')
        self.python_tool('binary', '''
import json
name = 'TestFixtureMySQL'
pattern = '^' + name + '$'
if sys.argv[1] == '-test.list':
    if sys.argv[2] == pattern:
        print(name)
    sys.exit()
assert sys.argv[sys.argv.index('-test.run') + 1] == pattern
assert os.environ['RELAYGAUGE_TEST_TIMINGS'] == '1'
assert os.environ['TMPDIR'] == root.joinpath('instance').read_text()
events = root / 'runs'
with events.open('a') as stream:
    print(os.getpid(), file=stream)
scenario = json.loads((root/'scenarios').read_text())[len(events.read_text().splitlines()) - 1]
def emit(action, test=name, output=''):
    print(json.dumps(dict(Package='relaygauge/internal/relaygauge', Action=action, Test=test, Output=output)), flush=True)
if scenario == 'empty':
    emit('pass', '')
    sys.exit()
emit('run')
emit('output', output='private-marker')
if scenario == 'stall':
    import time
    (root/'stalled').touch()
    time.sleep(4)
if scenario == 'skip':
    emit('skip')
    emit('pass', '')
    sys.exit()
emit('run', name+'/child')
if scenario in ('assertions', 'child_failure'):
    emit('output', name+'/child', '    fixture_test.go:3: private-marker')
child_status = 'skip' if scenario in ('child_skip', 'mixed') else 'pass'
emit('fail' if scenario == 'child_failure' else child_status, name+'/child')
if scenario in ('mixed', 'child_failure'):
    scenario = 'fail'
for phase in ('create_database', 'drop_database', 'drop_user'):
    if scenario != phase:
        emit('output', output='test_phase '+phase+' 2500')
if scenario in ('database', 'account', 'offline'):
    (root/scenario).touch()
    scenario = 'fail'
if scenario == 'late':
    (root/'late').touch()
if scenario in ('assertions', 'unknown'):
    emit('output', output='    private_marker_test.go:2: private-marker')
    emit('output', output='    /private-marker/fixture_test.go:3: private-marker')
    emit('output', output='    fixture_test.go:1: private-marker')
    emit('output', output='fixture_test.go:3')
    emit('output', output='        fixture_test.go:3: private-marker')
    if scenario == 'assertions':
        emit('output', output='    fixture_test.go:2: private-marker')
        emit('output', output='    fixture_test.go:3: private-marker')
    scenario = 'fail'
if scenario == 'helper':
    emit('output', output='    fixture_test.go:4: private-marker')
    scenario = 'fail'
if scenario == 'mismatch':
    emit('output', output='fixture_test.go:99: server mismatch: private-marker')
    scenario = 'fail'
if scenario == 'waiting':
    emit('output', output='fixture_test.go:40: waiting for traffic connections to close: context deadline exceeded')
    scenario = 'fail'
if scenario == 'crash':
    emit('fail')
    emit('fail', '')
    sys.exit(1)
if scenario == 'late_stall':
    import time
    emit('pass')
    time.sleep(4)
if scenario == 'detached':
    import subprocess
    orphan = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(6)'], start_new_session=True,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    (root/'detached').write_text(str(orphan.pid))
if scenario not in ('pass', 'fail'):
    scenario = 'pass'
emit(scenario)
emit('output', '', scenario.upper())
emit(scenario, '')
sys.exit(int(scenario == 'fail'))
''')
        self.commit()

    def python_tool(self, name, body):
        path = self.tools / name
        path.write_text(f'#!{sys.executable}\nimport os, sys\nfrom pathlib import Path\n'
                        'root = Path(os.environ["FIXTURE"])\n' + body)
        path.chmod(0o700)

    def test_mysql_repeat_keeps_separate_process_and_cleanup_evidence(self):
        self.repeat_tools('pass', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2')
        self.assertEqual(result.returncode, 0, result.stdout)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['worktree'], 'clean')
        self.assertEqual(report['cleanup'], 'pass')
        self.assertEqual(report['coordination'], {'status': 'not_required', 'parallel_verification': False})
        self.assertFalse(report['formal'])
        self.assertFalse(report['evidence']['valid'])
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertEqual(len(set((self.tools / 'runs').read_text().splitlines())), 2)
        batch = report['diagnostic']
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'skipped', 'not_run')],
                         [2, 2, 2, 0, 0, 0])
        self.assertEqual([entry['number'] for entry in batch['rounds']], [1, 2])
        for entry in batch['rounds']:
            self.assertEqual(entry['status'], 'pass')
            self.assertEqual(entry['inventory'], {'identity': True, 'databases': True, 'accounts': True})
            self.assertEqual(entry['phase_counts'], {'create_database': 1, 'drop_database': 1, 'drop_user': 1})
            self.assertGreaterEqual(entry['seconds'], 0)
            self.assertLessEqual(entry['started_at'], entry['finished_at'])
        self.verify(report, 'HEAD', code=1)
        promoted = dict(report, formal=True, evidence={'valid': True, 'reasons': []})
        self.assertIn('不是正式验收', self.verify(promoted, 'HEAD', code=1))

    def test_mysql_repeat_statistics_stops_on_missing_or_unsafe_evidence(self):
        self.repeat_tools()
        for scenario, reason in [('empty', 'not_executed'), ('skip', 'skipped'), ('child_skip', 'skipped'),
                                 ('create_database', 'database_evidence'), ('drop_user', 'database_evidence'),
                                 ('drop_database', 'database_evidence'), ('crash', 'process_error'),
                                 ('database', 'inventory_mismatch'), ('account', 'inventory_mismatch')]:
            with self.subTest(scenario=scenario):
                for marker in ('compiled', 'database', 'account', 'runs'):
                    (self.tools / marker).unlink(missing_ok=True)
                (self.tools / 'scenarios').write_text(json.dumps([scenario, 'pass']))
                result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
                self.assertEqual(result.returncode, 1)
                batch = report['diagnostic']
                self.assertEqual(batch['stop_reason'], reason)
                self.assertEqual(len(batch['rounds']), 1)
                self.assertEqual(batch['rounds'][0]['failure'], reason)
                self.assertEqual(batch['passed'], 0)
                self.assertEqual(batch['skipped'], int(reason == 'skipped'))
                self.assertEqual(batch['not_run'], 2 if scenario == 'empty' else 1)
                if scenario == 'empty':
                    self.assertIsNone(batch['failure_rate'])
                if scenario in ('database', 'account'):
                    self.assertFalse(batch['rounds'][0]['inventory'][scenario+'s'])
                    self.assertNotEqual(report['mysql_inventory'], 'pass')
                self.assertFalse(Path((self.tools / 'instance').read_text()).exists())

    def test_mysql_repeat_failure_with_skip_counts_failure_and_stops(self):
        self.repeat_tools('mixed', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'failure_with_skip')
        self.assertEqual([batch[key] for key in ('failed', 'skipped', 'first_failure', 'failure_rate', 'not_run')],
                         [1, 0, 1, 1, 1])
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_early_stop_excludes_unattempted_rounds(self):
        self.repeat_tools('pass', 'fail', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '3')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'test_failure')
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'not_run')],
                         [2, 2, 1, 1, 1])
        self.assertEqual(batch['failure_rate'], 0.5)
        self.assertEqual(batch['first_failure'], 2)
        self.assertEqual(batch['longest_failure_streak'], 1)
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_detached_descendant_stops_statistics(self):
        self.repeat_tools('detached', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2', '--statistics')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'process_error')
        self.assertEqual((batch['completed'], batch['failed'], batch['not_run']), (1, 1, 1))
        self.assertEqual(batch['rounds'][0]['process_cleanup'], 'pass')
        self.assertFalse(Path('/proc', (self.tools / 'detached').read_text()).exists())
        self.assertEqual(report['cleanup'], 'pass')
        self.assertTrue(batch['instance_removed'])

    def test_mysql_repeat_timeout_keeps_observed_terminal_and_timings(self):
        self.repeat_tools('late_stall', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '2', '--timeout', '1')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'round_timeout')
        self.assertEqual((batch['completed'], batch['failed'], batch['not_run']), (1, 1, 1))
        entry, = batch['rounds']
        self.assertEqual((entry['test_status'], entry['status']), ('pass', 'fail'))
        self.assertLess(entry['go_exit'], 0)
        self.assertEqual(entry['phase_counts'], {'create_database': 1, 'drop_database': 1, 'drop_user': 1})
        self.assertEqual(entry['phases'], {'create_database': 0.0025, 'drop_database': 0.0025, 'drop_user': 0.0025})
        self.assertEqual((entry['process_cleanup'], report['cleanup'], batch['instance_removed']), ('pass', 'pass', True))

    def test_mysql_repeat_deadlines_stop_and_reap(self):
        self.repeat_tools('pass', 'stall', 'pass')
        for option, seconds, reason in [('--timeout', '1', 'round_timeout'), ('--batch-timeout', '3', 'batch_timeout')]:
            with self.subTest(reason=reason):
                for marker in ('compiled', 'runs'):
                    (self.tools / marker).unlink(missing_ok=True)
                result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '3',
                                               option, seconds)
                self.assertEqual(result.returncode, 1)
                self.check_stopped(report, reason)

    def check_stopped(self, report, reason):
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], reason)
        self.assertEqual([entry['status'] for entry in batch['rounds']], ['pass', 'fail'])
        self.assertEqual(batch['rounds'][-1]['failure'], reason)
        self.assertEqual([batch[key] for key in ('executed', 'completed', 'passed', 'failed', 'not_run')],
                         [2, 1, 1, 1, 1])
        self.assertEqual(report['cleanup'], 'pass')
        self.assertTrue(batch['instance_removed'])
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        for pid in (self.tools / 'runs').read_text().splitlines():
            self.assertFalse(Path('/proc', pid).exists())

    def test_mysql_repeat_interrupt_keeps_completed_samples(self):
        self.repeat_tools('pass', 'stall', 'pass')
        path = self.tools / 'report.json'
        command = ['./scripts/test.sh', 'mysql-repeat', 'TestFixtureMySQL', '--count', '3', '--report', path]
        with subprocess.Popen(command, cwd=self.repo, env=self.env, stdout=subprocess.DEVNULL,
                              stderr=subprocess.DEVNULL) as runner:
            deadline = time.monotonic() + 10
            while not (self.tools / 'stalled').exists() and runner.poll() is None and time.monotonic() < deadline:
                time.sleep(0.02)
            runner.terminate()
            self.assertEqual(runner.wait(timeout=8), 130)
        report = json.loads(path.read_text())
        self.assertEqual(report['status'], 'interrupted')
        self.check_stopped(report, 'interrupted')

    def test_mysql_repeat_startup_counts_against_batch_budget(self):
        self.repeat_tools('pass')
        (self.tools / 'slow_start').touch()
        started = time.monotonic()
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '1')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertEqual(report['diagnostic']['not_run'], 1)
        self.assertFalse((self.tools / 'runs').exists())
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertLess(time.monotonic() - started, 4)

    def test_mysql_repeat_batch_deadline_during_guard_handoff(self):
        self.repeat_tools('pass')
        guard = self.repo / 'scripts/exec_test_mysql.py'
        guard.write_text(guard.read_text().replace('            os.write(1, f"{server.pid}', '''
            if '--initialize-insecure' not in sys.argv:
                Path(os.environ['FIXTURE'], 'handoff').write_text(str(server.pid))
                time.sleep(1.3)
            os.write(1, f"{server.pid}'''))
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '1')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertFalse(Path('/proc', (self.tools / 'handoff').read_text()).exists())
        self.assertFalse(Path((self.tools / 'instance').read_text()).exists())
        self.assertTrue(report['diagnostic']['instance_removed'])
        self.assertEqual(report['cleanup'], 'pass')
        self.assertFalse((self.tools / 'runs').exists())

    def test_mysql_repeat_build_timeout_reaps_compiler_before_startup(self):
        self.repeat_tools('pass')
        (self.tools / 'slow_build').touch()
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--batch-timeout', '1')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['diagnostic']['stop_reason'], 'batch_timeout')
        self.assertEqual(report['cleanup'], 'not_started')
        pid = (self.tools / 'compiler').read_text()
        self.assertFalse(Path('/proc', pid).exists())

    def test_mysql_repeat_stops_on_lost_identity_without_raw_output(self):
        self.repeat_tools('offline', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['diagnostic']['stop_reason'], 'inventory_error')
        self.assertEqual(report['diagnostic']['not_run'], 1)
        self.assertNotEqual(report['cleanup'], 'pass')
        self.assertTrue(report['diagnostic']['instance_removed'])

    def test_mysql_repeat_redacts_traffic_checks(self):
        self.repeat_tools('waiting', 'mismatch')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--statistics', '--count', '2')
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual([entry['summary'] for entry in report['diagnostic']['rounds']],
                         ['等待流量连接退出超时', '服务端流量精确对账不符'])

    def test_mysql_repeat_late_cleanup_failure_invalidates_last_pass(self):
        self.repeat_tools('late')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL')
        self.assertEqual(result.returncode, 1)
        self.assertEqual(report['status'], 'fail')
        self.assertNotEqual(report['cleanup'], 'pass')
        batch = report['diagnostic']
        self.assertEqual(batch['stop_reason'], 'cleanup_error')
        self.assertEqual(batch['passed'], 1)
        self.assertEqual(batch['timeout'], 300)
        self.assertEqual(batch['batch_timeout'], 3600)
        self.assertTrue(batch['instance_removed'])

    def test_mysql_repeat_reports_only_verified_failure_sites(self):
        self.repeat_tools('assertions', 'unknown', 'child_failure', 'helper', 'pass')
        (self.repo / 'internal/relaygauge/fixture_test.go').write_text(
            't.Log("private-marker")\nt.Errorf("private-marker")\nt.Fatal("private-marker")\ncheckFixture(t)\n')
        self.commit()
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '5', '--statistics')
        self.assertEqual(result.returncode, 1)
        batch = report['diagnostic']
        self.assertEqual(batch['first_failure'], 1)
        self.assertEqual([entry.get('assertion_site') for entry in batch['rounds']],
                         ['fixture_test.go:2', None, 'fixture_test.go:3', 'fixture_test.go:4', None])
        self.assertEqual(result.stdout.count('fixture_test.go:2'), 1)
        self.assertEqual(result.stdout.count('fixture_test.go:3'), 1)
        for forbidden in ('private-marker', 'private_marker', 'fixture_test.go:1'):
            self.assertNotIn(forbidden, result.stdout + json.dumps(report))

    def test_mysql_repeat_statistics_never_overwrites_failure(self):
        self.repeat_tools('fail', 'fail', 'pass', 'fail', 'pass')
        result, report = self.reported('mysql-repeat', 'TestFixtureMySQL', '--count', '5', '--statistics')
        self.assertEqual(result.returncode, 1)
        self.assertNotIn('private-marker', result.stdout + json.dumps(report))
        self.assertEqual(report['status'], 'fail')
        batch = report['diagnostic']
        self.assertEqual([entry['status'] for entry in batch['rounds']], ['fail', 'fail', 'pass', 'fail', 'pass'])
        self.assertEqual(batch['stop_reason'], 'completed')
        self.assertEqual(batch['failure_rate'], 0.6)
        self.assertEqual(batch['first_failure'], 1)
        self.assertEqual(batch['longest_failure_streak'], 2)
        self.assertEqual(batch['passed'], 2)
        self.assertEqual(batch['failed'], 3)
        self.assertLessEqual(batch['median_seconds'], batch['max_seconds'])
        self.assertEqual(report['cleanup'], 'pass')

    def test_mysql_repeat_rejects_missing_test_before_database(self):
        self.repeat_tools()
        result, report = self.reported('mysql-repeat', 'TestMissing', '--count', '3')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(report['diagnostic']['stop_reason'], 'test_not_found')
        self.assertEqual(report['diagnostic']['not_run'], 3)
        self.assertEqual(report['cleanup'], 'not_started')
        self.assertFalse((self.repo / '.git/started').exists())

    def test_mysql_repeat_preflight_limits_scope_and_arguments(self):
        self.mysql_tools()
        command = ('mysql-repeat', 'TestFixtureMySQL')
        for flags in ((), ('--count', '1000', '--timeout', '3600', '--batch-timeout', '21600', '--statistics')):
            result, report = self.reported(*command, '--preflight', *flags)
            self.assertEqual(result.returncode, 0, result.stdout)
            self.assertEqual(report['status'], 'preflight_only')
            self.assertEqual(set(report['preflight']), {'python', 'git', 'go', 'mysql', 'mysqld',
                                                        'mysql_storage', 'mysql_identity'})
            self.assertEqual(report['diagnostic']['test'], command[1])
            self.assertFalse(report['evidence']['valid'])
        for name in ('Test.*', 'TestFoo/sub', 'other/TestFoo', 'BenchmarkFoo', 'TestLocalWorkspaceMySQL',
                     *OPTIONAL_TESTS):
            self.assertEqual(self.command('mysql-repeat', name, '--preflight').returncode, 2)
        for flags in (('--count', '0'), ('--count', '1001'), ('--timeout', '0'), ('--timeout', '3601'),
                      ('--batch-timeout', '21601'), ('--batch-timeout', '-1'), ('--formal',),
                      ('--wait-seconds', '1'), ('--parallel-verification',),
                      ('--parallel', '2'), ('-test.run=TestOther',), ('TestOther',)):
            self.assertEqual(self.command(*command, *flags).returncode, 2)
        self.assertFalse((self.repo / '.git/started').exists())
