"""同一构建下的连接策略实验；不能作为跨版本验收。"""
from collections import defaultdict
import json
from pathlib import Path
import re
import tempfile

import check_db_traffic
import test_manifest

import db_traffic as db
import db_traffic_reads as reads


AXES = (('M', 'MainOpen', (16, 32, 64)), ('I', 'MainIdle', (4, 8, 16)),
        ('R', 'RankingOpen', (8,)), ('K', 'RankingIdle', (4,)),
        ('T', 'IdleMinutes', (5, 15)), ('L', 'LifeMinutes', (30, 60)))


def plan(smoke):
    current = dict(Interpolate=True, Selective=False, CompressMain=False, MainOpen=0, MainIdle=2,
                   RankingOpen=4, RankingIdle=2, IdleMinutes=0, LifeMinutes=0)
    policies = {'B': current, 'C': dict(current, Interpolate=False)}
    for prefix, key, values in AXES:
        for value in values:
            if not smoke or (key, value) == ('MainOpen', 16):
                policies[f'D-{prefix}{value}'] = dict(current, **{key: value})
    policies['E'] = dict(current, Selective=True)
    policies['F'] = dict(policies['E'], CompressMain=True)
    policies['G'] = current  # Independent repeat of the retained default.
    for index in range(1 if smoke else 5):
        for name in (reversed(policies) if index % 2 else policies):
            base = {'B': None, 'F': 'E'}.get(name, 'B')
            yield dict(Round=index + 1, Name=name, Base=base, Policy=policies[name])


# For latencies and resources, retain the worst *paired* ratio and its
# operands. Never average percentiles, or offset one metric with another.
LIMITS = dict(app_ticks=15, app_rss=15, mysql_ticks=10, mysql_rss=10, start_ms=5, route_ms=5,
              finish_ms=5, history_ms=10, page200_ms=10)


def compare(name, baseline, candidate):
    if not baseline or len(baseline) != len(candidate):
        raise ValueError('连接对照缺少配对样本')
    checks = {}
    limits = dict(LIMITS, mixed=-10 if name in ('E', 'F') else None, page200=-30 if name == 'E' else None)
    for key, limit in limits.items():
        pairs = [(a.get(key), b.get(key)) for a, b in zip(baseline, candidate)]
        before = after = None
        status = 'unknown'
        if all(a and b for a, b in pairs):
            if key in LIMITS:
                before, after = max(pairs, key=lambda pair: pair[1] / pair[0])
            else:
                before, after = map(sum, zip(*pairs))
            status = 'observe' if limit is None else ('over' if after * 100 > before * (100 + limit) else 'within')
        checks[key] = dict(before=before, after=after, limit=limit, status=status)
    return checks


UNTESTED = ['A 原始版本和跨版本整体降幅（另跑正式 baseline）', '独立大读池、参数组合与完整长周期回收',
            '资源饱和度、精确峰值、隔离应用开销与 MySQL 常驻缓存影响',
            '全部隐式连接申请、真实业务高压、选路计算（RouteWrite 仅快照写入）',
            '断线、限速重连、身份拒绝与故障回退成本', '汇总读与后台开关独立回退',
            '其他大读类别、线上并发余量及网络']
STATS = {'MaxOpenConnections', 'OpenConnections', 'InUse', 'Idle', 'WaitCount', 'WaitDuration',
         'MaxIdleClosed', 'MaxIdleTimeClosed', 'MaxLifetimeClosed'}


def policy_record(policy):
    return dict(MainCompress=policy['CompressMain'], BulkCompress='selective' if policy['Selective'] else 'ranking',
                Interpolate=policy['Interpolate'], SummaryRead=True, SummaryWorker=True,
                MainOpen=policy['MainOpen'], MainIdle=policy['MainIdle'],
                RankingOpen=policy['RankingOpen'], RankingIdle=policy['RankingIdle'],
                IdleTime=policy['IdleMinutes'] * 60_000_000_000, Lifetime=policy['LifeMinutes'] * 60_000_000_000)


def p95_ms(values, count=None):
    if (not isinstance(values, list) or not values or count is not None and len(values) != count
            or any(not db.nonnegative(v) or not v for v in values)):
        raise ValueError('缺少耗时样本')
    return sorted(values)[(95*len(values)-1)//100] / 1e6


def connection_stats(sample, policy):
    stats = []
    if not db.same_record(sample['ReadCompression'], dict(main=policy['CompressMain'], ranking=True)):
        raise ValueError('独立读取实际压缩协商不符')
    if len(sample['Pools']) != 2 or len(sample['WaitNS']) != 2:
        raise ValueError('缺少服务节点')
    for i, pools in enumerate(sample['Pools']):
        waits = sample['WaitNS'][i]
        if not isinstance(waits, dict) or set(waits) - {'main', 'ranking', 'work'} or 'work' not in waits:
            raise ValueError('缺少工作会话锁等待或出现未知池')
        if set(pools) != {'main', 'ranking'}:
            raise ValueError('缺少连接池')
        for name in ('main', 'ranking'):
            pool = pools[name]
            before, after = pool['Before'], pool['After']
            limit = policy[name.title()+'Open']
            if pool['Compression'] is not (name == 'ranking' or policy['CompressMain']):
                raise ValueError('实际压缩协商不符')
            for snapshot in (before, after):
                if (set(snapshot) != STATS or not all(db.nonnegative(n) for n in snapshot.values())
                        or snapshot['MaxOpenConnections'] != limit or limit and snapshot['OpenConnections'] > limit
                        or snapshot['Idle'] + snapshot['InUse'] != snapshot['OpenConnections']
                        or name == 'main' and not snapshot['InUse']):
                    raise ValueError('连接上限或工作会话不符')
            diff = {k: after[k] - before[k] for k in STATS - {'OpenConnections', 'InUse', 'Idle'}}
            if min(diff.values()) < 0:
                raise ValueError('池计数回退')
            rows = [r for r in sample['Mixed']['Nodes'][i]['Rows'] if r['Pool'] == name]
            stats.append(dict(node=i, pool=name, limit=limit, active=after['InUse'], idle=after['Idle'],
                              business_ms=p95_ms(waits[name]) if name in waits else None,
                              requests=len(waits.get(name, [])), work_ms=p95_ms(waits['work']) if name == 'main' else None,
                              created=sum(r['Connect'] for r in rows), closed=sum(r['Quit'] for r in rows),
                              wait_count=diff['WaitCount'], wait_ms=diff['WaitDuration']/1e6,
                              normal_ms=p95_ms(pool['NormalNS'], 20), pressure_ms=p95_ms(pool['PressureNS'], 50)))
    return stats


def cold_reads(waves, smoke, policy):
    # The reads fixture also emits immediate repeats. Verify those too, but
    # never credit a cache hit as extra compression savings.
    pairs = 1 if smoke else 20
    if not isinstance(waves, list) or len(waves) != 4 * pairs:
        raise ValueError('读取波次不完整')
    result = {}
    expected = 'ranking' if policy['Selective'] else 'main'
    stream = iter(waves)
    for scene in ('history', 'page200'):
        cold = []
        for pair in range(1, pairs + 1):
            for phase in reads.PHASES:
                wave = next(stream)
                slot = dict(History=200 if smoke else 16000, Works=40, Users=1, Scene=scene, Parts=[scene],
                            Phase=phase, Pair=pair)
                # The reads-only contract expects main. Replace *only* that
                # rule here and verify the actual history route independently.
                issues = set(reads.wave_issues(wave, slot)) - {'pool'}
                counts = wave['Counts']
                routes = {r['Pool'] for r in wave['Rows'] or [] if r['Kind'] == 'read' and r['Business'] == 'history'
                          and r['SQL'] and r['Sent'] and r['Received'] and r['Turns']}
                if (issues or counts['Turns'] < counts['SQL'] + counts['Prepare']
                        or (phase == 'cold' or counts['SQL']) and routes != {expected}):
                    raise ValueError('读取结果、路由或计量异常')
                if phase == 'cold':
                    cold.append(wave)
        result[scene] = sum(w['Counts']['Sent'] + w['Counts']['Received'] for w in cold)
        result[scene+'_ms'] = p95_ms([w['NS'][0] for w in cold], pairs)
        for key in ('SQL', 'Turns', 'Sent', 'Received'):
            result[scene+'_'+key.lower()] = sum(w['Counts'][key] for w in cold)
    return result


def mixed_costs(nodes, smoke):
    extra = {}
    for i, node in enumerate(nodes):
        required = {('main', 'requests', 'write')}
        if i == 0 or not smoke:
            required.add(('ranking', 'ranking', 'read'))
        for row in node['Rows']:
            label = row['Business']
            if all(row[k] for k in ('SQL', 'Sent', 'Received', 'Turns')):
                required.discard((row['Pool'], label, row['Kind']))
            if label in ('pool_fallback', 'summary_fallback', 'pool_summary_fallback', 'read_retry'):
                counts = extra.setdefault(label, dict(SQL=0, Turns=0, Sent=0, Received=0))
                for k in counts:
                    counts[k] += row[k]
        if required:
            raise ValueError('缺少节点写入或排名读取')
    return extra


def summarize(sample, slot, smoke):
    policy = slot['Policy']
    if not db.same_record([sample['Name'], sample['Round'], sample['Policy']],
                          [slot['Name'], slot['Round'], policy_record(policy)]):
        raise ValueError('连接候选、次序或生效配置不符')
    window = db.measure(sample['Mixed'], 'mixed', slot['Round'], 'B', smoke)
    total, work = window['total'], window['Work']
    if (window['gaps'] or db.validate_work(window, smoke, 'workbench')
            or not db.same_record(window['MainReady'], [True, True]) or total['Failed'] or window['Checks']['Failed']
            or not all(window['Checks'][k] for k in ('SQL', 'Sent', 'Received', 'Turns'))
            or not policy['Interpolate'] and not total['Prepare']
            or any(node['Total']['Turns'] < node['Total']['SQL'] + node['Total']['Prepare'] for node in window['Nodes'])
            or any(window[phase][op]['P95MS'] <= 0 for phase in ('Warmup', 'Work') for op in db.OPERATIONS)):
        raise ValueError('混合业务或计量不完整')
    stats = connection_stats(sample, policy)
    result = dict(name=slot['Name'], round=slot['Round'], pools=stats, gaps=[], over=[],
                  mixed=total['Sent']+total['Received'], sql=total['SQL'], turns=total['Turns'],
                  sent=total['Sent'], received=total['Received'], prepare=total['Prepare'],
                  relay=work['Relay']['Completed'], workspace=work['Workspace']['Completed'],
                  generated=work['Generated'], terminal=work['Terminal'], seconds=window['Seconds'],
                  start_ms=work['StartWrite']['P95MS'], route_ms=work['RouteWrite']['P95MS'],
                  finish_ms=work['FinishWrite']['P95MS'], **cold_reads(sample['Reads'], smoke, policy))
    result['extra'] = mixed_costs(window['Nodes'], smoke)
    result['gaps'].extend(sorted(result['extra']))
    result['open_budget'] = 2*(policy['MainOpen'] + policy['RankingOpen']) if policy['MainOpen'] else None
    result['work_ms'] = max(r['work_ms'] for r in stats if r['pool'] == 'main')
    result['business_ms'] = max((r['business_ms'] for r in stats if r['requests']), default=None)
    for pool in stats:
        if not pool['requests']:
            result['gaps'].append(f"wait.{pool['node']}.{pool['pool']}")
    if result['business_ms'] is not None and result['business_ms'] > 10:
        result['over'].append('business_ms')
    for key, limit in [('normal_ms', 10), ('pressure_ms', 100)]:
        result[key] = max(pool[key] for pool in stats)
        if result[key] > limit:
            result['over'].append(key)
    if result['history_ms'] > 200:
        result['over'].append('history_ms')
    for name in ('App', 'MySQL'):
        usage = sample[name]
        if usage is not None and (set(usage) != {'Ticks', 'PeakRSS', 'Samples'}
                                  or not all(db.nonnegative(v) for v in usage.values())):
            raise ValueError('进程资源记录异常')
        if not usage or not usage['PeakRSS'] or not usage['Ticks'] or usage['Samples'] < 9 * db.durations(smoke)[1]:
            result['gaps'].append(name)
            usage = {}
        result[name.lower()+'_ticks'] = usage.get('Ticks')
        result[name.lower()+'_rss'] = usage.get('PeakRSS')
    return result


def evaluate(samples, smoke):
    slots = list(plan(smoke))
    if not isinstance(samples, list) or len(samples) != len(slots):
        raise ValueError('缺少连接矩阵样本')
    results, comparisons = [], []
    groups = defaultdict(list)
    for sample, slot in zip(samples, slots):
        row = summarize(sample, slot, smoke)
        results.append(row)
        groups[row['name']].append(row)
    for slot in slots:
        name, base = slot['Name'], slot['Base']
        if slot['Round'] == 1 and base:
            checks = compare(name, groups[base], groups[name])
            comparisons.append(dict(name=name, base=base, checks=checks))
    untested = UNTESTED + (['全量候选、五轮配对和长窗负载'] if smoke else [])
    return dict(results=results, comparisons=comparisons, errors=[], untested=untested,
                verdict='不可判定' if smoke else '连接实验（证据不足以放行）',
                recommendation='保留现有连接参数和仅排名池压缩，不扩大默认范围。')


def parameters(smoke, parallel):
    return dict(protocol='pools-1', parallel=parallel, schedule=list(plan(smoke)), seconds=list(db.durations(smoke)),
                history=200 if smoke else 16000, cold_pairs=1 if smoke else 20, pressure=50,
                limits=dict(LIMITS), sample_ms=100)


def environment(env, slot, smoke):
    # Preserve only the runner's disposable DB inputs, not ambient service overrides.
    clean = {k: v for k, v in env.items() if not k.startswith('RELAYGAUGE_DB_') and k != 'RELAYGAUGE_RANKING_LEGACY'}
    p = slot['Policy']
    settings = dict(INTERPOLATE=int(p['Interpolate']), MAIN_COMPRESS=int(p['CompressMain']),
                    BULK_COMPRESS='selective' if p['Selective'] else 'ranking',
                    RANKING_OPEN=p['RankingOpen'], RANKING_IDLE=p['RankingIdle'])
    if p['MainOpen']:
        settings['MAIN_OPEN'] = p['MainOpen']
    if p['MainIdle'] != 2:
        settings['MAIN_IDLE'] = p['MainIdle']
    for key, variable in [('IdleMinutes', 'IDLE_TIME'), ('LifeMinutes', 'LIFETIME')]:
        if p[key]:
            settings[variable] = f'{p[key]}m'
    clean.update({'RELAYGAUGE_DB_'+k: str(v) for k, v in settings.items()})
    return dict(clean, RELAYGAUGE_TEST_TRAFFIC_POOLS=slot['Name'], RELAYGAUGE_TEST_TRAFFIC_ROUND=str(slot['Round']),
                RELAYGAUGE_TEST_TRAFFIC_SMOKE=str(int(smoke)))


def evidence(sample):
    return dict(name=sample['Name'], round=sample['Round'], sha256=db.checksum(sample))


def run(args, env, report, invoke, frozen, database):
    if args.baseline or args.views:
        raise ValueError('连接专项只使用当前构建')
    traffic = report['traffic'] = dict(smoke=args.smoke, dirty=frozen['dirty'], commit=frozen['commits']['B'],
                                       parameters=parameters(args.smoke, args.parallel), samples=[], verdict='不可判定')
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        binary = db.build(root, env, args, frozen)['B']
        source = Path('.') if args.smoke else root / 'source-B'
        package = source / db.TRAFFIC_PACKAGE
        fixture = db.digest_files([*sorted(package.glob('db_traffic*_test.go')), source / 'deploy/ranking-install.sql'])
        traffic.update(build=frozen['builds']['B'], runner=frozen['runner'], fixture=fixture)
        with database:
            for test in db.TRAFFIC_CALIBRATIONS:
                invoke(binary, env, test)
            for slot in plan(args.smoke):
                print(f"连接实验 {slot['Round']} · {slot['Name']}", flush=True)
                output = invoke(binary, environment(env, slot, args.smoke), test_manifest.TRAFFIC_POOLS, cwd=package)
                # Keep the failed raw attempt. Never retry a business failure.
                try:
                    payload, = [line.split('DB_POOL ', 1)[1] for line in output.splitlines() if 'DB_POOL ' in line]
                    sample = json.loads(payload)
                    traffic['samples'].append(sample)
                    report['go_runs'][-1]['pools'] = evidence(sample)
                    summarize(sample, slot, args.smoke)
                except (ValueError, TypeError, KeyError, IndexError) as error:
                    raise RuntimeError('连接实验样本不完整或业务失败，检查对应轮次') from error
            traffic.update(evaluate(traffic['samples'], args.smoke))
    print(traffic['verdict'], traffic['recommendation'])


SELF_TESTS = {'test_pools_separate_checkout_from_work_session_and_synthetic_probes',
              'test_pools_change_one_axis_and_reverse_each_round', 'test_pools_compare_complete_pairs_without_offset',
              'test_pools_validate_mixed_reads_waits_and_resources', 'test_pools_recompute_report_and_bind_each_execution'}


def verify_report(report, smoke):
    traffic = report['traffic']
    parallel = report['parallel']
    if (traffic['smoke'] is not smoke or type(traffic['dirty']) is not bool or traffic['dirty'] and not smoke
            or report['baseline'] is not None or report['commit'] != traffic['commit']
            or not re.fullmatch('[0-9a-f]{40}', traffic['commit'])
            or not all(re.fullmatch('[0-9a-f]{64}', traffic[key]) for key in ('build', 'fixture', 'runner'))
            or report['mysql_identity'] != 'pass' or report['mysql_inventory'] != 'pass'
            or report['mysql_storage'] not in ('tmpfs', '磁盘') or type(parallel) is not int or parallel not in (1, 2, 4, 8)
            or not db.same_record(traffic['parameters'], parameters(smoke, parallel))
            or not SELF_TESTS.issubset(report['orchestrator_passed'])):
        raise ValueError('连接实验版本、参数或执行证据不完整')
    check_db_traffic.verify_stages(report)
    samples = traffic['samples']
    verified = evaluate(samples, smoke)
    header = {'smoke', 'dirty', 'commit', 'parameters', 'samples', 'build', 'fixture', 'runner'}
    if set(traffic) != header | verified.keys() or not db.same_record(verified, {k: traffic[k] for k in verified}):
        raise ValueError('连接实验混入其他证据或结果与复算不符')
    runs = report['go_runs']
    expected = [(test, None) for test in db.TRAFFIC_CALIBRATIONS]
    expected.extend((test_manifest.TRAFFIC_POOLS, evidence(s)) for s in samples)
    if not db.same_record([(r['test'], r.get('pools')) for r in runs], expected):
        raise ValueError('连接实验缺少校准或执行与样本不一致')
    check_db_traffic.verify_go_runs(runs)
    for run in runs:
        package = test_manifest.TRAFFIC_GO_PACKAGE
        test = package + '/' + run['test']
        if (run['build'] != 'B' or 'window' in run or 'reads' in run or type(run['go_exit']) is not int
                or run['go_exit'] or run['go_started'] != [test] or run['go_packages'] != {package: 'pass'}
                or type(run['go_parallel']) is not int or run['go_parallel'] != parallel):
            raise ValueError('连接实验 Go 结果不完整')


def markdown(traffic):
    yield '# 连接策略隔离实验'
    yield f"{traffic['commit']} · {traffic['verdict']}。{traffic['recommendation']}"
    yield '未覆盖：' + '；'.join(traffic['untested']) + '。'
    yield ''
    yield '## 单变量对照'
    yield '字节合计后求变化；其余取最差配对。负值表示降低，? 表示缺口，! 表示超限。短窗仅检验流程。'
    yield ''
    yield '|候选|对照|改变项|混合字节|page200 字节|超限|缺口|'
    yield '|---|---|---|---:|---:|---|---|'
    policies = {s['Name']: s['Policy'] for s in traffic['parameters']['schedule']}
    for item in traffic['comparisons']:
        name, base, checks = item['name'], item['base'], item['checks']
        change = ', '.join(f'{k}={v}' for k, v in policies[name].items() if v != policies[base][k]) or '保留默认复跑'
        over = ', '.join(key for key, v in checks.items() if v['status'] == 'over')
        gaps = ', '.join(key for key, v in checks.items() if v['status'] == 'unknown')
        yield f"|{name}|{base}|{change}|{delta(checks['mixed'])}|{delta(checks['page200'])}|{over or '-'}|{gaps or '-'}|"
    yield ''
    yield '|候选/对照|应用 CPU 变化|应用 RSS|MySQL CPU|MySQL RSS|开始|路由|终态|history|page200|'
    yield '|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|'
    for item in traffic['comparisons']:
        values = '|'.join(delta(item['checks'][key]) for key in LIMITS)
        yield f"|{item['name']}/{item['base']}|{values}|"
    yield ''
    yield '## 混合窗口与冷读（延迟均为 P95 ms）'
    yield 'CPU 为进程 ticks，内存为 100 ms 采样最高 RSS（字节），应用含夹具。路由只计选路快照写入。'
    yield ''
    yield '|轮/候选|秒|中转/终态/工作台/生成|SQL|SQL/s|准备|往返|发送/接收/合计|应用 CPU/RSS|MySQL CPU/RSS|开始/路由/终态|超限或缺口|'
    yield '|---|---:|---|---:|---:|---:|---:|---|---|---|---|---|'
    for r in traffic['results']:
        yield (f"|{r['round']}/{r['name']}|{r['seconds']:.3f}|{r['relay']}/{r['terminal']}/{r['workspace']}/{r['generated']}|"
               f"{r['sql']}|{r['sql']/r['seconds']:.3f}|{r['prepare']}|{r['turns']}|{r['sent']}/{r['received']}/{r['mixed']}|"
               f"{r['app_ticks'] or '?'}/{r['app_rss'] or '?'}|{r['mysql_ticks'] or '?'}/{r['mysql_rss'] or '?'}|"
               f"{r['start_ms']:.3f}/{r['route_ms']:.3f}/{r['finish_ms']:.3f}|{', '.join(r['over']+r['gaps']) or '-'}|")
    yield ''
    yield '|轮/候选|冷读|完成|SQL|往返|发送/接收/合计|P95 ms|'
    yield '|---|---|---:|---:|---:|---|---:|'
    for r in traffic['results']:
        for scene in ('history', 'page200'):
            yield (f"|{r['round']}/{r['name']}|{scene}|{traffic['parameters']['cold_pairs']}|{r[scene+'_sql']}|"
                   f"{r[scene+'_turns']}|{r[scene+'_sent']}/{r[scene+'_received']}/{r[scene]}|{r[scene+'_ms']:.3f}|")
    yield ''
    yield '混合窗回退和重试已计入原总量，以下仅列出现的标签；没有记录不代表故障无成本。'
    for r in traffic['results']:
        for label, c in r['extra'].items():
            yield (f"- {r['round']}/{r['name']} {label}：SQL {c['SQL']}，往返 {c['Turns']}，"
                   f"发送/接收 {c['Sent']}/{c['Received']} 字节。")
    yield ''
    yield '## 两节点连接（混合窗统计与另测申请探针）'
    yield ''
    yield '|轮/候选|节点/池|池上限/双节点上限|新建/退出|末端在用/空闲|等待次数/总 ms|业务申请数/P95 ms|工作锁 P95 ms|串行/压力探针 P95 ms|'
    yield '|---|---|---:|---|---|---|---|---|---|'
    for r in traffic['results']:
        for pool in r['pools']:
            business = '?' if pool['business_ms'] is None else f"{pool['business_ms']:.4f}"
            work = '-' if pool['work_ms'] is None else f"{pool['work_ms']:.4f}"
            yield (f"|{r['round']}/{r['name']}|{pool['node']}/{pool['pool']}|{pool['limit'] or '不限'}/{r['open_budget'] or '不限'}|"
                   f"{pool['created']}/{pool['closed']}|{pool['active']}/{pool['idle']}|"
                   f"{pool['wait_count']}/{pool['wait_ms']:.3f}|{pool['requests']}/{business}|{work}|"
                   f"{pool['normal_ms']:.3f}/{pool['pressure_ms']:.3f}|")


def delta(metric):
    if metric['status'] == 'unknown':
        return '?'
    return f"{metric['after']/metric['before']-1:+.2%}" + ('!' if metric['status'] == 'over' else '')
