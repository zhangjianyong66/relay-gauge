"""集中维护测试归属、专项过滤器和允许的条件跳过项。"""

from pathlib import Path
import re


TEST_DOMAINS = (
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
        "kind": "modelcheck",
        "prefixes": ("internal/modelcheck/",),
        "patterns": (r"codex_(?:parallel_acceptance|chat_completions|failover_acceptance|routes_store|responses_store)",),
        "regex": r"Codex(?:Route|ParallelAcceptance|ChatCompletions|Failover|ModelRoute|KeyReveal)",
        "mysql": True,
    },
    {
        "name": "billing",
        "kind": "modelcheck",
        "prefixes": ("internal/modelcheck/",),
        "patterns": (r"(?:billing|cost|price|estimate|quote|ranking|cache|request[_-]?detail)",),
        "regex": r"Bill|Cost|Estimate|Quote|Price|GroupRankings|RequestDetails|Cache",
        "mysql": True,
    },
    {
        "name": "relay",
        "kind": "modelcheck",
        "prefixes": ("internal/modelcheck/",),
        "patterns": (r"(?:relay|browser|station|sub2api|nexo|shuai|newapi|personal|route|proxy|group|auto[_-]?pelican|detection|generation)",),
        "regex": r"Relay|Browser|StationSync|Sub2API|NexoToken|Shuai|NewAPI|Personal|NekoSync|Route|GroupRankings|AutoPelican|Detection|Generation",
        "mysql": True,
    },
    {
        "name": "modelcheck_core",
        "kind": "modelcheck",
        "prefixes": ("internal/modelcheck/",),
        "basenames": (
            "store.go", "http.go", "groups.go", "responses_store.go",
            "generation_metrics.go", "app_startup.go",
        ),
        "mysql": True,
    },
)

OPTIONAL_TESTS = {
    "TestGroupRankingsWriteGateMySQL": "benchmark",
    "TestGroupRankingsScaleMySQL": "benchmark",
    "TestGroupRankingsIncrementalMySQL": "benchmark",
    "TestECS2Acceptance": "ecs2",
    "TestECS2RouteFixture": "ecs2",
    "TestFetchOfficialPricesLive": "external_service",
    "TestStreamingUpgradeAndRollbackMySQL": "historical_binary",
    "TestNewAPIChannelRetirementUpgradeAndRollbackMySQL": "historical_binary",
    "TestResponsesCodexCLI": "external_cli",
    "TestAstraCLI": "external_cli",
    "TestResponsesCodexHTTPSCatalogAndRouting": "external_cli",
    "TestThreeSharedWorkbenchesMySQL": "historical_binary",
    "TestSharedDatabaseUpgradeAndRollbackMySQL": "historical_binary",
}

FULL_RUNNER_PATHS = frozenset({
    "scripts/run_tests.py", "scripts/test.sh", "scripts/test_manifest.py", "scripts/test_run_tests.py",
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
