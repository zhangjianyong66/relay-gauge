#!/usr/bin/env python3
"""Regression tests for the test runner's affected-file and safety decisions."""

from contextlib import nullcontext
import os
import socket
import unittest
from unittest.mock import patch
from types import SimpleNamespace

import run_tests
import test_manifest
import db_traffic


class TrafficTests(unittest.TestCase):
    def test_paired_verdict_rejects_incomplete_measurement_and_lost_work(self):
        def phase(scenario, seconds, history):
            relay, reads, subscriptions, due, watch = db_traffic.expected(scenario, seconds)
            work = dict(History=history, Terminal=relay, TerminalErrors=0, Queued=relay, Matched=relay,
                        Due=due, Generated=due, GenerationErrors=0, WatchMS=watch, Drained=True,
                        BacklogBefore=0, BacklogAfter=0)
            for name in db_traffic.OPERATIONS:
                count = {'Workspace': reads, 'Subscriptions': subscriptions}.get(name, relay)
                work[name] = dict(Started=count, Completed=count, Errors=0, P95MS=1 if count else 0)
            return work

        windows = []
        for scenario, pair, arm in db_traffic.schedule(False):
            warmup = phase(scenario, 120, 16000)
            count = 100 if arm == 'A' else 5
            lease = dict(Pool='main', Business='lease', Kind='read', SQL=1, Sent=1, Received=1)
            node = dict(Total=dict(SQL=1, Sent=1, Received=1), Rows=[lease])
            windows.append(dict(scenario=scenario, pair=pair, arm=arm, Seconds=300, gaps=[], Nodes=[node, node],
                                total=dict(SQL=count, Sent=count, Received=count), Warmup=warmup,
                                Work=phase(scenario, 300, 16000 + warmup['Terminal'])))

        def verdict():
            return db_traffic.evaluate(dict(windows=windows, smoke=False, paired_versions=True, errors=[]))

        self.assertEqual(verdict(), '整体及空闲流量达标')
        candidate = next(window for window in windows if window['arm'] == 'B' and window['scenario'] == 'mixed')
        with patch.dict(candidate, gaps=['Questions']):
            self.assertEqual(verdict(), '不可判定')
        with patch.dict(candidate, Nodes=[candidate['Nodes'][0], dict(Total={}, Rows=[])]):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate, Seconds=302, gaps=['duration']):
            self.assertIn('duration', db_traffic.validate_work(candidate, False))
            self.assertEqual(verdict(), '业务失败')
        unrelated = next(window for window in windows if window['arm'] == 'A' and
                         window['scenario'] == 'mixed' and window['pair'] != candidate['pair'])
        unrelated['Work']['StartWrite']['P95MS'] = 5
        with patch.dict(candidate['Work']['StartWrite'], P95MS=1.2):
            self.assertEqual(verdict(), 'P95 回归')
        with patch.dict(candidate['Work'], Queued=0, Matched=0):
            self.assertEqual(verdict(), '业务失败')
        with patch.dict(candidate['Warmup']['Relay'], Errors=1):
            self.assertEqual(verdict(), '业务失败')

    def test_incomplete_pairs_and_missing_work_never_pass(self):
        traffic = dict(windows=[], smoke=False, paired_versions=True, errors=[])
        self.assertEqual(db_traffic.evaluate(traffic), '不可判定')
        self.assertEqual(db_traffic.expected('mixed', 300), (592, 540, 2, 1, 300000))
        self.assertEqual(db_traffic.expected('idle', 300), (0, 0, 0, 0, 0))

    def test_business_failure_cannot_hide_behind_traffic_reduction(self):
        operations = dict(Started=1, Completed=1, Errors=0, P95MS=1)
        work = {key: operations for key in db_traffic.OPERATIONS}
        work.update(Terminal=1, TerminalErrors=0, GenerationErrors=0, Generated=1, Due=1,
                    Drained=True, BacklogBefore=0, BacklogAfter=0)
        self.assertFalse(db_traffic.failures(work))
        for key, value in [('Terminal', 0), ('BacklogAfter', 1), ('Drained', False), ('Generated', 0),
                           ('Workspace', dict(operations, Errors=1))]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.failures(dict(work, **{key: value})))

    def test_aggregate_first_instead_of_averaging_reductions(self):
        def window(arm, count):
            return dict(Seconds=300, total=dict(SQL=count, Sent=count, Received=0), Nodes=[], arm=arm)
        result = db_traffic.compare([window('A', 900), window('A', 100), window('B', 300), window('B', 100)])
        self.assertAlmostEqual(result['sql']['reduction'], .6)
        self.assertAlmostEqual(result['bytes']['reduction'], .6)

    def test_traffic_schedule_and_totals(self):
        plan = list(db_traffic.schedule(False))
        self.assertEqual(len(plan), 50)
        self.assertEqual([arm for scenario, pair, arm in plan if scenario == 'idle'][:4], ['A', 'B', 'B', 'A'])
        self.assertEqual(sum(scenario == 'mixed' for scenario, _, _ in plan), 20)
        self.assertEqual(db_traffic.change(0, 20), {'added': 20})
        self.assertAlmostEqual(db_traffic.change(1000, 400)['reduction'], .6)

    def test_server_disagreement_and_reset_are_not_passes(self):
        before = dict(Questions=10, Received=100, Sent=50, Connections=5, Flush=2, Uptime=1)
        after = dict(Questions=15, Received=150, Sent=90, Connections=6, Flush=2, Uptime=301)
        measured = dict(SQL=4, Quit=1, Sent=50, Received=40, Connect=1)
        self.assertFalse(db_traffic.gaps(before, after, measured))
        for key, value in [('Flush', 3), ('Uptime', 0), ('Questions', 14), ('Received', 90), ('Sent', 91)]:
            with self.subTest(key=key):
                self.assertTrue(db_traffic.gaps(before, {**after, key: value}, measured))


class ArgumentTests(unittest.TestCase):
    def test_default_and_explicit_parallelism(self):
        self.assertEqual(run_tests.parse_args(["full"]).parallel, 8)
        for count in (1, 2, 4, 8):
            with self.subTest(count=count):
                args = run_tests.parse_args(["full", "--parallel", str(count)])
                self.assertEqual(args.parallel, count)

    def test_unsupported_parallelism_is_rejected(self):
        with patch("sys.stderr"), self.assertRaises(SystemExit) as error:
            run_tests.parse_args(["full", "--parallel", "16"])
        self.assertEqual(error.exception.code, 2)


class StageTimingTests(unittest.TestCase):
    def test_stage_records_utc_boundaries_duration_and_status(self):
        report = {}
        with run_tests.measured_stage(report, "node_tests"):
            pass
        stage = report["stages"][0]
        self.assertEqual(stage["name"], "node_tests")
        self.assertEqual(stage["status"], "pass")
        self.assertRegex(stage["started_at"], r"Z$")
        self.assertRegex(stage["finished_at"], r"Z$")
        self.assertGreaterEqual(stage["duration_seconds"], 0)

    def test_failed_stage_is_recorded_before_error_propagates(self):
        report = {}
        with self.assertRaisesRegex(RuntimeError, "stage failure"):
            with run_tests.measured_stage(report, "go_tests"):
                raise RuntimeError("stage failure")
        self.assertEqual(report["stages"][0]["status"], "fail")
        self.assertIn("finished_at", report["stages"][0])


class ExecutionPolicyTests(unittest.TestCase):
    def test_framework_suite_runs_once_for_each_non_dry_run_entry(self):
        selection = {"node": False, "go": False, "tooling": False, "paths": []}
        with patch.object(run_tests, "run_framework_tests") as framework_tests:
            run_tests.execute(SimpleNamespace(mode="affected"), selection, {}, {})
            run_tests.execute(SimpleNamespace(mode="affected"), selection, {}, {})
        self.assertEqual(framework_tests.call_count, 2)


class AffectedSelectionTests(unittest.TestCase):
    def select(self, *paths):
        return run_tests.affected_selection(list(paths))

    def test_web_changes_run_node_tests(self):
        selected = self.select("web/codex_routes_ui.js")
        self.assertTrue(selected["node"])
        self.assertFalse(selected["node_all"])
        self.assertEqual(selected["node_files"], {"web/codex_routes_ui.test.cjs"})
        self.assertTrue(selected["accept"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_regex"], ["^TestLocalWorkspaceMySQL$"])

    def test_web_changes_without_same_stem_node_test_run_all_node_tests(self):
        selected = self.select("web/index.html")
        self.assertTrue(selected["node"])
        self.assertTrue(selected["node_all"])
        self.assertEqual(selected["node_files"], set())

    def test_go_change_with_same_stem_test_runs_only_companion_test_names(self):
        selected = self.select("internal/relaygauge/official_price_parser.go")
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/official_price_parser_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestFetchOfficialPricesLive|TestParseOfficialPrices|TestParseOfficialPricesRejectInvalid|"
            "TestSeedPricesRetainLegacySnapshots)$"
        ])

    def test_go_change_with_companion_runs_only_its_tests(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])
        self.assertTrue(selected["needs_mysql"])

    def test_go_change_without_companion_uses_existing_test_domain(self):
        selected = self.select("internal/relaygauge/official_price_sync.go")
        self.assertEqual(selected["go_test_files"], set())
        self.assertEqual(selected["go_regex"], [run_tests.FILTERS["billing"]])
        self.assertTrue(selected["needs_mysql"])

    def test_standalone_go_package_change_runs_that_package(self):
        selected = self.select("internal/responses/proxy.go")
        self.assertEqual(selected["go_packages"], {"./internal/responses"})
        self.assertFalse(selected["needs_mysql"])

    def test_known_relaygauge_area_selects_mysql_specialty(self):
        selected = self.select("internal/relaygauge/group_rankings.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_test_files"], {"internal/relaygauge/group_rankings_test.go"})
        self.assertEqual(selected["go_regex"], [
            "^(TestGroupRankingsHTTPRequiresSessionAndValidPeriod|TestGroupRankingsMySQL|"
            "TestGroupRankingsUseMatchedBillingTotalsMySQL)$"
        ])

    def test_unknown_relaygauge_change_fails_safe_to_full_mysql_package(self):
        selected = self.select("internal/relaygauge/unclassified_feature.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./internal/relaygauge"})
        self.assertEqual(selected["go_regex"], [])

    def test_shared_go_dependency_change_runs_full_go_and_node_suites(self):
        selected = self.select("go.mod")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["node"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./..."})

    def test_meter_changes_run_mysql_calibration(self):
        selected = self.select('internal/dbtraffic/mysql.go')
        self.assertTrue(selected['needs_mysql'])
        self.assertIn('./internal/relaygauge', selected['go_packages'])
        self.assertTrue(not selected['go_regex'] or any('DBTraffic' in regex for regex in selected['go_regex']))

    def test_traffic_runner_requires_full_suite_and_opt_in_windows(self):
        self.assertTrue(self.select('scripts/db_traffic.py')['full'])
        self.assertEqual(test_manifest.OPTIONAL_TESTS[test_manifest.TRAFFIC_WINDOW], 'benchmark')
        self.assertTrue(set(test_manifest.TRAFFIC_CALIBRATIONS).isdisjoint(test_manifest.OPTIONAL_TESTS))

    def test_runner_change_runs_full_suite(self):
        selected = self.select("scripts/run_tests.py")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["go"])
        self.assertEqual(selected["go_packages"], {"./..."})
        self.assertTrue(selected["tooling"])
        self.assertTrue(selected["needs_mysql"])

    def test_docs_only_change_does_not_select_code_suites(self):
        selected = self.select("docs/mysql-test-environment.md")
        self.assertFalse(selected["node"])
        self.assertFalse(selected["go"])
        self.assertFalse(selected["needs_mysql"])

    def test_route_code_does_not_fall_into_general_relay_filter(self):
        selected = self.select("internal/relaygauge/codex_routes_store.go")
        self.assertTrue(selected["accept"])
        self.assertEqual(selected["go_regex"], [
            "^(TestCodexOrderedChannelsSkipFrozenPrimary|TestCodexRouteCredentials|"
            "TestCodexRouteReviewAndAvailabilityMySQL|TestResponsesLegacyGroupAfterRouteRemoval)$"
            "|^TestLocalWorkspaceMySQL$"
        ])

    def test_browser_coverage_and_full_package_are_not_lost(self):
        for path in ("web/index.html", "browser-extension/worker.js", "scripts/accept-route.py",
                     "scripts/seed-codex-overview-fixture.py", "internal/relaygauge/site_egress.go",
                     "scripts/run_tests.py", "cmd/relaygauge/main.go"):
            with self.subTest(path=path):
                self.assertTrue(self.select(path)["accept"])
                self.assertEqual(self.select("internal/relaygauge/unknown.go", path)["go_regex"], [])
        for path in ("docs/example.md", "internal/relaygauge/group_rankings.go"):
            self.assertFalse(self.select(path)["accept"])

    def test_inherited_database_and_external_settings_are_not_used(self):
        source = dict(PELICAN_TEST_MYSQL_SOCKET="unexpected", RELAYGAUGE_LIVE_PRICE_TEST="1",
                      MYSQL_PWD="unexpected", RELAYGAUGE_TEST_MYSQL_PID="unexpected", RELAYGAUGE_DATABASE="unexpected",
                      RELAYGAUGE_EXTENSION_WORKSPACE_ORIGINS="unexpected", RELAYGAUGE_TEST_SESSION="serve",
                      HTTPS_PROXY="unexpected", http_proxy="unexpected", RELAYGAUGE_REMOTE_HOST="unexpected")
        optional = dict(RELAYGAUGE_TEST_CODEX="fixture-cli", PELICAN_TEST_WORKBENCH_A="fixture-a",
                        PELICAN_TEST_WORKBENCH_LEGACY="fixture-legacy", PELICAN_TEST_BACKUP_DIR="fixture-dir")
        source.update(optional)
        for mode in ("quick", "affected", "accept", "serve", "disk", "race", *run_tests.FILTERS):
            with self.subTest(mode=mode):
                self.assertEqual(run_tests.test_environment(source, mode), {"GOFLAGS": ""})
        self.assertEqual(run_tests.test_environment(source, "full"), {**optional, "GOFLAGS": ""})

    def test_socket_must_belong_to_this_run(self):
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind("")  # Linux assigns a unique abstract socket.
            listener.listen()
            address = listener.getsockname()
            run_tests.check_socket(address, os.getpid())
            with self.assertRaisesRegex(RuntimeError, "mysqld"):
                run_tests.check_socket(address, os.getpid() + 1)

    def test_failed_suite_still_verifies_and_reports_cleanup(self):
        report = {}
        with patch("os.getuid", return_value=1000), patch("builtins.print"), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))), \
                patch.object(run_tests, "snapshot", return_value="baseline") as snapshot:
            with self.assertRaisesRegex(RuntimeError, "test failure"):
                with run_tests.database("full", {}, report):
                    raise RuntimeError("test failure")
            self.assertEqual(snapshot.call_count, 2)
            self.assertEqual(report["cleanup"], "pass")

    def test_database_mismatch_never_counts_as_success(self):
        report = {}
        with patch("os.getuid", return_value=1000), \
                patch.object(run_tests, "temporary_mysql", return_value=nullcontext(("data", 123))) as factory, \
                patch.object(run_tests, "snapshot", side_effect=["baseline", "unexpected"]):
            with self.assertRaisesRegex(RuntimeError, "清单不一致"):
                with run_tests.database("disk", {}, report):
                    pass
            factory.assert_called_once_with({}, True)
            self.assertNotEqual(report["cleanup"], "pass")

    def test_tmpfs_initialization_failures_allow_private_disk_fallback(self):
        with patch("subprocess.run", side_effect=__import__("subprocess").TimeoutExpired(["mysqld"], 60)):
            self.assertFalse(run_tests.initialize_mysql([], {}, __import__("pathlib").Path("/tmp"), "tmpfs"))
        with patch("subprocess.run", side_effect=OSError("fixture")):
            self.assertFalse(run_tests.initialize_mysql([], {}, __import__("pathlib").Path("/tmp"), "tmpfs"))
        with patch("subprocess.run", side_effect=OSError("fixture")):
            with self.assertRaises(OSError):
                run_tests.initialize_mysql([], {}, __import__("pathlib").Path("/tmp"), "磁盘")

    def test_storage_prefers_executable_tmpfs_unless_disk_requested(self):
        with patch("os.access", return_value=True), patch("os.statvfs", return_value=SimpleNamespace(f_flag=0)), \
                patch("shutil.disk_usage", return_value=SimpleNamespace(free=2**31)), \
                patch("subprocess.check_output", side_effect=lambda cmd, **kwargs: "tmpfs" if cmd[-1]=="/dev/shm" else "ext4"):
            self.assertEqual(run_tests.storage_root(False), ("/dev/shm", "tmpfs"))
            self.assertEqual(run_tests.storage_root(True), ("/tmp", "磁盘"))

    def test_manifest_owns_route_billing_relay_and_shared_packages(self):
        cases = {
            "internal/relaygauge/codex_routes_store.go": "route",
            "internal/relaygauge/official_price_store.go": "billing",
            "internal/relaygauge/relay_sync_test.go": "relay",
            "internal/relaygauge/http.go": "relaygauge_core",
            "internal/openai/client.go": "openai",
            "internal/responses/proxy.go": "responses",
        }
        for path, expected in cases.items():
            with self.subTest(path=path):
                domain = test_manifest.classify_go_path(path)
                self.assertIsNotNone(domain)
                self.assertEqual(domain["name"], expected)

    def test_every_specialty_domain_has_one_name_and_a_regex(self):
        names = [domain["name"] for domain in test_manifest.TEST_DOMAINS]
        self.assertEqual(len(names), len(set(names)))
        for domain in test_manifest.TEST_DOMAINS:
            if domain["kind"] == "relaygauge" and domain["name"] != "relaygauge_core":
                self.assertTrue(domain["regex"])

    def test_unexpected_skips_fail_closed_but_declared_optional_skips_are_allowed(self):
        tests = {
            "relaygauge/internal/relaygauge/TestFetchOfficialPricesLive": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestUnexpectedSkip": {"status": "skip"},
            "relaygauge/internal/relaygauge/TestPass": {"status": "pass"},
        }
        self.assertEqual(run_tests.unexpected_skips(tests),
                         ["relaygauge/internal/relaygauge/TestUnexpectedSkip"])

    def test_optional_skips_have_a_report_category(self):
        expected = {"benchmark", "external_service", "external_cli", "historical_binary"}
        self.assertTrue(test_manifest.OPTIONAL_TESTS)
        self.assertTrue(set(test_manifest.OPTIONAL_TESTS.values()) <= expected)
        self.assertEqual(set(test_manifest.OPTIONAL_TESTS), run_tests.OPTIONAL)

    def test_manifest_change_forces_full_regression(self):
        selected = self.select("scripts/test_manifest.py")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./..."})

    def test_framework_test_change_forces_full_regression(self):
        selected = self.select("scripts/test_run_tests.py")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["needs_mysql"])


if __name__ == "__main__":
    unittest.main(verbosity=2)
