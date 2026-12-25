"""集中维护测试归属、专项过滤器和允许的条件跳过项。"""

from pathlib import Path
import re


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
TRAFFIC_CALIBRATIONS = ("TestDBTrafficMySQL", "TestDBTrafficLogMySQL", "TestDBTrafficRankingFallbackMySQL")
TRAFFIC_WINDOW = "TestDBTrafficWindowMySQL"

OPTIONAL_TESTS = {
    TRAFFIC_WINDOW: "benchmark",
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

FULL_RUNNER_PATHS = frozenset({
    "scripts/db_traffic.py",
    "scripts/run_tests.py", "scripts/test.sh", "scripts/test_manifest.py", "scripts/test_run_tests.py",
    "scripts/exec_test_mysql.py", "scripts/test_mysql_lifecycle.py", "scripts/check_mysql_faults.py",
})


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
