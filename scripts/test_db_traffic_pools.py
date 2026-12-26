"""连接对照专项的排程、归因及离线证据。"""

import unittest


class PoolTrafficTests(unittest.TestCase):
    def test_pools_change_one_axis_and_reverse_each_round(self):
        import db_traffic_pools as pools
        plan = list(pools.plan(False))
        first = [slot for slot in plan if slot['Round'] == 1]
        by_name = {slot['Name']: slot['Policy'] for slot in first}
        self.assertEqual(len(plan), len(by_name) * 5)
        self.assertEqual([slot['Name'] for slot in plan if slot['Round'] == 2], list(reversed(by_name)))
        changes = set()
        for slot in first:
            name = slot['Name']
            base = slot['Base']
            if name == 'B':
                self.assertIsNone(base)
                continue
            self.assertEqual(base, 'E' if name == 'F' else 'B')
            changed = [(k, v) for k, v in by_name[name].items() if v != by_name[base][k]]
            if name == 'G':
                self.assertEqual(changed, [])  # repeat the retained default, not a sum of reductions
            else:
                self.assertEqual(len(changed), 1)
                changes.update(changed)
        self.assertEqual(changes, {('Interpolate', False), ('Selective', True), ('CompressMain', True),
                                   ('MainOpen', 16), ('MainOpen', 32), ('MainOpen', 64),
                                   ('MainIdle', 4), ('MainIdle', 8), ('MainIdle', 16),
                                   ('RankingOpen', 8), ('RankingIdle', 4),
                                   ('IdleMinutes', 5), ('IdleMinutes', 15),
                                   ('LifeMinutes', 30), ('LifeMinutes', 60)})
        self.assertEqual([s['Name'] for s in pools.plan(True)], ['B', 'C', 'D-M16', 'E', 'F', 'G'])

    def test_pools_compare_complete_pairs_without_offset(self):
        import db_traffic_pools as pools
        # Two rounds of very different sizes. Reductions must use totals;
        # the smaller round's terminal regression cannot be averaged away.
        baseline = [dict(mixed=900, page200=90, finish_ms=100, app_ticks=20),
                    dict(mixed=100, page200=10, finish_ms=100, app_ticks=0)]
        candidate = [dict(mixed=800, page200=60, finish_ms=105, app_ticks=23),
                     dict(mixed=100, page200=11, finish_ms=106, app_ticks=1)]
        checks = pools.compare('E', baseline, candidate)
        self.assertEqual(checks['mixed'], dict(before=1000, after=900, limit=-10, status='within'))
        self.assertEqual(checks['page200'], dict(before=100, after=71, limit=-30, status='over'))
        self.assertEqual(checks['finish_ms']['status'], 'over')
        self.assertEqual(checks['app_ticks']['status'], 'unknown')
        self.assertEqual(checks['mysql_rss']['status'], 'unknown')
        self.assertIsNone(pools.compare('D-M16', baseline, candidate)['mixed']['limit'])
        self.assertIsNone(pools.compare('F', baseline, candidate)['page200']['limit'])

    def test_pools_validate_mixed_reads_waits_and_resources(self):
        import db_traffic_pools as pools
        from unittest.mock import patch
        samples = [example(slot) for slot in pools.plan(True)]
        result = pools.evaluate(samples, True)
        self.assertEqual(result['verdict'], '不可判定')
        self.assertEqual(result['errors'], [])
        self.assertEqual(result['results'][0]['mixed'], 3000)
        self.assertEqual(result['results'][0]['turns'], 5)
        self.assertEqual(result['results'][0]['normal_ms'], 10)
        self.assertEqual(result['results'][0]['pressure_ms'], 100)
        self.assertEqual(result['results'][0]['page200'], 1200)
        self.assertIn('不扩大', result['recommendation'])
        sample = samples[3]
        mixed = sample['Mixed']['Nodes'][0]['Rows']
        for label in ('summary_fallback', 'pool_fallback', 'pool_summary_fallback', 'read_retry'):
            with patch.dict(mixed[0], Business=label):
                row = pools.evaluate(samples, True)['results'][3]
                self.assertEqual(row['extra'], {label: dict(SQL=1, Turns=1, Sent=200, Received=400)})
                self.assertIn(label, row['gaps'])
                self.assertEqual(row['mixed'], 3000)
        with patch.dict(sample['WaitNS'][1], clear=True, work=[1]):
            self.assertIn('wait.1.main', pools.evaluate(samples, True)['results'][3]['gaps'])
        with patch.dict(sample, MySQL=None):
            incomplete = pools.evaluate(samples, True)
            self.assertEqual(incomplete['comparisons'][2]['checks']['mysql_ticks']['status'], 'unknown')
            self.assertTrue(incomplete['results'][3]['gaps'])
        with patch.dict(sample['Pools'][1]['main'], NormalNS=[10_000_001] * 20):
            over = pools.evaluate(samples, True)
            self.assertIn('normal_ms', over['results'][3]['over'])
        for target, changes in ((sample['Reads'][2], dict(Matched=0)),
                                (sample['Reads'][2]['Rows'][0], dict(Pool='main')),
                                (mixed[1], dict(Kind='read')),
                                (mixed[2], dict(Business='other')),
                                (sample['Mixed']['Work'], dict(BillingCalls=1)),
                                (sample['Mixed']['Warmup']['FinishWrite'], dict(Errors=1)),
                                (sample['Mixed']['Nodes'][0]['Total'], dict(Turns=0)),
                                (sample['Mixed']['After'], dict(Sent=1)),
                                (sample['Pools'][0]['ranking'], dict(Compression=False)),
                                (sample, dict(ReadCompression=dict(main=True, ranking=True))),
                                (sample['Pools'][0]['main'], dict(PressureNS=[100])),
                                (sample['Policy'], dict(MainOpen=16))):
            with self.subTest(changes=changes), patch.dict(target, changes), self.assertRaises(ValueError):
                pools.evaluate(samples, True)
        with self.assertRaises(ValueError):
            pools.evaluate(samples[:-1], True)

    def test_pools_separate_checkout_from_work_session_and_synthetic_probes(self):
        import db_traffic_pools as pools
        from unittest.mock import patch
        samples = [example(slot, False) for slot in pools.plan(False)]
        samples[0]['WaitNS'][0]['main'] = [1] * 18 + [10_000_001, 900_000_000]
        result = pools.evaluate(samples, False)
        self.assertEqual(result['results'][0]['business_ms'], 10.000001)
        self.assertIn('business_ms', result['results'][0]['over'])
        self.assertEqual(result['results'][0]['work_ms'], 99)
        self.assertEqual(result['results'][0]['normal_ms'], 10)
        self.assertIsNone(result['results'][0]['open_budget'])
        self.assertEqual(result['results'][2]['open_budget'], 40)
        self.assertIn('证据不足', result['verdict'])
        self.assertIn('不扩大', result['recommendation'])
        for waits in ({'main': [1]}, {'ranking': [1], 'work': [1], 'unknown': [2]}, {'work': [1], 'main': [0]}):
            with patch.dict(samples[0], WaitNS=[waits, waits]), self.assertRaises(ValueError):
                pools.evaluate(samples, False)

    def test_pools_recompute_report_and_bind_each_execution(self):
        from contextlib import nullcontext, redirect_stdout
        from io import StringIO
        import json
        from types import SimpleNamespace
        from unittest.mock import patch
        import check_db_traffic
        from check_mysql_faults import REQUIRED_SELF_TESTS
        import db_traffic as db
        import db_traffic_pools as pools
        from test_manifest import TRAFFIC_GO_PACKAGE
        passed = sorted(REQUIRED_SELF_TESTS | check_db_traffic.REQUIRED_TRAFFIC_TESTS |
                        set(unittest.TestLoader().getTestCaseNames(PoolTrafficTests)))
        stages = [dict(name=name, status='pass') for name in ('orchestrator', 'orchestrator_tests', 'db_traffic',
                                                              'mysql_lifecycle', 'mysql_startup', 'mysql_cleanup')]
        report = dict(mode='db-traffic', baseline=None, commit='b'*40, status='pass', cleanup='pass',
                      mysql_storage='tmpfs', mysql_identity='pass', mysql_inventory='pass', parallel=8,
                      orchestrator_passed=passed, orchestrator_count=len(passed), stages=stages, go_runs=[])
        args = SimpleNamespace(smoke=True, parallel=8, views=False, baseline=None)
        frozen = dict(dirty=True, commits={'B': report['commit']}, builds={'B': 'a'*64}, runner='f'*64)
        plan = iter(pools.plan(True))

        def invoke(binary, env, test, **kwargs):
            name = TRAFFIC_GO_PACKAGE + '/' + test
            report['go_runs'].append(dict(build='B', test=test, go_exit=0, go_started=[name], go_parallel=8,
                                          go_packages={TRAFFIC_GO_PACKAGE: 'pass'}, tests={name: dict(status='pass')},
                                          phases=dict(create_database=1, drop_database=1, drop_user=1),
                                          stages=[dict(name='go_tests', status='pass')]))
            if test == 'TestDBTrafficPoolsMySQL':
                slot = next(plan)
                self.assertEqual(env['RELAYGAUGE_TEST_TRAFFIC_POOLS'], slot['Name'])
                self.assertEqual(env['RELAYGAUGE_DB_INTERPOLATE'], '0' if slot['Name'] == 'C' else '1')
                self.assertEqual(env['RELAYGAUGE_DB_MAIN_COMPRESS'], '1' if slot['Name'] == 'F' else '0')
                self.assertEqual(env['RELAYGAUGE_DB_BULK_COMPRESS'], 'selective' if slot['Name'] in ('E','F') else 'ranking')
                self.assertEqual(env.get('RELAYGAUGE_DB_MAIN_OPEN'), '16' if slot['Name'] == 'D-M16' else None)
                return 'DB_POOL ' + json.dumps(example(slot))
        with patch.object(db, 'build', return_value={'B': 'B'}), patch.object(db, 'digest_files', return_value='c'*64), redirect_stdout(StringIO()):
            pools.run(args, {}, report, invoke, frozen, nullcontext())
        pools.verify_report(report, True)
        traffic = report['traffic']
        text = '\n'.join(pools.markdown(traffic))
        for item in ('不可判定', '不扩大', 'D-M16', '压力', 'CPU', '往返', 'page200', '双节点上限', 'SQL/s', '回退', '应用 CPU 变化'):
            self.assertIn(item, text)
        for target, changes in ((traffic, dict(windows=[])), (traffic, dict(waves=[])), (report, dict(baseline='x')),
                                (report, dict(cleanup='fail')), (report, dict(go_runs=report['go_runs'][1:])),
                                (report['go_runs'][-1]['pools'], dict(sha256='1'*64)),
                                (traffic['samples'][0]['App'], dict(Ticks=14)), (traffic['results'][0], dict(turns=0)),
                                (traffic, dict(verdict='达标')), (traffic, dict(untested=[]))):
            with self.subTest(changes=list(changes)), patch.dict(target, changes), self.assertRaises(ValueError):
                pools.verify_report(report, True)
        with self.assertRaises(ValueError):
            pools.verify_report(report, False)


def example(slot, smoke=True):
    import db_traffic as db
    p = slot['Policy']
    policy = dict(MainCompress=p['CompressMain'], BulkCompress='selective' if p['Selective'] else 'ranking',
                  SummaryRead=True, SummaryWorker=True, IdleTime=p['IdleMinutes'] * 60_000_000_000,
                  Lifetime=p['LifeMinutes'] * 60_000_000_000,
                  **{k: p[k] for k in ('Interpolate', 'MainOpen', 'MainIdle', 'RankingOpen', 'RankingIdle')})

    def phase(seconds, history):
        work = db.expected('mixed', seconds, 'workbench')
        data = dict(Contract='workbench', BillingCalls=0, History=history, Terminal=work.relay, TerminalErrors=0,
                    Queued=0, Matched=0, Due=1, Generated=1, GenerationErrors=0, WatchMS=seconds*1000, Drained=True,
                    BacklogBefore=0, BacklogAtStop=0, BacklogAfter=0, DrainMS=0)
        for op in db.OPERATIONS:
            count = {'Workspace': work.reads, 'Subscriptions': 2}.get(op, work.relay)
            data[op] = dict(Started=count, Completed=count, Errors=0, P95MS=1)
        return data

    warm, seconds = db.durations(smoke)
    zero = dict.fromkeys(db.COUNTS, 0)
    before = dict(Questions=0, Sent=0, Received=0, Connections=0, Flush=0, Uptime=1)
    nodes, pools = [], []
    for i in range(2):
        rows, stats = [], {}
        for pool in ('main', 'ranking'):
            data = dict(MaxOpenConnections=p[pool.title() + 'Open'], OpenConnections=1, InUse=int(pool == 'main'),
                        Idle=int(pool != 'main'), WaitDuration=0, WaitCount=0, MaxIdleClosed=0,
                        MaxIdleTimeClosed=0, MaxLifetimeClosed=0)
            stats[pool] = dict(Before=data, After=data.copy(), Compression=pool == 'ranking' or p['CompressMain'],
                               NormalNS=[10_000_000] * 20, PressureNS=[100_000_000] * 50)
            if i == 0 or pool == 'main' or not smoke:
                count = dict(zero, SQL=1, Sent=200, Received=400, Turns=1)
                if not p['Interpolate']:
                    count.update(Prepare=1, Close=1, Turns=2)
                rows.append(dict(count, Pool=pool, Business='lease' if pool == 'main' else 'ranking', Kind='read'))
                if pool == 'main':
                    rows.append(dict(count, Pool='main', Business='requests', Kind='write'))
        nodes.append(dict(Rows=rows, Total={k: sum(r[k] for r in rows) for k in zero}))
        pools.append(stats)
    n = 5 if smoke else 6
    warmup = phase(warm, 16000)
    mixed = dict(Before=before, After=dict(before, Questions=n+1, Sent=n*400+50, Received=n*200+20),
                 Checks=dict(zero, SQL=1, Sent=20, Received=50, Turns=1), MainReady=[True, True], Seconds=seconds,
                 Nodes=nodes, Warmup=warmup, Work=phase(seconds, 16000 + warmup['Terminal']))
    waves = []
    for scene in ('history', 'page200'):
        for pair in range(1, 2 if smoke else 21):
            for stage in ('cold', 'hot'):
                counts = dict(zero, SQL=1, Sent=200, Received=1000, Turns=1)
                rows = [dict(counts, Pool='ranking' if p['Selective'] else 'main', Business='history', Kind='read')]
                waves.append(dict(History=200 if smoke else 16000, Works=40, Users=1, Pair=pair, Scene=scene, Phase=stage,
                                  Parts=[scene], Before=before, After=dict(before, Questions=1, Sent=1000, Received=200),
                                  Counts=counts, Rows=rows, NS=[100], Matched=1, HTTPFailures=0, UnauthorizedDenied=True))
    usage = dict(Ticks=10, PeakRSS=1000000, Samples=10*seconds)
    return dict(Name=slot['Name'], Round=slot['Round'], Policy=policy, App=usage, MySQL=usage.copy(), Mixed=mixed,
                Pools=pools, Reads=waves, ReadCompression=dict(main=p['CompressMain'], ranking=True),
                WaitNS=[dict(main=[1], ranking=[1], work=[99_000_000]) for _ in nodes])
