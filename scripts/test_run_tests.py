#!/usr/bin/env python3
"""Regression tests for the test runner's affected-file and safety decisions."""

import unittest

import run_tests
import test_manifest


class AffectedSelectionTests(unittest.TestCase):
    def select(self, *paths):
        return run_tests.affected_selection(list(paths))

    def test_web_changes_run_node_tests(self):
        selected = self.select("web/codex_routes_ui.js")
        self.assertTrue(selected["node"])
        self.assertFalse(selected["go"])

    def test_standalone_go_package_change_runs_that_package(self):
        selected = self.select("internal/responses/proxy.go")
        self.assertEqual(selected["go_packages"], {"./internal/responses"})
        self.assertFalse(selected["needs_mysql"])

    def test_known_modelcheck_area_selects_mysql_specialty(self):
        selected = self.select("internal/modelcheck/group_rankings.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_regex"], [run_tests.FILTERS["billing"]])

    def test_unknown_modelcheck_change_fails_safe_to_full_mysql_package(self):
        selected = self.select("internal/modelcheck/unclassified_feature.go")
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./internal/modelcheck"})
        self.assertEqual(selected["go_regex"], [])

    def test_shared_go_dependency_change_runs_full_go_and_node_suites(self):
        selected = self.select("go.mod")
        self.assertTrue(selected["full"])
        self.assertTrue(selected["node"])
        self.assertTrue(selected["needs_mysql"])
        self.assertEqual(selected["go_packages"], {"./..."})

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
        selected = self.select("internal/modelcheck/codex_routes_store.go")
        self.assertEqual(selected["go_regex"], [run_tests.FILTERS["route"]])

    def test_manifest_owns_route_billing_relay_and_shared_packages(self):
        cases = {
            "internal/modelcheck/codex_routes_store.go": "route",
            "internal/modelcheck/official_price_store.go": "billing",
            "internal/modelcheck/relay_sync_test.go": "relay",
            "internal/modelcheck/http.go": "modelcheck_core",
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
            if domain["kind"] == "modelcheck" and domain["name"] != "modelcheck_core":
                self.assertTrue(domain["regex"])

    def test_optional_skips_have_a_report_category(self):
        expected = {"benchmark", "ecs2", "external_service", "external_cli", "historical_binary"}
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
