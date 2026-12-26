"""隔离的业务读取矩阵；采集和离线核验共用同一份预算。"""

from collections import defaultdict
import json
from pathlib import Path
import re
import tempfile

import check_db_traffic
import db_traffic
from test_manifest import TRAFFIC_CALIBRATIONS, TRAFFIC_GO_PACKAGE, TRAFFIC_READS

SCENES = ('overview', 'trend', 'ranking', 'today', 'history', 'page200', 'channels', 'scopes', 'detail',
          'groups', 'works', 'unchanged', 'progress', 'all')
PHASES = ('cold', 'hot')
UNTESTED = ['下钻、翻页和迟到终态重载', '权限差异（仅验证登录与未登录）',
            '浏览器点击到可见、同轮去重和手动刷新失效', '真实缓存命中、容量和淘汰', '并发合并证明和逐请求字节归属', '特殊大字段和自定义超长范围', '真实网络与部署']

# key: (双向字节上限, 后端 P95 毫秒上限)。KB 按 1000 字节。
BUDGETS = {
    'unchanged': (5000, 100), 'progress': (10000, None), 'overview': (30000, 200),
    'today': (100000, 300), 'history': (30000, 200), 'channels': (50000, 300),
    'groups': (100000, 300), 'ranking': (200000, 350), 'detail': (50000, 200), 'all': (None, 1500),
}


def summarize(scene, size, users, phase, waves):
    limit, ms = BUDGETS.get(scene, (None, None))
    durations = sorted(ns for wave in waves for ns in wave['NS'])
    # Like ranking_bench_test.go, separate the first single-user cold read.
    p95_samples = (sorted(wave['NS'][0] for wave in waves[1:])
                   if scene == 'ranking' and phase == 'cold' and users == 1 and len(waves) > 1 else durations)
    p95 = p95_samples[(95 * len(p95_samples) - 1) // 100]
    counts = [wave['Counts'] for wave in waves]
    volumes = [row['Sent'] + row['Received'] for row in counts]
    zero_ns = sorted(ns for wave, volume in zip(waves, volumes) if not volume for ns in wave['NS'])
    reads = [sum(row['SQL'] for row in (wave.get('Rows') or []) if row['Kind'] == 'read') for wave in waves]
    first = max(waves[0]['NS']) if scene == 'ranking' and phase == 'cold' else None
    failures = []
    # 并发波不能按 SQL 或用户数分摊后宣称每笔达标，只能检出整波超限。
    if limit is not None and max(volumes) > limit * users:
        failures.append('bytes')
    if ms is not None and p95 > ms * 1_000_000:
        failures.append('p95')
    if first is not None and first > 350_000_000:
        failures.append('first')
    return dict(scene=scene, history=size, users=users, phase=phase, samples=len(durations), p95_samples=len(p95_samples),
                sql=sum(row['SQL'] for row in counts), max_wave_reads=max(reads), bytes=sum(volumes),
                max_wave_bytes=max(volumes), zero_db_p95_ns=zero_ns[(95 * len(zero_ns) - 1) // 100] if zero_ns else None,
                zero_db_waves=volumes.count(0), waves=len(waves), first_ns=first, p95_ns=p95, failures=failures)


def sizes(smoke):
    return {200: 40} if smoke else {16000: 40, 100000: 400, 1000000: 1000}


def levels(smoke):
    return [1, 5] if smoke else [1, 5, 10, 50]


def parameters(smoke, parallel):
    return dict(protocol='reads-2', parallel=parallel, interpolate=True, ranking_summary=True,
                fixtures=[[size, works] for size, works in sizes(smoke).items()], users=levels(smoke),
                budgets={key: list(value) for key, value in BUDGETS.items()})


def plan(smoke):
    for size, works in sizes(smoke).items():
        for scene in SCENES:
            for users in levels(smoke):
                pairs = 31 if scene == 'ranking' and users == 1 else (20 + users - 1) // users
                for pair in range(1, 2 if smoke else pairs + 1):
                    for phase in PHASES:
                        parts = ['unchanged', 'config', 'filter', 'summary'] if scene == 'groups' else [scene]
                        yield dict(History=size, Works=works, Scene=scene, Users=users, Pair=pair, Phase=phase, Parts=parts)


def scale_failure(scene, small, large):
    return scene in ('overview', 'trend', 'today', 'history', 'channels', 'ranking', 'groups', 'works') and large * 5 > small * 6


def wave_issues(wave, slot):
    users = slot['Users']
    if (not db_traffic.same_record(slot, {key: wave[key] for key in slot})
            or not isinstance(wave['NS'], list) or len(wave['NS']) != users
            or not all(type(ns) is int and ns > 0 for ns in wave['NS'])):
        raise ValueError('读取样本不完整或顺序错误')
    rows = wave['Rows'] if wave['Rows'] is not None else []
    total = wave['Counts']
    if (not isinstance(rows, list) or set(total) != set(db_traffic.COUNTS)
            or any(not db_traffic.nonnegative(item[key]) for item in [total, *rows] for key in db_traffic.COUNTS)
            or any(row['Pool'] not in ('main', 'ranking') for row in rows)):
        raise ValueError('读取计量字段错误')
    issues = []
    if (any(sum(row[key] for row in rows) != total[key] for key in db_traffic.COUNTS)
            or db_traffic.gaps(wave['Before'], wave['After'], total)):
        issues.append('meter')
    pool = 'ranking' if slot['Scene'] == 'ranking' else 'main'
    may_hit = slot['Phase'] == 'hot' and slot['Scene'] in (
        'overview', 'trend', 'today', 'all', 'history', 'page200', 'channels')
    if (not may_hit or total['SQL']) and not any(
            row['Pool'] == pool and row['Kind'] == 'read' and row['SQL'] and row['Sent'] and row['Received'] for row in rows):
        issues.append('pool')
    if not total['SQL'] and any(total.values()):
        issues.append('unexpected_traffic')
    if (not db_traffic.nonnegative(wave['Matched']) or wave['Matched'] != users
            or not db_traffic.nonnegative(wave['HTTPFailures']) or wave['HTTPFailures']
            or wave['UnauthorizedDenied'] is not True or total['Failed']):
        issues.append('business')
    return issues


def evaluate(waves, smoke):
    slots = list(plan(smoke))
    if not isinstance(waves, list) or len(waves) != len(slots):
        raise ValueError('缺少读取矩阵样本')
    groups = defaultdict(list)
    errors = []
    for index, (wave, slot) in enumerate(zip(waves, slots)):
        for issue in wave_issues(wave, slot):
            errors.append(dict(index=index, issue=issue))
        groups[slot['Scene'], slot['History'], slot['Users'], slot['Phase']].append(wave)
    results = {key: summarize(*key, values) for key, values in groups.items()}
    for (scene, size, users, phase), row in results.items():
        # Compare like-for-like bursts. This is a diagnostic, not a proof of
        # singleflight: requests may complete before all peers enter the handler.
        row['above_single_reads'] = None
        if users > 1 and scene != 'scopes':
            row['above_single_reads'] = row['max_wave_reads'] > results[scene, size, 1, phase]['max_wave_reads']
        if size == 1000000:
            base = results[scene, 16000, users, phase]
            if scale_failure(scene, base['bytes'], row['bytes']):
                row['failures'].append('scale')
    if any(error['issue'] == 'business' for error in errors):
        verdict = '业务失败'
    elif errors or smoke:
        verdict = '不可判定'
    elif any(row['failures'] for row in results.values()):
        verdict = '读取专项未达标'
    else:
        verdict = '已测路径未超限（存在未覆盖项）'
    return dict(results=list(results.values()), errors=errors, verdict=verdict, untested=UNTESTED)


def verify_report(report, smoke):
    traffic = report['traffic']
    if (traffic['parameters'].get('protocol') != 'reads-2'
            or any(key in traffic for key in ('windows', 'discarded', 'page_clients', 'page_fixture', 'contracts', 'mixed_only'))):
        raise ValueError('读取专项不能混用配对回放证据')
    check_db_traffic.verify_stages(report)
    if (traffic['smoke'] is not smoke or type(traffic['dirty']) is not bool or traffic['dirty'] and not smoke
            or report['baseline'] is not None or report['commit'] != traffic['commit']
            or not re.fullmatch('[0-9a-f]{40}', traffic['commit'])
            or not all(re.fullmatch('[0-9a-f]{64}', traffic[key]) for key in ('build', 'fixture', 'runner'))
            or report['mysql_identity'] != 'pass' or report['mysql_inventory'] != 'pass'
            or report['mysql_storage'] not in ('tmpfs', '磁盘') or type(report['parallel']) is not int
            or report['parallel'] not in (1, 2, 4, 8)
            or not db_traffic.same_record(traffic['parameters'], parameters(smoke, report['parallel']))
            or not {'test_reads_cannot_replace_paired_traffic', 'test_reads_budgets_use_entire_wave_and_nearest_rank',
                    'test_reads_scale_and_coverage_are_not_averaged', 'test_reads_verify_complete_raw_evidence'
                    }.issubset(report['orchestrator_passed'])):
        raise ValueError('读取专项版本、参数或执行证据不完整')
    waves = traffic['waves']
    checked = evaluate(waves, smoke)
    if checked['errors'] or not db_traffic.same_record(checked, {key: traffic[key] for key in checked}):
        raise ValueError('读取业务、计量或判定不符')
    runs = report['go_runs']
    check_db_traffic.verify_go_runs(runs)
    expected = [(test, None) for test in TRAFFIC_CALIBRATIONS]
    for size in sizes(smoke):
        batch = [wave for wave in waves if wave['History'] == size]
        expected.append((TRAFFIC_READS, dict(history=size, sha256=db_traffic.checksum(batch))))
    if not db_traffic.same_record([(run['test'], run.get('reads')) for run in runs], expected):
        raise ValueError('读取专项缺少校准或样本与执行不符')
    for run in runs:
        test = TRAFFIC_GO_PACKAGE + '/' + run['test']
        if (run['build'] != 'B' or type(run['go_exit']) is not int or run['go_exit'] != 0
                or run['go_started'] != [test] or run['go_packages'] != {TRAFFIC_GO_PACKAGE: 'pass'}
                or type(run['go_parallel']) is not int or run['go_parallel'] != report['parallel']):
            raise ValueError('读取专项 Go 结果不完整')


def run(args, env, report, invoke, frozen, database):
    traffic = report['traffic'] = dict(smoke=args.smoke, dirty=frozen['dirty'], commit=frozen['commits']['B'],
                                       parameters=parameters(args.smoke, args.parallel), waves=[], verdict='不可判定')
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        binary = db_traffic.build(root, env, args, frozen)['B']
        source = Path('.') if args.smoke else root / 'source-B'
        fixture = db_traffic.digest_files(source / name for name in (
            'internal/relaygauge/db_traffic_reads_test.go', 'internal/relaygauge/db_traffic_reads_fixture_test.go',
            'internal/relaygauge/db_traffic_test.go', 'deploy/ranking-install.sql'))
        traffic.update(build=frozen['builds']['B'], runner=frozen['runner'], fixture=fixture)
        with database:
            for test in TRAFFIC_CALIBRATIONS:
                invoke(binary, env, test)
            for size in sizes(args.smoke):
                print('业务读取历史笔数：', size, flush=True)
                output = invoke(binary, dict(env, RELAYGAUGE_TEST_TRAFFIC_READS=str(size)), TRAFFIC_READS,
                                cwd=source / db_traffic.TRAFFIC_PACKAGE)
                waves = [json.loads(line.split('DB_READ ', 1)[1]) for line in output.splitlines() if 'DB_READ ' in line]
                report['go_runs'][-1]['reads'] = dict(history=size, sha256=db_traffic.checksum(waves))
                traffic['waves'].extend(waves)
            traffic.update(evaluate(traffic['waves'], args.smoke))
            if traffic['errors']:
                raise RuntimeError('读取业务或计量失败，详见 traffic.errors 及对应原始波次')
    print('读取波次：', len(traffic['waves']), '未覆盖：', '、'.join(traffic['untested']))


def markdown(traffic):
    yield '# 数据库业务读取专项'
    yield ''
    yield f"{traffic['commit']} · {traffic['verdict']}。热读为同会话立即复读，零数据库字节波次单列。"
    yield '未覆盖：' + '、'.join(traffic['untested']) + '。'
    yield '并发波按总字节检出超限，不分摊；读 SQL 峰值带 * 表示高于同条件单人峰值，仅作诊断。'
    yield ''
    yield '|场景|历史|人数|阶段|样本/P95 样本|SQL|读 SQL 峰值|总字节|最大波字节|零字节波/全部|零字节 P95 ms|首波最慢 ms|P95 ms|超限项|'
    yield '|---|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|'
    for row in traffic['results']:
        read_mark = '*' if row['above_single_reads'] else ''
        zero = '-' if row['zero_db_p95_ns'] is None else f"{row['zero_db_p95_ns']/1e6:.3f}"
        first = '-' if row['first_ns'] is None else f"{row['first_ns']/1e6:.3f}"
        yield (f"|{row['scene']}|{row['history']}|{row['users']}|{row['phase']}|{row['samples']}/{row['p95_samples']}|{row['sql']}|"
               f"{row['max_wave_reads']}{read_mark}|{row['bytes']}|{row['max_wave_bytes']}|"
               f"{row['zero_db_waves']}/{row['waves']}|{zero}|{first}|"
               f"{row['p95_ns']/1e6:.3f}|{', '.join(row['failures']) or '-'}|")
