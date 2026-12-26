"""独占测试实例中的双版本配对回放。"""

from collections import Counter, defaultdict
import hashlib
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
from typing import NamedTuple

from test_manifest import TRAFFIC_CALIBRATIONS, TRAFFIC_PACKAGE, TRAFFIC_WINDOW


SCENARIOS = ('idle', 'workspace', 'relay', 'mixed')
WRITES = ('StartWrite', 'RouteWrite', 'FinishWrite')
OPERATIONS = ('Workspace', 'Subscriptions', 'Relay', *WRITES)


class Workload(NamedTuple):
    relay: int
    reads: int
    subscriptions: int
    due: int
    watch_ms: int


def schedule(smoke):
    for scenario in SCENARIOS:
        count = (1 if smoke else 5) * (2 if scenario == 'mixed' else 1)
        for pair in range(1, count + 1):
            order = 'AB' if pair % 2 else 'BA'
            for arm in order:
                yield scenario, pair, arm


def change(baseline, candidate):
    return {'reduction': 1 - candidate / baseline} if baseline else {'added': candidate}


def gaps(before, after, measured):
    expected = dict(Questions=measured['SQL'] + measured['Quit'], Received=measured['Sent'],
                    Sent=measured['Received'], Connections=measured['Connect'], Flush=0)
    missing = [name for name, count in expected.items() if after[name] - before[name] != count]
    if after['Uptime'] < before['Uptime']:
        missing.append('Uptime')
    return missing


def compile_test(path, env, source='.', **options):
    subprocess.run(['go', 'test', '-c', '-o', path, TRAFFIC_PACKAGE], cwd=source, env=env, check=True, **options)


def build(root, env, baseline):
    def compile_arm(source, arm):
        path = root / arm
        compile_test(path, env, source)
        return path

    current = compile_arm('.', 'B')
    if not baseline:
        return {'A': current, 'B': current}
    commit = subprocess.check_output(['git', 'rev-parse', '--verify', '--end-of-options', baseline + '^{commit}'],
                                     text=True).strip()
    source = root / 'source'
    archive = root / 'baseline.tar'
    if not hasattr(tarfile, 'data_filter'):
        raise RuntimeError('跨版本对照需要带安全解包过滤器的 Python，请更新 Python 补丁版本')
    subprocess.run(['git', 'archive', '--format=tar', '-o', archive, commit], check=True)
    with tarfile.open(archive) as files:
        files.extractall(source, filter='data')
    return {'A': compile_arm(source, 'A'), 'B': current}


def capture(invoke, binary, env, scenario, pair, arm, smoke):
    output = invoke(binary, dict(env, RELAYGAUGE_TEST_TRAFFIC=scenario,
                                 RELAYGAUGE_TEST_TRAFFIC_SMOKE=str(int(smoke))), TRAFFIC_WINDOW)
    payload, = [line.split('DB_TRAFFIC ', 1)[1] for line in output.splitlines() if 'DB_TRAFFIC ' in line]
    window = json.loads(payload)
    total, missing = reconcile(window, smoke)
    window.update(arm=arm, scenario=scenario, pair=pair, gaps=missing, total=total)
    return window


def reconcile(window, smoke):
    total = Counter()
    for node in window['Nodes']:
        total.update(node['Total'])
    observed = total.copy()
    observed.update(window['Checks'])
    missing = gaps(window['Before'], window['After'], observed)
    if len(window['Nodes']) != 2:
        missing.append('nodes')
    for index, node in enumerate(window['Nodes']):
        if any(sum(row[key] for row in node['Rows'] or []) != value for key, value in node['Total'].items()):
            missing.append(f'node.{index}.contributions')
    if not (5 if smoke else 300) <= window['Seconds'] <= (6 if smoke else 301):
        missing.append('duration')
    return dict(total), missing


def summarize(windows):
    seconds = sum(window['Seconds'] for window in windows)
    totals = Counter()
    buckets = defaultdict(Counter)
    for window in windows:
        totals.update(window['total'])
        for index, node in enumerate(window['Nodes']):
            for row in node['Rows'] or []:
                bucket = buckets[index, row['Pool'], row['Business'], row['Kind']]
                bucket.update({key: row[key] for key in node['Total']})
    volume = totals['Sent'] + totals['Received']
    rows = []
    for (node, pool, business, kind), counts in buckets.items():
        size = counts['Received'] + counts['Sent']
        rows.append(dict(node=node, pool=pool, business=business, kind=kind, **counts,
                         sql_per_second=counts['SQL'] / seconds, bytes=size,
                         sql_share=counts['SQL'] / totals['SQL'] if totals['SQL'] else None,
                         byte_share=size / volume if volume else None))
    return dict(seconds=seconds, measured=totals, sql_per_second=totals['SQL'] / seconds, bytes=volume,
                by_sql=sorted(rows, key=lambda row: -row['SQL']), by_bytes=sorted(rows, key=lambda row: -row['bytes']))


def compare(windows):
    base, candidate = [summarize([window for window in windows if window['arm'] == arm]) for arm in 'AB']
    return dict(A=base, B=candidate, sql=change(base['sql_per_second'], candidate['sql_per_second']),
                bytes=change(base['bytes'], candidate['bytes']))


def failures(work):
    errors = [name for name in OPERATIONS if work[name]['Errors'] or
              work[name]['Started'] != work[name]['Completed']]
    if work['TerminalErrors'] or work['Terminal'] != work['Relay']['Started']:
        errors.append('terminal')
    if work['GenerationErrors'] or work['Generated'] != work['Due']:
        errors.append('generation')
    if not work['Drained'] or work['BacklogBefore'] or work['BacklogAfter']:
        errors.append('backlog')
    return errors


def expected(scenario, seconds):
    relay = 2 * max(1, seconds - 4) if scenario in ('relay', 'mixed') else 0
    watch = scenario in ('workspace', 'mixed')
    requests = seconds + 4 * ((seconds + 4) // 5) if watch else 0
    return Workload(relay, requests, 2 * int(watch), int(scenario == 'mixed'), seconds * 1000 if watch else 0)


def validate_work(window, smoke):
    errors = []
    if window['Seconds'] > (6 if smoke else 301):
        errors.append('duration')
    for index, node in enumerate(window['Nodes']):
        if not smoke and not any(row['Business'] == 'lease' and row['Kind'] == 'read' and row['SQL']
                                 for row in node['Rows'] or []):
            errors.append(f'node.{index}.lease')
    history = 16000
    for phase, seconds in [('Warmup', 2 if smoke else 120), ('Work', 5 if smoke else 300)]:
        work = window[phase]
        errors.extend(f'{phase}.{error}' for error in failures(work))
        actual = Workload(work['Relay']['Started'], work['Workspace']['Started'], work['Subscriptions']['Started'],
                          work['Due'], work['WatchMS'])
        if actual != expected(window['scenario'], seconds) or work['History'] != history:
            errors.append(f'{phase}.workload')
        if any(work[key]['Started'] != actual.relay for key in WRITES):
            errors.append(f'{phase}.writes')
        if work['Matched'] != work['Queued'] or work['Queued'] != actual.relay:
            errors.append(f'{phase}.billing')
        history += actual.relay
    return errors


def paired_p95(windows):
    samples = defaultdict(dict)
    for window in windows:
        if window['scenario'] in ('relay', 'mixed'):
            for operation in WRITES:
                key = window['scenario'], window['pair'], operation
                samples[key][window['arm']] = window['Work'][operation]['P95MS']
    return [dict(scenario=scenario, pair=pair, operation=operation, **values,
                 increase=values['B'] / values['A'] - 1 if all(values.values()) else None)
            for (scenario, pair, operation), values in samples.items()]


def evaluate(traffic):
    windows = traffic['windows']
    plan = [(window['scenario'], window['pair'], window['arm']) for window in windows]
    if plan != list(schedule(traffic['smoke'])):
        return '不可判定'
    for window in windows:
        prefix = f"{window['scenario']}.{window['pair']}.{window['arm']}"
        traffic['errors'].extend(f'{prefix}.{error}' for error in validate_work(window, traffic['smoke']))
    comparisons = {'overall': compare(windows)}
    for scenario in SCENARIOS:
        group = [window for window in windows if window['scenario'] == scenario]
        comparisons[scenario] = compare(group)
    traffic['comparisons'] = comparisons
    traffic['write_p95_ms'] = paired_p95(windows)
    if traffic['errors']:
        return '业务失败'
    if any(window['gaps'] for window in windows) or traffic['smoke']:
        return '不可判定'
    if not traffic['paired_versions']:
        return '同版基线'
    if any(row['increase'] is None for row in traffic['write_p95_ms']):
        return '不可判定'
    if any(row['B'] > row['A'] * 1.1 for row in traffic['write_p95_ms']):
        return 'P95 回归'
    for scenario, target in [('overall', .5), ('idle', .9)]:
        for metric in ('sql', 'bytes'):
            ratio = comparisons[scenario][metric].get('reduction')
            if ratio is None:
                return '不可判定'
            if ratio < target:
                return '未达标'
    return '整体及空闲流量达标'


def print_comparisons(traffic):
    def describe(delta):
        if 'added' in delta:
            return f"新增 {delta['added']:.3f}"
        return f"降幅 {delta['reduction']:.2%}"

    for scenario, comparison in traffic['comparisons'].items():
        for arm in 'AB':
            summary = comparison[arm]
            counts = summary['measured']
            print(scenario, arm, f"SQL/s={summary['sql_per_second']:.3f}",
                  f"↑{counts['Sent']} ↓{counts['Received']} 合计={summary['bytes']}")
        print(scenario, 'SQL/s', describe(comparison['sql']), '双向字节', describe(comparison['bytes']))
    for arm in 'AB':
        summary = traffic['comparisons']['overall'][arm]
        for key in ('by_sql', 'by_bytes'):
            print(arm, key, '节点 池 业务 类别 SQL/s 发 收 SQL贡献 字节贡献')
            for row in summary[key]:
                print(row['node'], row['pool'], row['business'], row['kind'], round(row['sql_per_second'], 3),
                      row['Sent'], row['Received'], f"{row['sql_share'] or 0:.2%}", f"{row['byte_share'] or 0:.2%}")
    print('流量判定：', traffic['verdict'], '未覆盖：', '、'.join(traffic['untested']))


def run(args, env, report, invoke):
    traffic = report['traffic'] = dict(windows=[], errors=[], discarded=[], smoke=args.smoke,
                                       paired_versions=bool(args.baseline), verdict='不可判定',
                                       untested=['实际部署', 'TLS', '工作台各专项', '完整长周期任务'])
    with tempfile.TemporaryDirectory() as directory:
        binaries = build(Path(directory), env, args.baseline)
        traffic['builds'] = {}
        for arm, binary in binaries.items():
            digest = hashlib.sha256()
            with binary.open('rb') as stream:
                for chunk in iter(lambda: stream.read(1024 * 1024), b''):
                    digest.update(chunk)
            traffic['builds'][arm] = digest.hexdigest()
        for binary in dict.fromkeys(binaries.values()):
            for test in TRAFFIC_CALIBRATIONS:
                invoke(binary, env, test)
        for scenario, pair, arm in schedule(args.smoke):
            for attempt in range(3):
                window = capture(invoke, binaries[arm], env, scenario, pair, arm, args.smoke)
                errors = validate_work(window, args.smoke)
                if not window['gaps'] or errors or attempt == 2:
                    break
                traffic['discarded'].append(window)
            traffic['windows'].append(window)
            total = window['total']
            print(scenario, pair, arm, f"SQL/s={total['SQL'] / window['Seconds']:.2f}",
                  f"↑{total['Sent']} ↓{total['Received']}", '缺口', window['gaps'], '业务异常', errors, flush=True)
    traffic['verdict'] = evaluate(traffic)
    print_comparisons(traffic)
    if traffic['errors'] or any(window['gaps'] for window in traffic['windows']):
        raise RuntimeError('业务或窗口校验不通过，详见脱敏报告')
