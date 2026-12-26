"""本地版本检查点和正式验收证据。"""

import argparse
from datetime import datetime
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
from types import SimpleNamespace

import db_traffic
import runner_preflight
from check_mysql_faults import verify_faults, verify_self_tests
from test_manifest import (DATABASE_TESTS_WITHOUT_SUFFIX, OPTIONAL_TESTS, PYTHON_SUITES, TEST_DOMAINS,
                           TRAFFIC_CALIBRATIONS, TRAFFIC_WINDOW, go_packages, heavy_run)


MODES = ("quick", "affected", "delivery", "full", "disk", "race", "accept", "db-traffic",
         *(domain["name"] for domain in TEST_DOMAINS if domain.get("regex")))
GO_PREFIX = "relaygauge/internal/relaygauge/"
WORKSPACE = "TestLocalWorkspaceMySQL"


def git(*args):
    offline = dict(os.environ, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="", GIT_OPTIONAL_LOCKS="0",
                   GIT_NO_REPLACE_OBJECTS="1")
    try:
        return subprocess.check_output(["git", "-c", "core.fsmonitor=false", *args], env=offline,
                                       stderr=subprocess.DEVNULL, timeout=10).decode().rstrip("\n")
    except (OSError, ValueError, subprocess.SubprocessError):
        raise RuntimeError("无法核实本地 Git 版本或基线") from None


def resolve(ref, kind="commit"):
    value = git("rev-parse", "--verify", "--end-of-options", ref + "^{" + kind + "}")
    if not re.fullmatch(r"[a-f0-9]{40}(?:[a-f0-9]{24})?", value):
        raise RuntimeError("无法核实 Git 对象")
    return value


def revision():
    try:
        if any(name in os.environ for name in ("GIT_INDEX_FILE", "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE")):
            raise RuntimeError("Git 工作区已重定向")
        if Path(git("rev-parse", "--show-toplevel")) != Path.cwd():
            raise RuntimeError("非本仓库")
        commit = resolve("HEAD")
        tree = resolve(commit, "tree")
        directory = Path(git("rev-parse", "--absolute-git-dir"))
        changes = git("status", "--porcelain=v2", "-z", "--untracked-files=all", "--ignore-submodules=none")
        if any(entry.startswith("u ") for entry in changes.split("\0")):
            state = "conflict"
        elif any((directory / name).exists() for name in ("MERGE_HEAD", "REBASE_HEAD", "rebase-apply", "rebase-merge",
                                                        "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "BISECT_START")):
            state = "operation"
        elif changes:
            state = "dirty"
        elif any(entry and entry[0] != "H" for entry in git("ls-files", "-v", "-z").split("\0")):
            state = "unknown"
        else:
            state = "clean"
        return dict(commit=commit, tree=tree, worktree=state)
    except RuntimeError:
        return dict(commit=None, tree=None, worktree="unknown")


def checkpoint(report, point, *, stop=True):
    current = revision()
    if not report["checkpoints"]:
        report.update(current)
    policy = "enforce" if report["formal"] else "observe"
    report["checkpoints"].append(dict(point=point, policy=policy, **current))
    reason = current["worktree"]
    if any(current[key] != report[key] for key in ("commit", "tree")):
        reason = "revision_changed"
    if reason == "clean":
        return
    reasons = report["evidence"]["reasons"]
    if reason not in reasons:
        reasons.append(reason)
        print(f"Git 版本或工作树状态：{reason}，不能用作正式证据", file=sys.stderr)
    if stop and report["formal"]:
        raise RuntimeError("正式验收要求版本固定、工作树干净且无进行中的 Git 操作")


class SafeParser(argparse.ArgumentParser):
    def error(self, message):
        option = re.match(r"argument (--[a-z-]+):", message)
        label = option[1] if option and option[1] in self._option_string_actions else "命令行"
        super().error(f"{label} 参数无效，请核对 --help")


class Rejected(Exception):
    pass


def require(condition, message):
    if not condition:
        raise Rejected(message)


def duration(value):
    return type(value) in (float, int) and math.isfinite(value) and value >= 0


def span(entry, field):
    start, end = (datetime.strptime(entry[key], "%Y-%m-%dT%H:%M:%S.%fZ") for key in ("started_at", "finished_at"))
    if end < start or not duration(entry[field]):
        raise ValueError
    return start, end


class Snapshot:
    def __init__(self, commit):
        self.commit = commit
        self.files = set(git("ls-tree", "-r", "--name-only", "-z", commit).split("\0")) - {""}

    def __contains__(self, path):
        return path in self.files

    def read(self, path):
        return git("cat-file", "blob", f"{self.commit}:{path}")

    def changes(self, base):
        paths = git("diff", "--no-ext-diff", "--no-textconv", "--name-only", "--no-renames", "-z", base, self.commit, "--")
        return sorted(set(paths.split("\0")) - {""})


def optional_inputs(env):
    names = ["RELAYGAUGE_TEST_CODEX", "RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_ROWS", "RELAYGAUGE_RANKING_WRITES",
             *("PELICAN_TEST_WORKBENCH_" + name for name in runner_preflight.WORKBENCHES)]
    flags = {"RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_WRITES"}
    return [name for name in names if env.get(name) and (name not in flags or env[name] == "1")]


def mysql_environment(env):
    binding = 'interpolated' if env.get('RELAYGAUGE_TEST_INTERPOLATE') == '1' else 'prepared'
    return dict(timezone=env['TZ'], default_binding=binding)


def ranking_rows(env):
    value = env.get("RELAYGAUGE_RANKING_ROWS", "")
    digits = value.lstrip("+").lstrip("0")
    if re.fullmatch(r"\+?[0-9]+", value) and len(digits) <= 7 and 1000 <= int(digits or 0) <= 1000000:
        return int(digits)
    return None


def stages(mode, selection, preflight_only=False):
    names = ["orchestrator", "preflight"]
    if preflight_only:
        return names
    names.append("go_build" if mode == "mysql-repeat" else "orchestrator_tests")
    if selection:
        if selection.get("tooling"):
            names.append("script_checks")
        names.extend(selection["python_tests"])
    plan = runner_preflight.scope(mode, selection)
    if plan["node"]:
        names.append("node_tests")
    if plan["needs_mysql"]:
        names.extend(["mysql_lifecycle", "mysql_startup"])
        if mode in ("full", "disk") or (selection and selection.get("full")):
            names.append("mysql_fault_tests")
    if plan["go"]:
        names.append("db_traffic" if mode == "db-traffic" else "go_tests")
    if plan["needs_mysql"]:
        names.append("mysql_cleanup")
    return names


def verify_stages(report, selection, source):
    mode = report["mode"]
    names = stages(mode, selection)
    require(report["planned_stages"] == names == [stage["name"] for stage in report["stages"]]
            and report["not_run"] == [], "阶段缺失、重复或顺序错误")
    start, end = span(report, "seconds")
    for stage in report["stages"]:
        first, last = span(stage, "duration_seconds")
        require(stage["status"] == "pass" and start <= first <= last <= end, "阶段未通过或时间异常")
        start = first
    points = ["before_selection", "after_acquire", *names[1:], "after_cleanup", "final"]
    if mode == "db-traffic":
        index = points.index("mysql_cleanup")
        points[index:index] = ["traffic_run"] * len(report["go_runs"])
    require(report["checkpoints"] == [dict(point=point, policy="enforce", commit=report["commit"], tree=report["tree"], worktree="clean")
                                      for point in points], "版本检查点缺失或发生漂移")
    try:
        verify_self_tests(report["orchestrator_passed"])
    except RuntimeError:
        raise Rejected("必要自测未通过") from None
    counts = report["python_counts"]
    suites = selection["python_tests"] if selection else []
    require(sorted(counts) == suites and all(type(value) is int and value > 0 for value in counts.values()),
            "专项空跑或缺少执行凭证")
    scripts = [path for path in (selection or {}).get("paths", []) if path in source
               and path.startswith("scripts/") and path.endswith((".py", ".sh"))]
    require(scripts == report["checked_scripts"], "缺少改动脚本检查")
    require(scripts or suites or "go_tests" in names or "node_tests" in names or "db_traffic" in names, "没有实际选测")


def verify_preflight(report, selection, source):
    inputs = report["optional_inputs"]
    require(not inputs or runner_preflight.scope(report['mode'], selection)['needs_mysql'], '未选中数据库却声明可选配置')
    env = dict.fromkeys(inputs, "1")
    require(optional_inputs(env) == inputs, "可选配置摘要无效")
    rows = report["ranking_rows"]
    require((type(rows) is int and 1000 <= rows <= 1000000) if "RELAYGAUGE_RANKING_ROWS" in inputs else rows is None,
            "排名规模配置摘要无效")
    if "PELICAN_TEST_WORKBENCH_LEGACY" in inputs or {"PELICAN_TEST_WORKBENCH_A", "PELICAN_TEST_WORKBENCH_B"} & env.keys():
        require({"PELICAN_TEST_WORKBENCH_A", "PELICAN_TEST_WORKBENCH_B"} <= env.keys(), "历史程序组合不完整")
    require(report["mode"] == "full" or not any(key.startswith("PELICAN_") or key == "RELAYGAUGE_TEST_CODEX"
                                                for key in inputs), "可选程序不适用于该模式")
    args = SimpleNamespace(mode=report["mode"], baseline=report["baseline"])
    checks = report["preflight"]
    require(set(checks) == {name for name, *_ in runner_preflight.probes(args, selection, env)}, "预检项目不符")
    for name, item in checks.items():
        require(item["status"] == "pass" and duration(item["duration_seconds"]) and item["reason"] == "可用"
                and item["hint"], "预检未通过")
        if name in ("python", "git", "go", "mysqld", "mysql", "mysqldump", "codex", "gitleaks"):
            require(re.fullmatch(r"\d+\.\d+\.\d+", item["version"]), "缺少工具版本")
            release = tuple(map(int, item["version"].split(".")))
            if name in ("mysqld", "mysql", "mysqldump"):
                require(release[0] >= 8, "MySQL 版本不符")
            if name == "go":
                required = re.search(r"^go\s+(\d+\.\d+(?:\.\d+)?)\b", source.read("go.mod"), re.MULTILINE)
                require(required and release >= tuple(map(int, required[1].split("."))), "Go 版本不符")
            if name == "python":
                require((3, 9) <= release < (4,), "Python 版本不符")
            if name == "codex":
                require(type(item["prerelease"]) is bool and (release > (0, 179, 0) or
                        (release == (0, 179, 0) and not item["prerelease"])), "CLI 版本不符")
        if name == "node":
            require(re.fullmatch(r"v\d+\.\d+\.\d+", item["version"]), "Node 版本不符")
    require(checks["python"]["version"] == report["python_version"], "Python 版本不一致")
    if "gitleaks" in checks:
        require(checks["gitleaks"]["version"] == "8.30.1", "Gitleaks 版本不符")


def node_passed(result):
    counts = result["counts"]
    total = counts.get("tests")
    return (type(result["exit"]) is int and result["exit"] == 0 and type(result["cases"]) is int
            and type(total) is int and result["cases"] >= total > 0 and all(type(value) is int for value in counts.values())
            and counts == {"tests": total, "pass": total, "fail": 0, "skipped": 0, "cancelled": 0, "todo": 0})


def expected_go(mode, selection, source):
    if mode == "accept":
        return {GO_PREFIX + WORKSPACE}
    packages = go_packages(mode, selection)
    patterns = [domain["regex"] for domain in TEST_DOMAINS if domain["name"] == mode]
    if selection:
        patterns = selection["go_regex"]
    definitions = git("grep", "-z", "-E", r"^func Test[A-Z0-9_][a-zA-Z0-9_]*\(", source.commit, "--", "*_test.go")
    names = set()
    for line in definitions.splitlines():
        file, declaration = line.split("\0", 1)
        directory = str(Path(file.split(":", 1)[1]).parent)
        test = declaration[5:].split("(", 1)[0]
        if test == "TestMain" or ("./..." not in packages and "./" + directory not in packages):
            continue
        if not patterns or re.search(patterns[0], test):
            names.add(f"relaygauge/{directory}/{test}")
    return names


def expected_skip(name, mode, inputs):
    if not name.startswith(GO_PREFIX):
        return None
    test, child, _ = name.removeprefix(GO_PREFIX).partition("/")
    category = OPTIONAL_TESTS.get(test)
    if not category:
        if mode == "quick" and (test.endswith("MySQL") or test in DATABASE_TESTS_WITHOUT_SUFFIX):
            return "quick_mysql"
        return None
    if child:
        return None
    conditions = {"TestStreamingUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_PRE_STREAMING",
                  "TestSharedDatabaseUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_LEGACY",
                  "TestNewAPIChannelRetirementUpgradeAndRollbackMySQL": "PELICAN_TEST_WORKBENCH_PRE_RETIREMENT",
                  "TestGroupRankingsScaleMySQL": "RELAYGAUGE_RANKING_ROWS",
                  "TestGroupRankingsWriteGateMySQL": "RELAYGAUGE_RANKING_WRITES"}
    if test == TRAFFIC_WINDOW:
        enabled = mode == "db-traffic"
    elif test == "TestGroupRankingsIncrementalMySQL":
        enabled = mode != "quick"
    elif category == "external_cli":
        enabled = mode == "full" and "RELAYGAUGE_TEST_CODEX" in inputs
    else:
        enabled = mode != "quick" and conditions.get(test) in inputs
    return None if enabled else category


def consistent_condition(name, tests, mode, inputs):
    result = tests[name]
    category = expected_skip(name, mode, inputs)
    if result["status"] == "skip":
        return category and result.get("reason") == result.get("skip_category") == category
    if category == "quick_mysql" and "/" not in name.removeprefix(GO_PREFIX):
        if not any(key.startswith(name + "/") and item["status"] == "skip" for key, item in tests.items()):
            return False
    return (category in (None, "quick_mysql") and "skip_category" not in result and "reason" not in result)


def verify_go(entry, expected, report):
    mode, shuffle, inputs = report["mode"], report["shuffle"], report["optional_inputs"]
    require(type(entry["go_parallel"]) is int and entry["go_parallel"] == report["parallel"], "Go 并行度不符")
    tests = entry["tests"]
    require(type(entry["go_exit"]) is int and entry["go_exit"] == 0 and duration(entry["go_seconds"]), "Go 进程未成功")
    require(expected and sorted(entry["go_started"]) == sorted(expected) and expected <= tests.keys(),
            "Go 顶层用例未执行、重复或缺项")
    packages = {name.rsplit("/", 1)[0] for name in expected}
    require(all(entry["go_packages"].get(package) == "pass" for package in packages)
            and set(entry["go_packages"].values()) <= {"pass", "skip"}, "Go 包未通过")
    seeds = entry["shuffle_seeds"]
    require((packages <= seeds.keys() and all(type(seed) is int for seed in seeds.values())) if shuffle else not seeds,
            "随机顺序与种子不符")
    passed = False
    for name, result in tests.items():
        root = name
        while root and root not in expected:
            root = root.rpartition("/")[0]
        require(root and duration(result["seconds"]), "用例与选测不符")
        require(result["status"] in ("pass", "skip") and consistent_condition(name, tests, mode, inputs),
                "用例失败或执行条件不符")
        require(name == root or tests[root]["status"] == "pass", "跳过的顶层用例包含执行记录")
        passed |= name == root and result["status"] == "pass"
    require(passed, "没有通过的 Go 顶层用例")


def verify_database_phases(entry, disk=False):
    ddl = entry["create_table_seconds"]
    require(ddl is None if disk else duration(ddl), "建表统计不符")
    for phase in ("create_database", "drop_database", "drop_user"):
        elapsed = entry["phases"].get(phase)
        records = [result["phases"][phase] for result in entry["tests"].values() if phase in result.get("phases", {})]
        require(duration(elapsed) and elapsed > 0 and records and all(duration(value) for value in records)
                and abs(elapsed - sum(records)) <= 0.000501, "缺少建库、删库或账号清理计时")


def verify_mysql(report):
    expected = mysql_environment(dict.fromkeys(report['optional_inputs'], '1') | {'TZ': 'UTC'})
    require(report.get('mysql_environment') == expected and 'mysql_fault_failure' not in report,
            'MySQL 环境配置不符或存在故障注入失败')
    planned = report["preflight"]["mysql_storage"]["storage"]
    storage = report["mysql_storage"]
    require(planned in ("tmpfs", "磁盘") and storage in (planned, "磁盘")
            and (report["mode"] != "disk" or planned == storage == "磁盘"), "MySQL 介质不符")
    require(report["mysql_identity"] == report["mysql_inventory"] == report["cleanup"] == "pass",
            "MySQL 身份、清单或清理未确认")
    if "mysql_fault_tests" in report["planned_stages"]:
        try:
            verify_faults(report)
        except RuntimeError:
            raise Rejected("故障注入或清理凭证异常") from None
    if report["mode"] != "db-traffic":
        verify_database_phases(report, report["mode"] == "disk")


def verify_window(window, discarded):
    counters = {"SQL", "Failed", "Affected", "BatchRows", "Connect", "Prepare", "Close", "Quit", "Ping", "Turns",
                "Sent", "Received"}
    server = {"Questions", "Received", "Sent", "Connections", "Flush", "Uptime"}

    def check(values, keys):
        require(set(values) == keys and all(type(values[key]) is int and values[key] >= 0 for key in keys),
                "流量计数器缺失或无效")

    require(window["Start"] and duration(window["Seconds"]) and len(window["Nodes"]) == 2, "采样窗口或节点无效")
    for field in ("Before", "After"):
        check(window[field], server)
    for field in ("Checks", "total"):
        check(window[field], counters)
    for node in window["Nodes"]:
        check(node["Total"], counters)
        for row in node["Rows"] or []:
            check({key: row[key] for key in counters}, counters)
            require(all(isinstance(row[key], str) for key in ("Pool", "Business", "Kind")), "流量贡献维度无效")
    total, missing = db_traffic.reconcile(window, False)
    require(total == window["total"] and missing == window["gaps"] and bool(missing) == discarded,
            "流量原始计数与窗口结论不符")
    if discarded:
        require(not db_traffic.validate_work(window, False), "业务失败不得丢弃重采")


def verify_traffic(report):
    traffic = report["traffic"]
    baseline = report["baseline"]
    if baseline is not None:
        require(resolve(baseline) == baseline == report["preflight"]["baseline"]["commit"], "流量基线不符")
    require(traffic["smoke"] is False and not report["shuffle"] and traffic["paired_versions"] is bool(baseline)
            and traffic["errors"] == [] and traffic["windows"], "流量计划不完整")
    builds = traffic["builds"]
    require(set(builds) == {"A", "B"} and all(re.fullmatch("[a-f0-9]{64}", digest) for digest in builds.values())
            and (baseline or builds["A"] == builds["B"]), "流量构建凭证异常")
    for field in ("windows", "discarded"):
        for window in traffic[field]:
            verify_window(window, field == "discarded")
    actual = dict(traffic, errors=[])
    verdict = db_traffic.evaluate(actual)
    require(traffic["verdict"] == verdict and verdict in ("同版基线", "整体及空闲流量达标"), "流量未达标或不可判定")
    require(all(actual[key] == traffic[key] for key in ("comparisons", "write_p95_ms")), "贡献表或配对耗时与原始窗口不符")
    plan = [(arm, test) for arm in ("AB" if baseline else "B") for test in TRAFFIC_CALIBRATIONS]
    discarded = list(traffic["discarded"])
    for scenario, pair, arm in db_traffic.schedule(False):
        for attempt in range(3):
            plan.append((arm if baseline else "B", TRAFFIC_WINDOW))
            if not discarded or [discarded[0][key] for key in ("scenario", "pair", "arm")] != [scenario, pair, arm]:
                break
            require(attempt < 2 and discarded.pop(0)["gaps"], "流量丢弃窗口异常")
    require(not discarded and len(plan) == len(report["go_runs"]), "流量执行次数不符")
    for entry, (arm, test) in zip(report["go_runs"], plan):
        stage, = entry["stages"]
        span(stage, "duration_seconds")
        require(stage["name"] == "go_tests" and stage["status"] == "pass" and entry["build"] == arm
                and entry["test"] == test, "流量实际执行不符")
        verify_go(entry, {GO_PREFIX + test}, report)
        verify_database_phases(entry)


def verify_execution(report, selection, source):
    mode = report["mode"]
    scope = runner_preflight.scope(mode, selection)
    if mode == "db-traffic":
        verify_traffic(report)
    else:
        require(report["baseline"] is None, "流量基线不适用")
    if scope["node"]:
        files = (sorted(path for path in source.files if re.fullmatch(r"(?:web|browser-extension)/[^/]*\.test\.cjs", path))
                 if not selection or selection["node_all"] else selection["node_files"])
        results = report["node_results"]
        require(files and sorted(report["node_files"]) == files == sorted(item["file"] for item in results)
                and report["node"] == "pass" and all(node_passed(item) for item in results), "Node 未执行或覆盖不全")
        totals = {key: sum(item["counts"][key] for item in results) for key in results[0]["counts"]}
        require(report["node_counts"] == totals and all(type(value) is int for value in report["node_counts"].values()),
                "Node 逐文件结果与汇总不一致")
    if scope["go"] and mode != "db-traffic":
        verify_go(report, expected_go(mode, selection, source), report)
    if scope["needs_mysql"]:
        verify_mysql(report)
    else:
        require(report["cleanup"] == ("not_required" if scope["go"] else "not_started"), "清理状态不符")
    browser = report["browser"]
    require(browser["selected"] is scope["accept"], "浏览器选测不符")
    if scope["accept"]:
        probe = report["preflight"]["chromium"]
        pin = re.search(r"^playwright==(\d+\.\d+\.\d+)$", source.read("requirements.txt"), re.MULTILINE)
        require(pin and pin[1] == probe["playwright_version"] and probe["channel"] == "chromium"
                and probe["cleanup"] == "pass" and re.fullmatch(r"\d+(?:\.\d+){3}", probe["version"]), "浏览器预检不符")
        scenarios = [dict(scenario=name, version=probe["version"], playwright_version=pin[1]) for name in ("workspace", "route")]
        require(report["accept"] == browser["status"] == report["tests"][GO_PREFIX + WORKSPACE]["status"] == "pass"
                and browser["scenarios"] == scenarios, "浏览器实际执行不完整或版本不一致")
    else:
        require(browser["status"] == "not_selected" and browser["scenarios"] == [] and "accept" not in report,
                "未选择浏览器却声称已执行")


def verify(report, select):
    if type(report["format_version"]) is not int or report["format_version"] != 1:
        raise ValueError
    require(report["formal"] is True and report["preflight_only"] is False and report["mode"] in MODES,
            "不是正式验收")
    require(report["status"] == "pass" and report["evidence"]["valid"] is True
            and report["evidence"]["reasons"] == [], "验收失败或证据无效")
    span(report, "seconds")
    if not (re.fullmatch("[a-f0-9]{32}", report["run_id"]) and report["host_os"] and report["python_version"]
            and type(report["parallel"]) is int and report["parallel"] in (1, 2, 4, 8)
            and type(report["shuffle"]) is bool and report["end_to_end_seconds"] == report["seconds"]):
        raise ValueError
    commit = resolve(report["commit"])
    require(commit == report["commit"] and resolve(commit, "tree") == report["tree"] and report["worktree"] == "clean",
            "提交或工作树不符")
    base = report["base"]
    if report["mode"] == "affected":
        require(base != commit and resolve(base) == base, "比较基线无效")
    else:
        require(base is None, "比较基线不适用")
    source = Snapshot(commit)
    selection = None
    if report["mode"] == "affected":
        selection = select(source.changes(base), source)
    elif report["mode"] == "delivery":
        selection = dict(python_tests=sorted(PYTHON_SUITES))
    require(json.dumps(report["selection"], sort_keys=True) == json.dumps(selection, sort_keys=True), "选测与提交差异不符")
    coordination = report["coordination"]
    require(report["process_cleanup"] == "pass", "子进程清理未确认")
    require(coordination["parallel_verification"] is False, "并行验证不能代替正式验收")
    if heavy_run(report["mode"], selection):
        require(coordination["status"] == "acquired" and duration(coordination["wait_seconds"])
                and coordination["wait_seconds"] <= report["seconds"]
                and type(coordination["previous_cleanup_unverified"]) is bool, "重型回归协调证据不符")
    else:
        require(coordination["status"] == "not_required", "轻量任务协调状态不符")
    verify_stages(report, selection, source)
    verify_preflight(report, selection, source)
    verify_execution(report, selection, source)


INVALID = (OSError, RuntimeError, LookupError, TypeError, ValueError, AttributeError, ArithmeticError)


def finalize(report, select):
    ran = {stage["name"] for stage in report.get("stages", [])}
    report["not_run"] = [dict(name=name, reason="earlier_failure") for name in report["planned_stages"] if name not in ran]
    evidence = report["evidence"]
    if report["status"] != "pass":
        evidence["reasons"].append(report["status"])
    elif report["formal"]:
        evidence["valid"] = True
        try:
            verify(report, select)
        except Rejected as error:
            evidence["reasons"].append(str(error))
        except INVALID:
            evidence["reasons"].append("缺少必要证据或无法核实")
        if evidence["reasons"]:
            report["status"] = "fail"
            evidence["valid"] = False


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError
    return fields


def review(argv, select):
    parser = SafeParser(prog="./scripts/test.sh verify-report", allow_abbrev=False)
    parser.add_argument("--report", required=True, type=Path)
    parser.add_argument("--commit", required=True)
    parser.add_argument("--base")
    parser.add_argument("--baseline")
    parser.add_argument("--mode", choices=MODES)
    parser.add_argument("--parallel", choices=[1, 2, 4, 8], type=int)
    parser.add_argument("--shuffle", action=argparse.BooleanOptionalAction)
    parser.add_argument("--require-browser", action="store_true")
    parser.add_argument("--require-mysql", action="store_true")
    args = parser.parse_args(argv)
    try:
        report = json.loads(args.report.read_text(encoding="utf-8"), object_pairs_hook=unique_fields)
        verify(report, select)
        target = resolve(args.commit)
        if target != report["commit"]:
            if resolve(target, "tree") == report["tree"]:
                raise Rejected("不同提交同树，仅可在核对历史与基线后作补充依据，不改变归属")
            raise Rejected("提交与文件树不同，不能证明目标版本通过")
        for field in ("mode", "parallel", "shuffle", "base", "baseline"):
            expected = getattr(args, field)
            if expected is not None:
                if field in ("base", "baseline"):
                    expected = resolve(expected)
                require(report[field] == expected, f"指定条件不符：{field}")
        scope = runner_preflight.scope(report["mode"], report["selection"])
        require(not args.require_browser or scope["accept"], "未覆盖浏览器")
        require(not args.require_mysql or scope["needs_mysql"], "未覆盖 MySQL")
    except Rejected as error:
        print(error, file=sys.stderr)
        return 1
    except INVALID:
        print("报告格式、必要字段或本地 Git 对象无法核实", file=sys.stderr)
        return 2
    if report["coordination"].get("previous_cleanup_unverified"):
        print("警告：此前任务清理未确认，请另行复核。", file=sys.stderr)
    print(f"正式证据核验通过：{report['mode']} {target}")
    return 0
