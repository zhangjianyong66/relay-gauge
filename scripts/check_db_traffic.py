"""从隔离回放的 JSON 报告复核证据，按需生成 Markdown 摘要。"""

import argparse
from collections import Counter
import json
import math
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import db_traffic
from check_mysql_faults import verify_self_tests
from test_manifest import TRAFFIC_CALIBRATIONS, TRAFFIC_GO_PACKAGE, TRAFFIC_VIEWS, TRAFFIC_WINDOW


REQUIRED_TRAFFIC_TESTS = {
    'test_resume_cannot_replace_interrupted_business_result',
    'test_resume_cannot_erase_failed_go_window', 'test_resume_requires_confirmed_cleanup_for_every_batch',
    'test_incomplete_metering_requires_new_sample', 'test_same_commit_or_build_is_only_a_baseline',
    'test_go_evidence_belongs_to_the_exact_attempt', 'test_pool_coverage_matches_work_assigned_to_each_node',
    'test_invalid_work_types_rejected_even_in_discarded_attempts', 'test_report_requires_consistent_stages_and_self_tests',
}

CONTRACT_TESTS = {
    'test_report_binds_billing_contract_to_each_build',
    'test_no_billing_resume_preserves_contract_for_discarded_and_retained_attempts',
    'test_legacy_reports_still_require_p0_billing',
    'test_no_billing_failure_cannot_be_resampled_or_erased_on_resume',
}


VIEW_TESTS = {
    'test_views_resume_rechecks_discarded_business_and_meter_coverage',
    'test_views_build_uses_candidate_source_without_rewriting_baseline',
    'test_page_window_must_use_the_shared_fixture', 'test_page_thresholds_cannot_offset_each_other',
    'test_views_never_enter_the_weighted_schedule', 'test_page_work_is_independent_of_billing_and_progress_contracts',
    'test_traffic_modes_are_exclusive_at_collection_and_verification',
    'test_views_require_complete_timed_business_and_separate_verification',
    'test_view_report_with_node_contracts_uses_only_page_trajectories',
}


def verify_manifest(traffic, parallel, views=False):
    if traffic.get('mixed_only') or 'waves' in traffic:
        raise ValueError('混合短窗或单次读取不能用于配对回放核验')
    smoke = traffic['smoke']
    protocol = traffic['parameters'].get('protocol')
    workbench = not views and isinstance(traffic.get('contracts'), dict) and 'workbench' in traffic['contracts'].values()
    if (type(protocol) is not int or protocol not in ((4,) if views else (2, 3)) or type(smoke) is not bool
            or type(traffic['paired_versions']) is not bool or type(traffic['dirty']) is not bool
            or (traffic['dirty'] and not smoke) or type(parallel) is not int or parallel not in (1, 2, 4, 8)
            or not db_traffic.same_record(traffic['parameters'], db_traffic.parameters(
                smoke, parallel, protocol=protocol, views=views, workbench=workbench))
            or not re.fullmatch('[0-9a-f]{64}', traffic['runner'])):
        raise ValueError('版本或排程异常')
    for name, size in [('commits', 40), ('builds', 64), ('fixtures', 64)]:
        values = traffic[name]
        if (set(values) != {'A', 'B'} or not all(re.fullmatch('[0-9a-f]{%d}' % size, value) for value in values.values())
                or (not traffic['paired_versions'] and values['A'] != values['B'])):
            raise ValueError('版本标识不完整')
    if views:
        clients = traffic['page_clients']
        if (not re.fullmatch('[0-9a-f]{64}', traffic['page_fixture']) or set(clients) != {'A', 'B'}
                or any(not isinstance(value, dict) or set(value) != {'Client', 'Overview', 'History'}
                       or value['Client'] not in ('state', 'workbench') or value['Overview'] not in ('legacy', 'live')
                       or value['History'] not in ('legacy', 'paged') for value in clients.values())
                or (clients['A'] != clients['B'] and (traffic['builds']['A'] == traffic['builds']['B']
                    or (not traffic['dirty'] and traffic['commits']['A'] == traffic['commits']['B'])))):
            raise ValueError('页面夹具或客户端异常')
    elif 'page_clients' in traffic or 'page_fixture' in traffic:
        raise ValueError('页面专项不能替代整体回放')
    if protocol == 2:
        if 'contracts' in traffic:
            raise ValueError('旧协议不允许指定工作量契约')
        return
    contracts = db_traffic.build_contracts(traffic['fixtures'])
    if traffic.get('contracts') != contracts:
        raise ValueError('构建工作量契约与夹具不符')
    if contracts['A'] != contracts['B'] and (traffic['builds']['A'] == traffic['builds']['B']
            or (not traffic['dirty'] and traffic['commits']['A'] == traffic['commits']['B'])):
        raise ValueError('同一构建或源码的工作量契约不一致')


def verify_attempts(traffic):
    smoke = traffic['smoke']
    plan = list(db_traffic.schedule(smoke, views=traffic['parameters']['protocol'] == 4))
    if not isinstance(traffic['windows'], list) or len(traffic['windows']) != len(plan):
        raise ValueError('窗口数异常')
    if not isinstance(traffic['discarded'], list) or not all(isinstance(item, dict) for item in traffic['discarded']):
        raise ValueError('补采记录异常')
    retries = iter(traffic['discarded'])
    retry = next(retries, None)
    for slot, window in zip(plan, traffic['windows']):
        attempts = 0
        contract = db_traffic.contract_for(traffic, slot[2])
        client = db_traffic.page_client(traffic, slot[2])
        while retry is not None and (retry['scenario'], retry['pair'], retry['arm']) == slot:
            attempts += 1
            if (attempts > db_traffic.MAX_RETRIES or not retry['gaps'] or db_traffic.validate_work(retry, smoke, contract, client)
                    or not db_traffic.same_record(db_traffic.measure(retry, *slot, smoke), retry)):
                raise ValueError('非法补采')
            yield db_traffic.evidence(retry, attempts)
            retry = next(retries, None)
        if window['gaps'] or not db_traffic.same_record(db_traffic.measure(window, *slot, smoke), window):
            raise ValueError('窗口缺失或计量不一致')
        yield db_traffic.evidence(window, attempts + 1)
    if retry is not None:
        raise ValueError('排程外补采')


def verify_stages(report):
    passed = report.get('orchestrator_passed')
    try:
        verify_self_tests(passed)
    except RuntimeError as error:
        raise ValueError('编排器自测不完整') from error
    tests = REQUIRED_TRAFFIC_TESTS
    traffic = report['traffic']
    protocol = traffic['parameters']['protocol']
    if protocol in (3, 4):
        tests = tests | CONTRACT_TESTS
    if protocol == 4:
        tests = tests | VIEW_TESTS
    elif protocol == 3 and 'workbench' in traffic['contracts'].values():
        tests = tests | {'test_weighted_report_binds_workbench_trajectory_only_to_new_fixture',
                         'test_workbench_trajectory_preserves_viewing_and_both_scope_guards'}
    if (type(report.get('orchestrator_count')) is not int or report['orchestrator_count'] != len(passed)
            or len(set(passed)) != len(passed) or not tests.issubset(passed)):
        raise ValueError('编排器自测计数或覆盖不完整')
    names = [stage['name'] for stage in report['stages']]
    required = {'orchestrator', 'orchestrator_tests', 'mysql_lifecycle', 'mysql_startup', 'db_traffic', 'mysql_cleanup'}
    if (report['mode'] != 'db-traffic' or report['status'] != 'pass' or report['cleanup'] != 'pass'
            or not required.issubset(names) or len(names) != len(set(names))
            or any(stage['status'] != 'pass' for stage in report['stages'])):
        raise ValueError('回放或清理不完整')


def verify_batches(traffic, storage, smoke):
    attempts = len(traffic['windows']) + len(traffic['discarded'])
    if (traffic['storage'] not in ('tmpfs', '磁盘') or traffic['storage'] != storage
            or type(traffic['interpolate']) is not bool or type(traffic['restored_attempts']) is not int
            or not 0 <= traffic['restored_attempts'] <= attempts):
        raise ValueError('回放参数或恢复次数异常')
    batches = traffic['batches']
    if not isinstance(batches, list) or not batches:
        raise ValueError('缺少批次记录')
    previous = 0
    for batch in batches[:-1]:
        if (not db_traffic.resumable_batch(batch) or not previous <= batch['attempts'] <= attempts
                or (batch['status'] == 'pass' and batch['attempts'] != attempts)):
            raise ValueError('历史批次或清理不完整')
        previous = batch['attempts']
    final = dict(status='pass', attempts=attempts, cleanup='pass')
    if previous != traffic['restored_attempts'] or not db_traffic.same_record(batches[-1], final):
        raise ValueError('批次与恢复次数不匹配')
    if smoke and (not traffic['smoke'] or len(batches) != 1):
        raise ValueError('缺少新鲜短窗')


def verify_runs(traffic, runs):
    builds = 'AB' if traffic['paired_versions'] else 'B'
    expected = [(build, test, None) for build in builds for test in TRAFFIC_CALIBRATIONS]
    test = TRAFFIC_VIEWS if traffic['parameters']['protocol'] == 4 else TRAFFIC_WINDOW
    expected.extend((item['arm'] if traffic['paired_versions'] else 'B', test, item)
                    for item in verify_attempts(traffic))
    actual = [(run['build'], run['test'], run.get('window')) for run in runs]
    if not db_traffic.same_record(actual, expected):
        raise ValueError('缺少校准或窗口执行证据')
    verify_go_runs(runs)


def verify_go_runs(runs):
    for run in runs:
        test = TRAFFIC_GO_PACKAGE + '/' + run['test']
        phases = [run['phases'].get(name) for name in ('create_database', 'drop_database', 'drop_user')]
        if (run['tests'][test]['status'] != 'pass'
                or [(stage['name'], stage['status']) for stage in run['stages']] != [('go_tests', 'pass')]
                or not all(type(value) in (int, float) and math.isfinite(value) and value >= 0 for value in phases)
                or any(result['status'] != 'pass' for result in run['tests'].values())):
            raise ValueError('Go 实测证据不完整')


def verify_report(report, smoke=False, *, views=False):
    traffic = report['traffic']
    verify_manifest(traffic, report['parallel'], views)
    verify_stages(report)
    verify_batches(traffic, report['mysql_storage'], smoke)
    verify_runs(traffic, report['go_runs'])
    checked = dict(traffic, errors=[])
    verdict = db_traffic.evaluate(checked)
    if (checked['errors'] or traffic['errors'] != [] or verdict != traffic['verdict']
            or any(not db_traffic.same_record(checked[key], traffic[key]) for key in ('comparisons', 'write_p95_ms'))):
        raise ValueError('业务、贡献表或流量判定异常')


def markdown(traffic):
    yield '# 数据库流量回放'
    yield ''
    kind = '短窗诊断' if traffic['smoke'] else '正式回放'
    yield f"{kind}：{traffic['verdict']}。{db_traffic.attempt_summary(traffic, verified=True)}。"
    yield db_traffic.contract_summary(traffic)
    for arm in 'AB':
        yield f"- {arm}：`{traffic['commits'][arm]}`，构建 `{traffic['builds'][arm]}`"
    if traffic['dirty']:
        yield 'B 含未提交改动，提交号仅标识起点。'
    yield ''
    yield '| 场景 | 组 | 秒 | SQL/s | 发 B | 收 B | 双向 B |'
    yield '| --- | --- | ---: | ---: | ---: | ---: | ---: |'
    views = traffic['parameters']['protocol'] == 4
    for scenario in (db_traffic.VIEW_TARGETS if views else (*db_traffic.SCENARIOS, 'overall')):
        label = db_traffic.VIEW_LABELS.get(scenario, scenario)
        for arm in 'AB':
            summary = traffic['comparisons'][scenario][arm]
            counts = summary['measured']
            yield (f"| {label} | {arm} | {summary['seconds']:.3f} | {summary['sql_per_second']:.3f} | "
                   f"{counts['Sent']} | {counts['Received']} | {summary['bytes']} |")
    if views:
        yield ''
        for line in db_traffic.page_lines(traffic):
            yield '- ' + line
        yield ''
        yield '仅限独立页面回放；短窗和同版基线不能证明降幅。'
        return
    for metric, label in [('SQL', 'SQL 次数'), ('bytes', '双向字节')]:
        yield ''
        yield f'| 组 | 业务 | {label} | 贡献 |'
        yield '| --- | --- | ---: | ---: |'
        for arm in 'AB':
            totals = Counter()
            for row in traffic['comparisons']['overall'][arm]['by_sql']:
                if not re.fullmatch('[a-z_]+', row['business']):
                    raise ValueError('无效业务标签')
                totals[row['business']] += row[metric]
            total = sum(totals.values())
            for name, count in totals.most_common():
                yield f'| {arm} | {name} | {count} | {count / total:.2%} |'
    yield ''
    yield '仅限隔离回放；短窗和同版基线均不能证明优化收益或线上表现。'


def metric(value):
    if type(value) in (int, float) and math.isfinite(value) and value >= 0:
        return str(value)
    return '?'


def diagnose_window(window, smoke, contract, client=None):
    errors = list(dict.fromkeys(window['gaps'] + db_traffic.validate_work(window, smoke, contract, client)))
    if not any(name in ('nodes', 'checks') or name.endswith('.row') for name in errors):
        observed = Counter(window['total'])
        observed.update({key: window['Checks'][key] for key in db_traffic.COUNTS})
        for name, delta in db_traffic.gaps(window['Before'], window['After'], observed).items():
            errors[errors.index(name)] = f'{name}={delta:+d}' if delta is not None else f'{name}=?'
    work = window['Work']
    counts = [work['Relay'].get('Started'), work.get('Terminal'), work.get('Queued'), work.get('Matched')]
    calls = ''
    if contract != 'p0':
        values = [window[phase].get('BillingCalls') for phase in ('Warmup', 'Work')]
        calls = ' 主动调用(预热/采样) ' + '/'.join(str(n) if db_traffic.nonnegative(n) else '?' for n in values)
    if client:
        page = work.get('Page') or {}
        counts = '/'.join(metric(page.get(key)) for key in ('Home', 'Groups', 'Rankings', 'Lists', 'Channels'))
        return (f"{','.join(errors) or '-'} {metric(window['Seconds'])}s 首页/分组/排名/请求/渠道 {counts} "
                f"生成/在途/展示 {metric(work.get('Generated'))}/{metric(page.get('Progress'))}/{metric(page.get('Visible'))} "
                f"积压 {metric(work.get('BacklogAtStop'))}→{metric(work.get('BacklogAfter'))}{calls} "
                f"轮次 P95(ms) {metric(work['Workspace'].get('P95MS'))}")
    latency = '/'.join(metric(work[name].get('P95MS')) for name in db_traffic.WRITES)
    return (f"{','.join(errors) or '-'} {metric(window['Seconds'])}s 排空 {metric(work.get('DrainMS'))}ms "
            f"积压 {metric(work.get('BacklogAtStop'))}→{metric(work.get('BacklogAfter'))} "
            f"中转/终态/入队/匹配 {'/'.join(map(metric, counts))}{calls} 写入P95(ms) {latency}")


def diagnose(report):
    print('仅诊断，不核验回放证据')
    for key in ('status', 'cleanup'):
        value = report.get(key)
        print(key, value if value in ('pass', 'fail', 'interrupted', 'not_started') else '?')
    runs = report.get('go_runs')
    if runs:
        test = runs[-1].get('test')
        if test in TRAFFIC_CALIBRATIONS:
            print('最后执行：校准', test)
        elif test in (TRAFFIC_WINDOW, TRAFFIC_VIEWS):
            print('最后执行：采样')
    traffic = report.get('traffic', {})
    if not traffic.get('windows') and not traffic.get('discarded'):
        print('无窗口记录')
        return
    print(db_traffic.attempt_summary(traffic, verified=False))
    smoke = traffic['smoke']
    slots = set(db_traffic.schedule(smoke, views=traffic['parameters']['protocol'] == 4))
    attempts = Counter()
    for label, key in [('废弃', 'discarded'), ('记录', 'windows')]:
        for raw in traffic[key]:
            slot = scenario, pair, arm = raw['scenario'], raw['pair'], raw['arm']
            if not db_traffic.nonnegative(pair) or slot not in slots:
                raise ValueError('排程外记录')
            attempts[slot] += 1
            window = db_traffic.measure(raw, *slot, smoke)
            print(f'{label} {scenario}.{pair}.{arm} #{attempts[slot]}',
                  diagnose_window(window, smoke, db_traffic.contract_for(traffic, arm), db_traffic.page_client(traffic, arm)))


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    parser.add_argument('report', type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--pools', action='store_true', help='只核验连接策略专项')
    mode.add_argument('--reads', action='store_true', help='只核验单次读取专项')
    parser.add_argument('--smoke', action='store_true', help='要求本次从头执行短窗')
    mode.add_argument('--views', action='store_true', help='仅核验独立页面专项，不接受加权回放')
    parser.add_argument('--markdown', type=Path, help='将核验通过的摘要写入新文件')
    parser.add_argument('--diagnose', action='store_true', help='只读诊断尝试和计量差，不作核验，返回非零')
    args = parser.parse_args()
    if args.diagnose and (args.pools or args.reads or args.smoke or args.markdown):
        parser.error('--diagnose 不能与 --pools、--reads、--smoke 或 --markdown 一起使用')
    try:
        report = json.loads(args.report.read_bytes())
        if args.diagnose:
            diagnose(report)
            sys.exit(1)
        render = markdown
        if args.pools or args.reads:
            if args.pools:
                import db_traffic_pools as experiment
            else:
                import db_traffic_reads as experiment
            experiment.verify_report(report, args.smoke)
            render = experiment.markdown
        else:
            verify_report(report, args.smoke, views=args.views)
        if args.markdown:
            text = '\n'.join(render(report['traffic'])) + '\n'
            with args.markdown.open('x', encoding='utf-8') as output:
                output.write(text)
    except (OSError, ValueError, KeyError, TypeError, ArithmeticError, AttributeError):
        sys.exit('流量报告核验或写入失败，请核对版本、窗口、业务、执行证据及文件路径')
    if args.pools:
        print('连接策略证据完整，判定：', report['traffic']['verdict'])
        return
    if args.reads:
        print('读取证据完整，判定：', report['traffic']['verdict'])
        if not args.smoke and any(row['failures'] for row in report['traffic']['results']):
            sys.exit(1)
        return
    print(db_traffic.attempt_summary(report['traffic'], verified=True))
    print('回放证据完整，流量判定：', report['traffic']['verdict'])


if __name__ == '__main__':
    main()
