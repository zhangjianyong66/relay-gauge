"""独占测试实例中的双版本配对回放。"""

from collections import Counter, defaultdict
import hashlib
import json
import math
import os
import re
from pathlib import Path
import subprocess
import tarfile
import tempfile
from typing import NamedTuple

from test_manifest import FULL_RUNNER_PATHS, TRAFFIC_CALIBRATIONS, TRAFFIC_PACKAGE, TRAFFIC_VIEWS, TRAFFIC_WINDOW


VIEW_SOURCE = 'testdata/db_traffic_views_test.go'
SCENARIOS = ('idle', 'workspace', 'relay', 'mixed')
VIEW_TARGETS = {'group-idle': [.80, .95], 'group-generating': [.50, .80], 'home': [.50, .70],
                'view-mix': [.50, .70]}
VIEW_LABELS = {'group-idle': '分组空闲', 'group-generating': '分组持续生成', 'home': '首页持续查看',
               'view-mix': '工作台混合读取'}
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
P3_FIXTURE = '2ac81f2f7e25ab6f6683ed3dfbb6aeb124db82a4ac3e2aa4f1d245fd19fc35b8'
CURRENT_FIXTURES = {
    P3_FIXTURE,
    '1694fe22acc9de3a6a910b1f668e885269c76d398d1da37b852cd542cecb4878',  # 7d0ddc7
}
NODE_CONTRACTS = ('current', 'workbench')


def build_contracts(fixtures):
    def identify(digest):
        if digest in P0_FIXTURES:
            return 'p0'
        if digest == P1_FIXTURE:
            return 'no-billing'
        return 'current' if digest in CURRENT_FIXTURES else 'workbench'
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


def schedule(smoke, *, views=False):
    for scenario in (VIEW_TARGETS if views else SCENARIOS):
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


def workload_digest(source):
    return digest_files(source / TRAFFIC_PACKAGE / name for name in
                        ('db_traffic_test.go', 'db_traffic_workload_test.go'))


def prepare_views(root, source):
    shared = root / 'views.go'
    shared.write_bytes((source / VIEW_SOURCE).read_bytes())
    return dict(page_fixture=digest_files([shared]), page_clients={})


def race_view_overlay(root):
    source = Path('.')
    contract = build_contracts({'B': workload_digest(source)})['B']
    return view_overlay(root, source, 'B', prepare_views(root, source), contract)


def view_overlay(root, source, arm, frozen, contract):
    # 只添加测试文件，不覆盖版本自带的校准、夹具或业务代码。
    package = (source / TRAFFIC_PACKAGE).resolve()
    browser = (source / 'web/app.js').read_text()
    routes = (package / 'http.go').read_text()
    if '/api/workbench/' in browser or '/api/workbench/' in routes:
        if not all('/api/workbench/' + name in text for text in (browser, routes)
                   for name in ('config', 'changes', 'filter', 'summary', 'events')) or '/api/state' in browser:
            raise RuntimeError('分组页客户端和接口版本不一致')
        client = 'workbench'
    elif '/api/state' in browser and '/api/state' in routes:
        client = 'state'
    else:
        raise RuntimeError('不能确认分组页读取契约')
    overview = (source / 'web/relay-overview.js').read_text()
    if (not all(path in text for text in (routes, overview)
                for path in ('/api/codex/overview/period', '/api/codex/requests', '/api/codex/channel-stats'))
            or not all('/api/group-rankings' in text for text in (browser, routes))):
        raise RuntimeError('缺少页面读取接口')
    live = [f'/api/codex/overview/{name}' in text for name in ('live', 'trend') for text in (overview, routes)]
    legacy = '/api/codex/overview?' in overview and all(
        '/api/codex/overview/' + name in text for name in ('cache', 'latency') for text in (overview, routes))
    if any(live) != all(live) or legacy == all(live):
        raise RuntimeError('首页客户端和接口版本不一致')
    paged = ['summary: "1"' in overview, 'channelSnapshot' in overview, 'rankingSnapshot' in browser,
             'query.Get("summary")' in routes, 'setHistoryPage' in (package / 'codex_channel_stats_http.go').read_text(),
             'HistoryPage' in (package / 'group_rankings.go').read_text()]
    if any(paged) != all(paged):
        raise RuntimeError('请求、渠道、排名分页契约不完整')
    profile = dict(Client=client, Overview='live' if all(live) else 'legacy', History='paged' if all(paged) else 'legacy')
    frozen['page_clients'][arm] = profile
    # 旧夹具没有管理端计数器；只为已声明相应契约的新版接入实测计数。
    billing = ''
    if contract != 'p0':
        if f'Contract: "{contract}"' not in (package / 'db_traffic_workload_test.go').read_text():
            raise RuntimeError('页面与原工作量契约不一致')
        billing = f'result.Contract = "{contract}"; result.BillingCalls = work.billingCalls.Swap(0)'
    adapter = root / f'client-{arm}.go'
    adapter.write_text(f'''package relaygauge
const pageClient = "{client}"
const pageOverview = "{profile['Overview']}"
const pageHistory = "{profile['History']}"
const pageFixture = "{frozen['page_fixture']}"
func finishPageBilling(work *trafficWorkload, result *trafficWork) {{ {billing} }}
''')
    overlay = root / f'views-{arm}.json'
    files = {str(package / 'db_traffic_views_test.go'): str(root / 'views.go'),
             str(package / 'db_traffic_client_test.go'): str(adapter)}
    if any(Path(path).exists() for path in files):
        raise RuntimeError('页面回放测试文件重名')
    overlay.write_text(json.dumps({'Replace': files}))
    return '-overlay=' + str(overlay)


def build(root, env, args, frozen):
    root = root.resolve()
    binaries, fixtures = {}, {}
    sources = {arm: Path('.') if args.smoke and arm == 'B' else extract(root, frozen['commits'][arm], arm)
               for arm in ('AB' if args.baseline else 'B')}
    if args.views:
        frozen.update(prepare_views(root, sources['B']))
    for arm, source in sources.items():
        fixtures[arm] = workload_digest(source)
        binaries[arm] = root / arm
        flags = ['-trimpath', '-buildvcs=false']
        if args.views:
            flags.append(view_overlay(root, source, arm, frozen, build_contracts(fixtures)[arm]))
        compile_test(binaries[arm], dict(env, GOWORK='off'), source, flags=flags)
    if args.views and not args.baseline:
        frozen['page_clients']['A'] = frozen['page_clients']['B']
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
    test = TRAFFIC_VIEWS if scenario in VIEW_TARGETS else TRAFFIC_WINDOW
    output = invoke(binary, dict(env, RELAYGAUGE_TEST_TRAFFIC=scenario,
                                 RELAYGAUGE_TEST_TRAFFIC_SMOKE=str(int(smoke))), test)
    payload, = [line.split('DB_TRAFFIC ', 1)[1] for line in output.splitlines() if 'DB_TRAFFIC ' in line]
    return measure(json.loads(payload), scenario, pair, arm, smoke)


def measure(window, scenario, pair, arm, smoke):
    missing = []

    def counts(source, label):
        if not all(nonnegative(source.get(key)) for key in COUNTS):
            missing.append(label)
        return {key: source[key] for key in COUNTS if nonnegative(source.get(key))}

    total = Counter(dict.fromkeys(COUNTS, 0))
    if scenario in VIEW_TARGETS and not same_record(window.get('MainReady'), [True, True]):
        missing.append('main-ready')
    if len(window['Nodes']) != 2:
        missing.append('nodes')
    for index, node in enumerate(window['Nodes']):
        subtotal = Counter(dict.fromkeys(COUNTS, 0))
        # No SQL is expected between wakeups in a short idle window. Require
        # independent proof that both main pools were metered before sampling.
        quiet = (smoke and scenario == 'idle' and not node['Rows'] and not any(node['Total'].values())
                 and same_record(window.get('MainReady'), [True, True])
                 and all(window[phase].get('Contract') in NODE_CONTRACTS for phase in ('Warmup', 'Work')))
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
        if scenario in VIEW_TARGETS:
            reads = set()
            if scenario != 'home':
                reads.add(('ranking', 'ranking'))
            if scenario in ('home', 'view-mix'):
                reads.add(('main', 'overview'))
            if scenario == 'view-mix':
                reads.update({('main', 'channels'), ('main', 'history')})
            for row in node['Rows'] or []:
                if row.get('Kind') == 'read' and all(row.get(key) for key in ('SQL', 'Sent', 'Received')):
                    reads.discard((row['Pool'], row['Business']))
            missing.extend(f'node.{index}.{business}' for _, business in sorted(reads))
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


def expected(scenario, seconds, contract=None):
    relay = 2 * max(1, seconds - 4) if scenario in ('relay', 'mixed') else 0
    watch = scenario in ('workspace', 'mixed')
    requests = seconds + 4 * ((seconds + 4) // 5) if watch else 0
    if watch and contract == 'workbench':
        requests = 3 * ((seconds + 14) // 15) + 7 * ((seconds + 4) // 5)
    return Workload(relay, requests, 2 * int(watch), int(scenario == 'mixed'), seconds * 1000 if watch else 0)


def page_work(scenario, seconds, client):
    home = scenario in ('home', 'view-mix')
    generating = scenario == 'group-generating'
    due = max(1, seconds // 10) if generating else 0
    if generating:
        rounds = 3 if seconds == 2 else (seconds + 1) // 2
    else:
        interval = 15 if home else 30 if client == 'workbench' else 5
        rounds = max(1, seconds // interval)
    streams = int(home) + int(scenario != 'home' and client == 'workbench')
    return Workload(0, 2 * rounds, 2 * streams, due, seconds * 1000)


def page_client(traffic, arm):
    if traffic['parameters']['protocol'] == 4:
        return dict(traffic['page_clients'][arm], Fixture=traffic['page_fixture'])


def valid_page(work, expected, client, works, scenario):
    page = work.get('Page')
    if not isinstance(page, dict) or not nonnegative(page.get('MaxLagMS')) or page['MaxLagMS'] > 1000:
        return False
    mix = scenario == 'view-mix'
    rounds = expected.reads
    expected_page = dict(**client, Works=works, Calls=expected.due,
                         Visible=2 * expected.due, Progress=2 * expected.due, MaxLagMS=page['MaxLagMS'],
                         Home=rounds if scenario == 'home' or mix else 0, Groups=rounds if scenario != 'home' else 0,
                         Lists=rounds if mix else 0, Channels=rounds if mix else 0,
                         Rankings=rounds if mix else 2 * int(scenario != 'home'))
    return (same_record(page, expected_page)
            and expected.watch_ms <= work['WatchMS'] <= expected.watch_ms + 1000
            and work['Workspace']['P95MS'] > 0 and not work['BacklogAtStop']
            and (expected.watch_ms - 100 <= work['Subscriptions']['P95MS'] <= expected.watch_ms + 1000
                 if expected.subscriptions else work['Subscriptions']['P95MS'] == 0))


def validate_work(window, smoke, contract, client=None):
    errors = []
    warmup, duration = durations(smoke)
    if (client is not None) != (window['scenario'] in VIEW_TARGETS):
        return ['page']
    if client is not None and window['Seconds'] < duration:
        errors.append('duration')
    if window['Seconds'] > duration + 1:
        errors.append('duration')
    for index, node in enumerate(window['Nodes']):
        if contract in NODE_CONTRACTS and any(row['Business'] == 'progress' and row['SQL'] for row in node['Rows'] or []):
            errors.append(f'node.{index}.progress')
        if not smoke and not any(row['Business'] == 'lease' and row['Kind'] == 'read' and row['SQL']
                                 for row in node['Rows'] or []):
            errors.append(f'node.{index}.lease')
    history = 16000
    works = 1002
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
        if client is not None:
            target = page_work(window['scenario'], seconds, client['Client'])
            if not valid_page(work, target, client, works, window['scenario']):
                errors.append(f'{phase}.page')
            works += target.due
            actual = actual._replace(watch_ms=target.watch_ms)  # 实测观看时间已按范围核验
        else:
            target = expected(window['scenario'], seconds, contract)
            if 'Page' in work:
                errors.append(f'{phase}.page')
        if actual != target or work['History'] != history:
            errors.append(f'{phase}.workload')
        if any(work[key]['Started'] != actual.relay for key in WRITES):
            errors.append(f'{phase}.writes')
        if contract == 'p0':
            valid = ('Contract' not in work and 'BillingCalls' not in work
                     and work['Matched'] == work['Queued'] == actual.relay)
        else:
            valid = (contract in ('no-billing', *NODE_CONTRACTS) and work.get('Contract') == contract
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
    views = traffic.get('parameters', {}).get('protocol') == 4
    if plan != list(schedule(traffic['smoke'], views=views)):
        return '不可判定'
    for window in windows:
        prefix = f"{window['scenario']}.{window['pair']}.{window['arm']}"
        contract = contract_for(traffic, window['arm'])
        errors = validate_work(window, traffic['smoke'], contract, page_client(traffic, window['arm']))
        traffic['errors'].extend(f'{prefix}.{error}' for error in errors)
    comparisons = {} if views else {'overall': compare(windows)}
    for scenario in (VIEW_TARGETS if views else SCENARIOS):
        group = [window for window in windows if window['scenario'] == scenario]
        comparisons[scenario] = compare(group)
    traffic['comparisons'] = comparisons
    traffic['write_p95_ms'] = paired_p95(windows)
    if views:
        return evaluate_pages(traffic)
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


def evaluate_pages(traffic):
    reason = None
    if traffic['errors']:
        reason = '业务失败'
    elif traffic['smoke'] or any(window['gaps'] for window in traffic['windows']):
        reason = '不可判定'
    elif not traffic['paired_versions'] or any(traffic[key]['A'] == traffic[key]['B'] for key in ('commits', 'builds')):
        reason = '同版基线'
    outcomes = set()
    for scenario, targets in VIEW_TARGETS.items():
        comparison = traffic['comparisons'][scenario]
        reductions = [comparison[key].get('reduction') for key in ('sql', 'bytes')]
        outcome = '不可判定' if None in reductions else (
            '达标' if all(value >= limit for value, limit in zip(reductions, targets)) else '未达标')
        comparison['verdict'] = reason or outcome
        outcomes.add(outcome)
    return reason or ('不可判定' if '不可判定' in outcomes else '页面专项未达标' if '未达标' in outcomes else '页面专项达标')


def largest_business(summary, key):
    totals = Counter()
    for row in summary['by_sql']:
        if not re.fullmatch('[a-z_]+', row['business']):
            raise ValueError('无效业务标签')
        totals[row['business']] += row[key]
    name, count = totals.most_common(1)[0]
    return f'{name} {count / totals.total():.2%}'


def page_lines(traffic):
    yield f"共用页面夹具：`{traffic['page_fixture']}`；以下计数仅含采样阶段。"
    for scenario, (sql, volume) in VIEW_TARGETS.items():
        result = traffic['comparisons'][scenario]
        yield (f"{VIEW_LABELS[scenario]}：SQL/s {describe(result['sql'])}（目标 ≥{sql:.0%}），"
               f"双向字节{describe(result['bytes'])}（目标 ≥{volume:.0%}），{result['verdict']}。")
        for arm in 'AB':
            work = [w['Work'] for w in traffic['windows'] if w['scenario'] == scenario and w['arm'] == arm]
            overview = sum(row['SQL'] for row in result[arm]['by_sql'] if row['business'] == 'overview')
            profile = '/'.join(traffic['page_clients'][arm][key] for key in ('Client', 'Overview', 'History'))
            counts = '/'.join(str(sum(w['Page'][key] for w in work))
                              for key in ('Home', 'Groups', 'Rankings', 'Lists', 'Channels'))
            yield (f"{arm}（{profile}）：观看 {sum(w['WatchMS'] for w in work)} ms，"
                   f"订阅 {sum(w['Subscriptions']['Completed'] for w in work)}，"
                   f"首页/分组/排名/请求/渠道 {counts}，生成 {sum(w['Generated'] for w in work)} 次，"
                   f"两端展示 {sum(w['Page']['Visible'] for w in work)} 次，"
                   f"轮次 P95 窗口最大值 {max(w['Workspace']['P95MS'] for w in work):.2f} ms，"
                   f"概览 SQL {overview}（已计入），最大贡献 SQL：{largest_business(result[arm], 'SQL')}，"
                   f"双向字节：{largest_business(result[arm], 'bytes')}。")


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
    if traffic['parameters']['protocol'] == 4:
        return f'查账与进度契约：A={a}，B={b}。页面工作量按各端客户端单独核验，不参与整体加权。'
    summary = f'工作量契约：A={a}，B={b}。'
    if a != b:
        overall = traffic['comparisons']['overall']
        if a in NODE_CONTRACTS and b in NODE_CONTRACTS:
            return summary + '同一实时节点范围，按版本核验工作台读取轨迹。'
        scope = '查账' if not {a, b}.intersection(NODE_CONTRACTS) else ('查账及实时节点' if 'p0' in (a, b) else '实时节点')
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
    if 'overall' not in traffic['comparisons']:
        for line in page_lines(traffic):
            print(line)
        print('页面专项判定：', traffic['verdict'], '未覆盖：', '、'.join(traffic['untested']))
        return
    for arm in 'AB':
        summary = traffic['comparisons']['overall'][arm]
        for key in ('by_sql', 'by_bytes'):
            print(arm, key, '节点 池 业务 类别 SQL/s 发 收 SQL贡献 字节贡献')
            for row in summary[key]:
                print(row['node'], row['pool'], row['business'], row['kind'], round(row['sql_per_second'], 3),
                      row['Sent'], row['Received'], f"{row['sql_share'] or 0:.2%}", f"{row['byte_share'] or 0:.2%}")
    print('流量判定：', traffic['verdict'], '未覆盖：', '、'.join(traffic['untested']))


def parameters(smoke, parallel, *, mixed_only=False, protocol=3, views=False, workbench=False):
    warmup, duration = durations(smoke)
    if views:
        return dict(protocol=4, parallel=parallel, warmup=warmup, duration=duration, history=16000,
                    scenarios={name: list(targets) for name, targets in VIEW_TARGETS.items()},
                    plan=[list(slot) for slot in schedule(smoke, views=True)])
    scenarios = ('mixed',) if mixed_only else SCENARIOS
    result = dict(protocol=protocol, parallel=parallel, warmup=warmup, duration=duration, history=16000,
                  scenarios={name: expected(name, duration)._asdict() for name in scenarios},
                  plan=[list(slot) for slot in schedule(smoke) if slot[0] in scenarios])
    if workbench:
        result['workbench_scenarios'] = {name: expected(name, duration, 'workbench')._asdict() for name in scenarios}
    return result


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
                        or record['run']['test'] != (TRAFFIC_VIEWS if args.views else TRAFFIC_WINDOW)
                        or not same_record(record['run'].get('window'), evidence(window, attempt + 1))):
                    raise RuntimeError('断点窗口顺序或计量不匹配')
                report['go_runs'].append(record['run'])
                traffic['restored_attempts'] += 1
            else:
                window = capture(invoke, binaries[arm], env, scenario, pair, arm, args.smoke)
                report['go_runs'][-1]['window'] = evidence(window, attempt + 1)
                if checkpoint:
                    checkpoint.save(dict(window=window, run=report['go_runs'][-1]))
            errors = validate_work(window, args.smoke, traffic['contracts'][arm], page_client(traffic, arm))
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
    if args.views:
        traffic['untested'] = ['实际部署', 'TLS', '浏览器', '单次读取预算', '加权负载', '完整长周期任务']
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
                contracts = build_contracts(frozen['fixtures'])
                manifest = dict(**frozen, paired_versions=bool(args.baseline), smoke=args.smoke,
                                contracts=contracts,
                                parameters=parameters(args.smoke, args.parallel, mixed_only=args.mixed_only, views=args.views,
                                                      workbench='workbench' in contracts.values()),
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
