"""私有 MySQL 单用例诊断，不生成正式验收凭证。"""

from argparse import Namespace
from collections import Counter
from contextlib import contextmanager
from dataclasses import dataclass
import os
from pathlib import Path
import re
import signal
import statistics
import subprocess
import time

import db_traffic
import runner_evidence as evidence
from exec_test_mysql import child_scope
from test_manifest import OPTIONAL_TESTS, TRAFFIC_PACKAGE


DATABASE_PHASES = frozenset({'create_database', 'drop_database', 'drop_user'})


def parse(argv):
    parser = evidence.SafeParser(prog='./scripts/test.sh mysql-repeat', allow_abbrev=False)
    parser.add_argument('test', help='仅限 internal/relaygauge 顶层测试名')
    parser.add_argument('--count', type=int, default=1, help='次数 1–1000')
    parser.add_argument('--timeout', type=int, default=300, help='单轮秒数 1–3600')
    parser.add_argument('--batch-timeout', type=int, default=3600, help='整批秒数 1–21600')
    parser.add_argument('--statistics', action='store_true', help='普通测试失败且隔离完好时继续')
    parser.add_argument('--preflight', action='store_true')
    parser.add_argument('--report', type=Path, help='保存诊断 JSON 到新文件')
    parser.set_defaults(mode='mysql-repeat', parallel=1, shuffle=False, formal=False, dry_run=False,
                        parallel_verification=False, wait_seconds=None)
    args = parser.parse_args(argv)
    if (not re.fullmatch(r'Test[A-Z0-9_][A-Za-z0-9_]*', args.test) or args.test in OPTIONAL_TESTS
            or args.test == evidence.WORKSPACE):
        parser.error('只接受单个普通顶层测试的精确名称')
    if not (1 <= args.count <= 1000 and 1 <= args.timeout <= 3600 and 1 <= args.batch_timeout <= 21600):
        parser.error('次数或超时超出允许范围')
    if args.report and (os.path.lexists(args.report) or not args.report.parent.is_dir()):
        parser.error('报告路径应为已有目录下的新文件')
    return args


def plan(args):
    return dict(package=TRAFFIC_PACKAGE, test=args.test, planned=args.count, timeout=args.timeout,
                batch_timeout=args.batch_timeout, statistics=args.statistics, rounds=[],
                stop_reason='not_started', not_run=args.count)


class Deadline(RuntimeError):
    pass


@contextmanager
def limit(deadline):
    if deadline is None:
        yield
        return

    def expire(signum, frame):
        raise Deadline('隔离诊断达到时限')

    previous = signal.signal(signal.SIGALRM, expire)
    try:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise Deadline('隔离诊断达到时限')
        signal.setitimer(signal.ITIMER_REAL, remaining)
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, previous)


@dataclass(frozen=True, repr=False)
class DiagnosticRun:
    args: Namespace
    env: dict
    report: dict
    binary: Path
    deadline: float


def build(run):
    diagnostic = run.report['diagnostic']
    diagnostic['stop_reason'] = 'build_failed'
    name = diagnostic['test']
    with child_scope(diagnostic, independent=True), limit(run.deadline):
        db_traffic.compile_test(run.binary, run.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        listed = subprocess.check_output([run.binary, '-test.list', f'^{name}$'], cwd=TRAFFIC_PACKAGE,
                                         env=run.env, stderr=subprocess.DEVNULL, text=True)
    if listed.splitlines() != [name]:
        diagnostic['stop_reason'] = 'test_not_found'
        raise RuntimeError('未找到唯一的指定顶层测试')
    diagnostic['stop_reason'] = 'mysql_startup'


def assertion_sites():
    direct = r't\.(Fatal|Error)f?'
    helper = r'([a-zA-Z0-9_, ]+:?= )?[a-zA-Z_][a-zA-Z0-9_]*'
    try:
        matches = evidence.git('grep', '--no-color', '-n', '-o', '-E',
                               rf'^[[:blank:]]*({direct}|{helper})\(', '--',
                               ':(glob)internal/relaygauge/*_test.go')
    except Deadline:
        raise
    except RuntimeError:
        return set()
    return set(re.findall(r'^internal/relaygauge/([A-Za-z0-9_]+_test\.go:[1-9][0-9]*):', matches, re.MULTILINE))


def observe(events, event):
    output = event.get('Output', '').strip()
    test = event.get('Test')
    if test and event['Action'] == 'output':
        location = re.match(r'^    (\S+): ', event['Output'])
        if location and location[1] in events['sites']:
            events['candidates'].setdefault(test, location[1])
    if test and event['Action'] == 'fail' and test in events['candidates']:
        events.setdefault('assertion_site', events['candidates'][test])
    if 'waiting for traffic connections to close: context deadline exceeded' in output:
        events['summary'] = '等待流量连接退出超时'
    elif 'server mismatch:' in output:
        events['summary'] = '服务端流量精确对账不符'
    if not event.get('Test') and output == 'FAIL':
        events['package_failure'] = True
    if output.startswith(('panic:', 'fatal error:', 'SIGSEGV:')):
        events['crashed'] = True
    if not event.get('Test') and event['Action'] in ('pass', 'fail', 'skip'):
        events['terminals'] += 1


def verdict(events, report):
    name = evidence.GO_PREFIX + report['diagnostic']['test']
    tests = events['tests']
    if name not in events['go_started']:
        return 'fail', 'not_executed', '未观察到指定顶层测试启动'
    if (events['go_started'] != [name] or name not in tests or events['terminals'] != 1 or events.get('crashed')
            or any(test != name and not test.startswith(name + '/') for test in tests)):
        return 'fail', 'process_error', '进程异常或用例事件不完整'
    if any(test['status'] == 'skip' for test in tests.values()):
        if (events['go_exit'] or 'fail' in events['go_packages'].values()
                or any(test['status'] == 'fail' for test in tests.values())):
            return 'fail', 'failure_with_skip', '失败伴随跳过，停止诊断'
        return 'skip', 'skipped', '顶层或子用例跳过'
    counts = events['phase_counts']
    try:
        evidence.verify_database_phases(events)
        evidence.require(counts['create_database'] == counts['drop_database'] == counts['drop_user'], '清理次数不符')
    except evidence.Rejected:
        return 'fail', 'database_evidence', '建库、删库或账号清理记录缺失或不匹配'
    if (events['go_exit'] == 1 and events.get('package_failure')
            and events['go_packages'] == {evidence.GO_PREFIX.rstrip('/'): 'fail'} and tests[name]['status'] == 'fail'):
        return 'fail', 'test_failure', events.get('summary', '顶层测试失败，清理已核实')
    try:
        evidence.verify_go(events, {name}, report)
    except evidence.Rejected:
        return 'fail', 'process_error', '进程退出或测试事件异常'
    return 'pass', None, '顶层用例通过，清理已核实'


def sample(run, inventory, execute_go, timestamp):
    args = run.args
    diagnostic = run.report['diagnostic']
    run.env['RELAYGAUGE_TEST_TIMINGS'] = '1'
    command = ['go', 'tool', 'test2json', '-t', '-p', evidence.GO_PREFIX.rstrip('/'), run.binary,
               '-test.v=test2json', '-test.run', f'^{args.test}$', f'-test.timeout={args.timeout}s', '-test.parallel=1']
    with limit(run.deadline):
        sites = assertion_sites()
    for number in range(1, args.count + 1):
        started = time.monotonic()
        if started >= run.deadline:
            diagnostic['stop_reason'] = 'batch_timeout'
            raise Deadline('隔离诊断达到整批时限')
        cutoff = min(started + args.timeout, run.deadline)
        timeout = 'batch_timeout' if cutoff == run.deadline else 'round_timeout'
        entry = dict(number=number, started_at=timestamp(), status='fail', executed=False, completed=False,
                     inventory={}, phase_counts={}, phases={}, failure='process_error', summary='无法核实测试进程')
        diagnostic['rounds'].append(entry)
        events = dict(terminals=0, phase_counts=Counter(), sites=sites, candidates={})
        try:
            with child_scope(entry), limit(cutoff):
                execute_go(command, args, run.env, None, events, compiled_test=args.test)
            entry['status'], entry['failure'], entry['summary'] = verdict(events, run.report)
        except Deadline:
            entry.update(failure=timeout, summary='达到时限，停止诊断')
        except KeyboardInterrupt:
            entry.update(failure='interrupted', summary='测试中断')
            raise
        except (OSError, RuntimeError, subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError):
            entry.update(failure='process_error', summary='测试进程异常或事件解析失败')
        finally:
            name = evidence.GO_PREFIX + args.test
            if 'assertion_site' in events:
                entry['assertion_site'] = events['assertion_site']
            entry.update(executed=name in events.get('go_started', []), completed=name in events.get('tests', {}),
                         test_status=events.get('tests', {}).get(name, {}).get('status'),
                         go_exit=events.get('go_exit'), phases=events.get('phases', {}), phase_counts=events['phase_counts'])
            try:
                entry['inventory'] = inventory()
                if not all(entry['inventory'].values()):
                    entry.update(status='fail', failure='inventory_mismatch', summary='实例身份、库或账号清单变化')
            except (OSError, RuntimeError, subprocess.SubprocessError, ValueError):
                entry.update(status='fail', failure='inventory_error', summary='无法复核实例、库或账号')
            except KeyboardInterrupt:
                entry.update(status='fail', failure='interrupted', summary='清理复核中断')
                raise
            finally:
                entry.update(finished_at=timestamp(), seconds=round(time.monotonic() - started, 3))
            if time.monotonic() >= cutoff and entry['failure'] in (None, 'test_failure'):
                entry.update(status='fail', failure=timeout, summary='达到时限，停止诊断')
        if entry['failure'] and not (args.statistics and entry['failure'] == 'test_failure'):
            diagnostic['stop_reason'] = entry['failure']
            break
    else:
        diagnostic['stop_reason'] = 'completed'
    if any(entry['status'] != 'pass' for entry in diagnostic['rounds']):
        raise RuntimeError('隔离诊断未通过')


def summarize(report):
    batch = report['diagnostic']
    rounds = batch['rounds']
    if report['status'] == 'interrupted':
        batch['stop_reason'] = 'interrupted'
    elif report['preflight_only'] and report['status'] == 'preflight_only':
        batch['stop_reason'] = 'preflight_only'
    elif batch['stop_reason'] == 'not_started':
        batch['stop_reason'] = 'preflight_failed'
    elif batch['stop_reason'] == 'completed' and report['cleanup'] != 'pass':
        batch['stop_reason'] = 'cleanup_error'
    batch.setdefault('instance_removed', False)
    executed = [entry for entry in rounds if entry['executed']]
    durations = [entry['seconds'] for entry in executed]
    failed = sum(entry['status'] == 'fail' for entry in executed)
    first = None
    streak = longest = 0
    for entry in rounds:
        if entry['status'] == 'fail':
            first = first or entry['number']
            streak += 1
            longest = max(longest, streak)
        else:
            streak = 0
    batch.update(attempted=len(rounds), executed=len(executed), completed=sum(entry['completed'] for entry in executed),
                 passed=sum(entry['status'] == 'pass' for entry in executed), failed=failed,
                 skipped=sum(entry['status'] == 'skip' for entry in executed), not_run=batch['planned'] - len(executed),
                 failure_rate=failed / len(executed) if executed else None, first_failure=first,
                 longest_failure_streak=longest, median_seconds=statistics.median(durations) if durations else None,
                 max_seconds=max(durations, default=None))
    print(f"隔离诊断：计划 {batch['planned']}，通过 {batch['passed']}，失败 {failed}，跳过 {batch['skipped']}，"
          f"未执行 {batch['not_run']}，停止原因 {batch['stop_reason']}")
    for entry in rounds:
        if entry['failure']:
            site = f"，断言位置 {entry['assertion_site']}" if 'assertion_site' in entry else ''
            print(f"第 {entry['number']} 轮：{entry['failure']}，{entry['summary']}{site}")
