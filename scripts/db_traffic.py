"""独占测试实例中的双版本配对回放。"""

from collections import Counter, defaultdict
import hashlib
import json
import math
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
from typing import NamedTuple

from test_manifest import FULL_RUNNER_PATHS, TRAFFIC_CALIBRATIONS, TRAFFIC_PACKAGE, TRAFFIC_WINDOW


SCENARIOS = ('idle', 'workspace', 'relay', 'mixed')
WRITES = ('StartWrite', 'RouteWrite', 'FinishWrite')
OPERATIONS = ('Workspace', 'Subscriptions', 'Relay', *WRITES)
COUNTS = ('SQL', 'Failed', 'Affected', 'BatchRows', 'Connect', 'Prepare', 'Close', 'Quit', 'Ping',
          'Turns', 'Sent', 'Received')
MAX_RETRIES = 2
# P0 的两份 Go 夹具联合摘要。旧二进制没有契约字段，不能根据实测入队量推断版本。
P0_FIXTURES = {
    'e10b813358b3397d21d2474887fb30a61dc24f04d792368f8b6a52186d0f33a0',  # 119b4b6
    'ffe1dee627f4e2a070799d1998d49a365bbd092a0fbd62b9647f0be09d68e6d9',  # 55a03fd
    '1452a2991ab53f68973242ef4bb68addc685a093b3b16e31866aa161a464580a',  # 66f9829
    '6eee13590d06415007c59f4bc8b24f270f42261a81f8e6235cf44a7016811bff',  # 7eeeef7
    '8aef127fc2e4f88c414c35d093556b4f17e7ad176c89b4493e0e581200fa6bec',  # 201748a
}


P1_FIXTURE = '657e041c04e056a7ff28c0be4cd2f588ca433864aa1eb915b91ca9054f24c659'


def build_contracts(fixtures):
    def identify(digest):
        if digest in P0_FIXTURES:
            return 'p0'
        return 'no-billing' if digest == P1_FIXTURE else 'current'
    return {arm: identify(digest) for arm, digest in fixtures.items()}


def contract_for(traffic, arm):
    if traffic['parameters']['protocol'] == 2:
        return 'p0'
    return traffic['contracts'][arm]


class SamplingInterrupted(KeyboardInterrupt):
    """仅在等待尚未返回结果的采样窗口时允许续跑。"""


def durations(smoke):
    return (2, 5) if smoke else (120, 300)


def nonnegative(value):
    return type(value) is int and value >= 0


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
    missing = {}
    for name in (*expected, 'Uptime'):
        if not nonnegative(before.get(name)) or not nonnegative(after.get(name)) or after[name] < before[name]:
            missing[name] = None
        elif name in expected and after[name] - before[name] != expected[name]:
            missing[name] = after[name] - before[name] - expected[name]
    return missing


def freeze(baseline, smoke):
    def resolve(ref):
        return subprocess.check_output(['git', 'rev-parse', '--verify', '--end-of-options', ref + '^{commit}'],
                                       text=True).strip()

    current = resolve('HEAD')
    paths = ['go.mod', 'go.sum', 'go.work*', '*.go', 'internal', 'web', 'browser-extension', 'testdata',
             *sorted(FULL_RUNNER_PATHS)]
    dirty = bool(subprocess.check_output(['git', 'status', '--porcelain', '-z', '--untracked-files=all', '--', *paths]))
    if dirty and not smoke:
        raise RuntimeError('流量基准相关源码或编排器有未提交改动；请先冻结提交，开发调试用 --smoke')
    return dict(commits=dict(A=resolve(baseline) if baseline else current, B=current), dirty=dirty)


def extract(root, commit, arm):
    source = root / ('source-' + arm)
    archive = root / 'source.tar'
    if not hasattr(tarfile, 'data_filter'):
        raise RuntimeError('跨版本对照需要带安全解包过滤器的 Python，请更新 Python 补丁版本')
    subprocess.run(['git', 'archive', '--format=tar', '-o', archive, commit], check=True)
    with tarfile.open(archive) as files:
        files.extractall(source, filter='data')
    return source


def digest_files(paths):
    digest = hashlib.sha256()
    for path in paths:
        with Path(path).open('rb') as stream:
            for chunk in iter(lambda: stream.read(1024 * 1024), b''):
                digest.update(chunk)
    return digest.hexdigest()


def checksum(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True, allow_nan=False).encode()).hexdigest()


def same_record(actual, expected):
    return actual == expected and checksum(actual) == checksum(expected)


def evidence(window, attempt):
    return dict(scenario=window['scenario'], pair=window['pair'], arm=window['arm'],
                attempt=attempt, sha256=checksum(window))


def compile_test(path, env, source='.', *, flags=(), **options):
    subprocess.run(['go', 'test', *flags, '-c', '-o', path, TRAFFIC_PACKAGE], cwd=source, env=env, check=True, **options)


def build(root, env, args, frozen):
    binaries, fixtures = {}, {}
    for arm in ('AB' if args.baseline else 'B'):
        source = (Path('.') if args.smoke and arm == 'B' else extract(root, frozen['commits'][arm], arm))
        fixtures[arm] = digest_files(source / TRAFFIC_PACKAGE / name for name in
                                     ('db_traffic_test.go', 'db_traffic_workload_test.go'))
        binaries[arm] = root / arm
        compile_test(binaries[arm], dict(env, GOWORK='off'), source, flags=('-trimpath', '-buildvcs=false'))
    if not args.baseline:
        binaries['A'], fixtures['A'] = binaries['B'], fixtures['B']
    frozen.update(fixtures=fixtures, runner=digest_files(sorted(FULL_RUNNER_PATHS)),
                  builds={arm: digest_files([binary]) for arm, binary in binaries.items()})
    return binaries


def resumable_batch(batch):
    return (isinstance(batch, dict) and nonnegative(batch.get('attempts')) and batch.get('cleanup') == 'pass'
            and batch.get('status') in ('pass', 'interrupted'))


class Checkpoint:
    def __init__(self, root, manifest, resume):
        self.root = root
        self.count = 0
        self.attempts = 0
        self.previous = ''
        if resume:
            if not same_record(self.read('manifest'), manifest):
                raise RuntimeError('断点的源码、构建或回放参数不匹配')
        else:
            root.mkdir(mode=0o700)
            self.write('manifest', manifest)

    def write(self, name, data):
        digest = checksum([self.previous, name, data])
        with tempfile.NamedTemporaryFile(mode='w', dir=self.root) as stream:
            json.dump(dict(sha256=digest, data=data), stream, allow_nan=False)
            stream.flush()
            os.fsync(stream.fileno())
            os.link(stream.name, self.root / (name + '.json'))
        self.previous = digest

    def read(self, name):
        try:
            envelope = json.loads((self.root / (name + '.json')).read_bytes())
            digest = checksum([self.previous, name, envelope['data']])
            if digest != envelope['sha256']:
                raise ValueError
        except (KeyError, TypeError, ValueError) as error:
            raise RuntimeError('断点记录损坏') from error
        self.previous = digest
        return envelope['data']

    def records(self):
        for path in sorted(self.root.glob('*.json')):
            if path.name == 'manifest.json':
                continue
            self.count += 1
            if path.name != f'{self.count:03}.json':
                raise RuntimeError('断点记录不连续')
            yield self.read(path.stem)

    def save(self, record):
        self.count += 1
        self.write(f'{self.count:03}', record)
        if 'window' in record:
            self.attempts += 1

    def begin(self, batches):
        saved = []
        pending = False
        for record in self.records():
            if not pending and same_record(record, {'begin': len(saved)}):
                pending = True
            elif pending and 'window' in record:
                saved.append(record)
            elif pending and 'end' in record:
                batch = record['end']
                if not resumable_batch(batch) or batch['attempts'] != len(saved):
                    raise RuntimeError('断点批次失败或清理未确认')
                batches.append(batch)
                pending = False
            else:
                raise RuntimeError('断点批次不连续')
        if pending:
            raise RuntimeError('断点批次未完成，无法确认清理')
        self.attempts = len(saved)
        self.save(dict(begin=len(saved)))
        return saved


def capture(invoke, binary, env, scenario, pair, arm, smoke):
    output = invoke(binary, dict(env, RELAYGAUGE_TEST_TRAFFIC=scenario,
                                 RELAYGAUGE_TEST_TRAFFIC_SMOKE=str(int(smoke))), TRAFFIC_WINDOW)
    payload, = [line.split('DB_TRAFFIC ', 1)[1] for line in output.splitlines() if 'DB_TRAFFIC ' in line]
    return measure(json.loads(payload), scenario, pair, arm, smoke)


def measure(window, scenario, pair, arm, smoke):
    missing = []

    def counts(source, label):
        if not all(nonnegative(source.get(key)) for key in COUNTS):
            missing.append(label)
        return {key: source[key] for key in COUNTS if nonnegative(source.get(key))}

    total = Counter(dict.fromkeys(COUNTS, 0))
    if len(window['Nodes']) != 2:
        missing.append('nodes')
    for index, node in enumerate(window['Nodes']):
        subtotal = Counter(dict.fromkeys(COUNTS, 0))
        # No SQL is expected between wakeups in a short idle window. Require
        # independent proof that both main pools were metered before sampling.
        quiet = (smoke and scenario == 'idle' and not node['Rows'] and not any(node['Total'].values())
                 and same_record(window.get('MainReady'), [True, True])
                 and all(window[phase].get('Contract') == 'current' for phase in ('Warmup', 'Work')))
        required = set() if quiet else {'main'}
        if scenario in ('workspace', 'mixed') and (not smoke or index == 0):
            required.add('ranking')
        for row in node['Rows'] or []:
            values = counts(row, f'node.{index}.row')
            subtotal.update(values)
            if row['Pool'] not in ('main', 'ranking'):
                missing.append(f'node.{index}.pool')
            if values.get('SQL') and values.get('Sent') and values.get('Received'):
                required.discard(row['Pool'])
        missing.extend(f'node.{index}.{pool}' for pool in sorted(required))
        if dict(subtotal) != counts(node['Total'], f'node.{index}.total'):
            missing.append(f'node.{index}.contributions')
        total.update(subtotal)
    observed = total.copy()
    observed.update(counts(window['Checks'], 'checks'))
    missing.extend(gaps(window['Before'], window['After'], observed).keys())
    _, duration = durations(smoke)
    if not duration <= window['Seconds'] <= duration + 1:
        missing.append('duration')
    return dict(window, arm=arm, scenario=scenario, pair=pair, gaps=missing, total=dict(total))


def summarize(windows):
    seconds = sum(window['Seconds'] for window in windows)
    totals = Counter()
    buckets = defaultdict(Counter)
    for window in windows:
        totals.update(window['total'])
        for index, node in enumerate(window['Nodes']):
            for row in node['Rows'] or []:
                bucket = buckets[index, row['Pool'], row['Business'], row['Kind']]
                bucket.update({key: row[key] for key in COUNTS})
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
    errors = []
    for name in OPERATIONS:
        operation = work[name]
        latency = operation.get('P95MS')
        if (not all(nonnegative(operation.get(key)) for key in ('Started', 'Completed', 'Errors'))
                or operation['Errors'] or operation['Started'] != operation['Completed']
                or type(latency) not in (int, float) or not math.isfinite(latency) or latency < 0):
            errors.append(name)
    if (not nonnegative(work.get('Terminal')) or work['Terminal'] != work['Relay']['Started']
            or not nonnegative(work.get('TerminalErrors')) or work['TerminalErrors']):
        errors.append('terminal')
    if (not all(nonnegative(work.get(key)) for key in ('GenerationErrors', 'Generated', 'Due'))
            or work['GenerationErrors'] or work['Generated'] != work['Due']):
        errors.append('generation')
    if (work.get('Drained') is not True or not all(nonnegative(work.get(key)) for key in
            ('BacklogBefore', 'BacklogAfter', 'BacklogAtStop', 'DrainMS')) or work['BacklogBefore'] or work['BacklogAfter']):
        errors.append('backlog')
    return errors


def expected(scenario, seconds):
    relay = 2 * max(1, seconds - 4) if scenario in ('relay', 'mixed') else 0
    watch = scenario in ('workspace', 'mixed')
    requests = seconds + 4 * ((seconds + 4) // 5) if watch else 0
    return Workload(relay, requests, 2 * int(watch), int(scenario == 'mixed'), seconds * 1000 if watch else 0)


def validate_work(window, smoke, contract):
    errors = []
    warmup, duration = durations(smoke)
    if window['Seconds'] > duration + 1:
        errors.append('duration')
    for index, node in enumerate(window['Nodes']):
        if contract == 'current' and any(row['Business'] == 'progress' and row['SQL'] for row in node['Rows'] or []):
            errors.append(f'node.{index}.progress')
        if not smoke and not any(row['Business'] == 'lease' and row['Kind'] == 'read' and row['SQL']
                                 for row in node['Rows'] or []):
            errors.append(f'node.{index}.lease')
    history = 16000
    for phase, seconds in [('Warmup', warmup), ('Work', duration)]:
        work = window[phase]
        invalid = failures(work)
        if invalid:
            errors.extend(f'{phase}.{error}' for error in invalid)
            continue
        if not all(nonnegative(work.get(key)) for key in ('History', 'WatchMS', 'Queued', 'Matched')):
            errors.append(f'{phase}.workload')
            continue
        actual = Workload(work['Relay']['Started'], work['Workspace']['Started'], work['Subscriptions']['Started'],
                          work['Due'], work['WatchMS'])
        if actual != expected(window['scenario'], seconds) or work['History'] != history:
            errors.append(f'{phase}.workload')
        if any(work[key]['Started'] != actual.relay for key in WRITES):
            errors.append(f'{phase}.writes')
        if contract == 'p0':
            valid = ('Contract' not in work and 'BillingCalls' not in work
                     and work['Matched'] == work['Queued'] == actual.relay)
        else:
            valid = (contract in ('no-billing', 'current') and work.get('Contract') == contract
                     and nonnegative(work.get('BillingCalls'))
                     and work['BillingCalls'] == work['Matched'] == work['Queued'] == 0)
        if not valid:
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
        contract = contract_for(traffic, window['arm'])
        traffic['errors'].extend(f'{prefix}.{error}' for error in validate_work(window, traffic['smoke'], contract))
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
    if not traffic['paired_versions'] or any(traffic[key]['A'] == traffic[key]['B'] for key in ('commits', 'builds')):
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


def attempt_summary(traffic, *, verified):
    windows = len(traffic['windows'])
    discarded = len(traffic['discarded'])
    total = windows + discarded
    restored = traffic['restored_attempts']
    if not nonnegative(restored) or restored > total:
        raise ValueError('恢复次数异常')
    label = '有效窗' if verified else '记录窗'
    return (f'{label} {windows}，废弃尝试 {discarded}，累计尝试 {total}，'
            f'恢复尝试 {restored}，本批新增 {total - restored}')


def describe(delta):
    if 'added' in delta:
        return f"新增 {delta['added']:.3f}"
    return f"降幅 {delta['reduction']:.2%}"


def contract_summary(traffic):
    a, b = (contract_for(traffic, arm) for arm in 'AB')
    summary = f'工作量契约：A={a}，B={b}。'
    if a != b:
        overall = traffic['comparisons']['overall']
        scope = '查账' if 'current' not in (a, b) else ('查账及实时节点' if 'p0' in (a, b) else '实时节点')
        summary += (f"{scope}范围变化对照（非同范围调度收益）：SQL/s {describe(overall['sql'])}，"
                    f"双向字节{describe(overall['bytes'])}。")
    return summary


def print_comparisons(traffic):
    print(contract_summary(traffic))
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


def parameters(smoke, parallel, *, mixed_only=False, protocol=3):
    warmup, duration = durations(smoke)
    scenarios = ('mixed',) if mixed_only else SCENARIOS
    return dict(protocol=protocol, parallel=parallel, warmup=warmup, duration=duration, history=16000,
                scenarios={name: expected(name, duration)._asdict() for name in scenarios},
                plan=[list(slot) for slot in schedule(smoke) if slot[0] in scenarios])


def open_checkpoint(args, manifest):
    root = args.resume or args.checkpoint
    if not root:
        if args.smoke:
            return None
        root = (args.report.with_name(args.report.name + '.windows') if args.report else
                Path(tempfile.mkdtemp(prefix='traffic-')) / 'windows')
    checkpoint = Checkpoint(root, manifest, bool(args.resume))
    print('流量断点目录（仅供本机恢复）：', root, flush=True)
    return checkpoint


def collect(args, env, report, invoke, binaries, checkpoint, saved):
    traffic = report['traffic']
    saved = iter(saved)
    traffic['restored_attempts'] = 0
    for scenario, pair, arm in traffic['parameters']['plan']:
        for attempt in range(MAX_RETRIES + 1):
            record = next(saved, None)
            if record is not None:
                window = measure(record['window'], scenario, pair, arm, args.smoke)
                if (not same_record(window, record['window']) or record['run']['build'] != binaries[arm].name
                        or record['run']['test'] != TRAFFIC_WINDOW
                        or not same_record(record['run'].get('window'), evidence(window, attempt + 1))):
                    raise RuntimeError('断点窗口顺序或计量不匹配')
                report['go_runs'].append(record['run'])
                traffic['restored_attempts'] += 1
            else:
                window = capture(invoke, binaries[arm], env, scenario, pair, arm, args.smoke)
                report['go_runs'][-1]['window'] = evidence(window, attempt + 1)
                if checkpoint:
                    checkpoint.save(dict(window=window, run=report['go_runs'][-1]))
            errors = validate_work(window, args.smoke, traffic['contracts'][arm])
            if not window['gaps'] or errors or attempt == MAX_RETRIES:
                break
            traffic['discarded'].append(window)
        traffic['windows'].append(window)
        if errors:
            traffic['errors'].extend(f'{scenario}.{pair}.{arm}.{error}' for error in errors)
            traffic['verdict'] = '业务失败'
            raise RuntimeError('业务失败，详见脱敏报告')
        if window['gaps']:
            raise RuntimeError('窗口计量缺口，详见脱敏报告')
        total = window['total']
        print(scenario, pair, arm, f"SQL/s={total['SQL'] / window['Seconds']:.2f}",
              f"↑{total['Sent']} ↓{total['Received']}", '缺口', window['gaps'], '业务异常', errors, flush=True)
    if next(saved, None) is not None:
        raise RuntimeError('断点包含排程外的窗口')


def run(args, env, report, invoke, frozen, database):
    traffic = report['traffic'] = dict(windows=[], errors=[], discarded=[], smoke=args.smoke,
                                       paired_versions=bool(args.baseline), verdict='不可判定',
                                       untested=['实际部署', 'TLS', '工作台各专项', '完整长周期任务'])
    traffic['batches'] = []
    if args.mixed_only:
        try:
            available_cpus = len(os.sched_getaffinity(0))
        except (AttributeError, OSError):
            available_cpus = None
        traffic.update(mixed_only=True, available_cpus=available_cpus)
        print('混合短窗仅诊断，可用 CPU 数：', available_cpus or '未知')
    checkpoint = None
    status = 'fail'
    with tempfile.TemporaryDirectory() as directory:
        binaries = build(Path(directory), env, args, frozen)
        try:
            with database:
                manifest = dict(**frozen, paired_versions=bool(args.baseline), smoke=args.smoke,
                                contracts=build_contracts(frozen['fixtures']),
                                parameters=parameters(args.smoke, args.parallel, mixed_only=args.mixed_only),
                                storage=report['mysql_storage'],
                                interpolate=env.get('RELAYGAUGE_TEST_INTERPOLATE') == '1')
                traffic.update(manifest)
                candidate = open_checkpoint(args, manifest)
                saved = candidate.begin(traffic['batches']) if candidate else []
                checkpoint = candidate
                for binary in dict.fromkeys(binaries.values()):
                    for test in TRAFFIC_CALIBRATIONS:
                        invoke(binary, env, test)
                try:
                    collect(args, env, report, invoke, binaries, checkpoint, saved)
                except SamplingInterrupted:
                    status = 'interrupted'
                    raise
                print(attempt_summary(traffic, verified=True))
                if not args.mixed_only:
                    traffic['verdict'] = evaluate(traffic)
                    print_comparisons(traffic)
                status = 'pass'
        finally:
            attempts = checkpoint.attempts if checkpoint else len(traffic['windows']) + len(traffic['discarded'])
            batch = dict(status=status, attempts=attempts, cleanup=report.get('cleanup', 'unverified'))
            traffic['batches'].append(batch)
            if checkpoint:
                checkpoint.save(dict(end=batch))
