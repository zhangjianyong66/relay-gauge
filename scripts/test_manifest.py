"""集中维护测试归属、专项过滤器和允许的条件跳过项。"""

from pathlib import Path
import re
import subprocess
import sys


TEST_DOMAINS = (
    {
        "name": "dbtraffic",
        "kind": "go_package",
        "prefixes": ("internal/dbtraffic/",),
        "packages": ("./internal/dbtraffic", "./internal/relaygauge"),
        "mysql": True,
    },
    {
        "name": "openai",
        "kind": "go_package",
        "prefixes": ("internal/openai/",),
        "packages": ("./internal/openai",),
    },
    {
        "name": "responses",
        "kind": "go_package",
        "prefixes": ("internal/responses/",),
        "packages": ("./internal/responses",),
    },
    {
        "name": "route",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"codex_(?:parallel_acceptance|chat_completions|failover_acceptance|routes_store|responses_store)",),
        "regex": r"Codex(?:Route|ParallelAcceptance|ChatCompletions|Failover|ModelRoute|KeyReveal)",
        "mysql": True,
    },
    {
        "name": "billing",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"(?:billing|cost|price|estimate|quote|ranking|cache|request[_-]?detail)",),
        "regex": r"Bill|Cost|Estimate|Quote|Price|GroupRankings|RequestDetails|Cache",
        "mysql": True,
    },
    {
        "name": "relay",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "patterns": (r"(?:relay_|browser|station|sub2api|nexo|shuai|newapi|personal|route|proxy|group|auto[_-]?pelican|detection|generation)",),
        "regex": r"Relay|Browser|StationSync|Sub2API|NexoToken|Shuai|NewAPI|Personal|NekoSync|Route|GroupRankings|AutoPelican|Detection|Generation",
        "mysql": True,
    },
    {
        "name": "relaygauge_core",
        "kind": "relaygauge",
        "prefixes": ("internal/relaygauge/",),
        "basenames": (
            "store.go", "http.go", "groups.go", "responses_store.go",
            "generation_metrics.go", "app_startup.go",
        ),
        "mysql": True,
    },
)

TRAFFIC_PACKAGE = "./internal/relaygauge"
TRAFFIC_GO_PACKAGE = "relaygauge/" + TRAFFIC_PACKAGE.removeprefix("./")
TRAFFIC_CALIBRATIONS = ("TestDBTrafficMySQL", "TestDBTrafficLogMySQL", "TestDBTrafficRankingFallbackMySQL")
TRAFFIC_VIEWS = "TestDBTrafficViewsMySQL"
TRAFFIC_WINDOW = "TestDBTrafficWindowMySQL"
TRAFFIC_POOLS = "TestDBTrafficPoolsMySQL"
TRAFFIC_READS = "TestDBTrafficReadsMySQL"


def go_packages(mode, selection):
    if mode == "affected":
        return selection["go_packages"]
    return [TRAFFIC_PACKAGE] if mode in ("race", "route", "serve", "accept") else ["./..."]


DATABASE_TESTS_WITHOUT_SUFFIX = frozenset({
    "TestBoundMissingProxyNodeFailsClosed", "TestBrowserRelaySyncUsesProductionProtocolWithoutFactory",
    "TestCodexOrderedChannelsSkipFrozenPrimary", "TestCreateProxySubscriptionKeepsSavedViewAfterInitialRefreshFailure",
    "TestDiscoverSavedStationUsesDirect", "TestResponsesLegacyGroupAfterRouteRemoval", "TestSaveRelayQuoteRefreshesTimeAndKeepsZero",
    "TestBrowserQuotaMySQLSerializesSensitiveReservations", "TestNekoSyncWithMySQLLatency",
    "TestSharedRelayStationWritesRejectLostMySQLLock", "TestProxyManagementReadsRefreshTimeWithRuntimeMySQLConfig",
})

OPTIONAL_TESTS = {
    TRAFFIC_WINDOW: "benchmark",
    TRAFFIC_POOLS: "benchmark",
    TRAFFIC_VIEWS: "benchmark",
    TRAFFIC_READS: "benchmark",
    "TestGroupRankingsWriteGateMySQL": "benchmark",
    "TestGroupRankingsScaleMySQL": "benchmark",
    "TestGroupRankingsIncrementalMySQL": "benchmark",
    "TestFetchOfficialPricesLive": "external_service",
    "TestStreamingUpgradeAndRollbackMySQL": "historical_binary",
    "TestNewAPIChannelRetirementUpgradeAndRollbackMySQL": "historical_binary",
    "TestResponsesCodexCLI": "external_cli",
    "TestAstraCLI": "external_cli",
    "TestAstraRetriesDisabled": "external_cli",
    "TestAstraToolStreamRecoveryDoesNotRepeatSideEffect": "external_cli",
    "TestResponsesCodexHTTPSCatalogAndRouting": "external_cli",
    "TestSharedDatabaseUpgradeAndRollbackMySQL": "historical_binary",
}

HEAVY_MODES = frozenset({"full", "disk", "race", "accept", "db-traffic"})


def heavy_run(mode, selection):
    return mode in HEAVY_MODES or mode == "affected" and (selection["full"] or selection["accept"])


FULL_RUNNER_PATHS = frozenset({
    "scripts/mysql_repeat.py", "scripts/test_mysql_repeat.py",
    "scripts/runner_coordination.py", "scripts/test_runner_coordination.py",
    "scripts/runner_evidence.py",
    "scripts/runner_preflight.py",
    "scripts/run_python_suite.py",
    "testdata/db_traffic_views_test.go",
    "scripts/db_traffic.py", "scripts/check_db_traffic.py", "scripts/test_db_traffic_views.py",
    "scripts/db_traffic_pools.py", "scripts/test_db_traffic_pools.py",
    "scripts/db_traffic_reads.py", "scripts/test_db_traffic_reads.py",
    "scripts/run_tests.py", "scripts/test.sh", "scripts/test_manifest.py", "scripts/test_run_tests.py",
    "scripts/exec_test_mysql.py", "scripts/test_mysql_lifecycle.py", "scripts/check_mysql_faults.py",
})

TRAFFIC_PATHS = (
    '.github/workflows/ci.yml', 'go.mod', 'go.sum', 'internal/dbtraffic', 'internal/relaygauge/db_traffic*',
    'internal/relaygauge/app_startup.go', 'internal/relaygauge/group_rankings.go',
    'internal/relaygauge/store.go', 'internal/relaygauge/http.go', 'internal/relaygauge/codex_billing.go',
    'internal/relaygauge/codex_active_sync.go', 'internal/relaygauge/codex_*_store.go',
    'scripts/*db_traffic*.py', *sorted(FULL_RUNNER_PATHS),
)

GITHUB_INPUTS = {"scripts/issue_check.py", "scripts/gh_fixture.py"}
NON_DELIVERY_SCRIPTS = {
    "scripts/codex-catalog.py", "scripts/seed-codex-overview-fixture.py",
    "scripts/accept-browser.py", "scripts/accept-route.py",
}
SCANNER_INPUTS = {
    "scripts/check_sensitive.py", "scripts/check-sensitive.sh", "scripts/install-security-hooks.sh",
    "scripts/reviewed-lines.json", ".gitleaks.toml", ".githooks/pre-commit", ".githooks/commit-msg",
}
HOOK_INPUTS = SCANNER_INPUTS | {"scripts/security_hooks.py", "scripts/commit_preflight.py"}
GITLEAKS_SUITES = {
    "scripts/test_check_sensitive.py": SCANNER_INPUTS | {".gitignore"},
    "scripts/test_security_hooks.py": HOOK_INPUTS,
    "scripts/test_security_hooks_repair.py": HOOK_INPUTS | {
        "scripts/repair_security_hooks.py", "scripts/test_security_hooks.py"},
    "scripts/test_preflight_check.py": GITHUB_INPUTS | HOOK_INPUTS | {
        "scripts/preflight_check.py", "scripts/test_security_hooks.py"},
}
PYTHON_SUITES = {
    "scripts/test_issue_check.py": GITHUB_INPUTS,
    "scripts/test_delivery_check.py": GITHUB_INPUTS | {"scripts/delivery_check.py", "scripts/delivery_batch.py"},
    **GITLEAKS_SUITES,
}


def verify_python_suites():
    discovered = {path.as_posix() for path in Path("scripts").rglob("test_*.py") if path.is_file()}
    discovered -= FULL_RUNNER_PATHS | NON_DELIVERY_SCRIPTS
    missing = discovered - PYTHON_SUITES.keys()
    stale = PYTHON_SUITES.keys() - discovered
    if missing or stale:
        errors = ["Python 专项清单不一致，请在 scripts/test_manifest.py 补齐归属与依赖映射。"]
        if missing:
            errors.append("未登记：" + ", ".join(sorted(missing)))
        if stale:
            errors.append("登记失效：" + ", ".join(sorted(stale)))
        raise RuntimeError("\n".join(errors))


def classify_go_path(path):
    """Return the one manifest entry that owns a Go source path, if any."""
    normalized = path.replace("\\", "/")
    name = Path(normalized).name
    for domain in TEST_DOMAINS:
        if not any(normalized.startswith(prefix) for prefix in domain.get("prefixes", ())):
            continue
        if domain["kind"] == "go_package":
            return domain
        if domain.get("basenames") and name in domain["basenames"]:
            return domain
        if domain.get("patterns") and any(re.search(pattern, normalized, re.I) for pattern in domain["patterns"]):
            return domain
    return None


if __name__ == '__main__':
    if sys.argv[1:] != ['--traffic-scope']:
        sys.exit('usage: test_manifest.py --traffic-scope')
    comparison = subprocess.run(['git', 'diff', '--quiet', 'refs/remotes/origin/main...HEAD', '--', *TRAFFIC_PATHS])
    print('traffic=true' if comparison.returncode else 'traffic=false')
