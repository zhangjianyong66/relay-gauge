"""RelayGauge 本机测试。所有需要数据库的模式均独占一个临时 MySQL 进程。"""

from datetime import datetime, timezone
import http.client
from collections import Counter, defaultdict
from contextlib import ExitStack, contextmanager, suppress
import json
import os
from pathlib import Path
import platform
import re
import secrets
import select
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

import db_traffic
import mysql_repeat
import runner_coordination
import runner_evidence as evidence
import runner_preflight
from check_mysql_faults import FaultCode, verify_receipt, verify_self_tests
from exec_test_mysql import INTERRUPTS, SHUTDOWN, child_scope, defer_interrupts, pidfd_call, storage_root
from test_manifest import (FULL_RUNNER_PATHS, NON_DELIVERY_SCRIPTS, OPTIONAL_TESTS,
                           PYTHON_SUITES, TEST_DOMAINS, TRAFFIC_GO_PACKAGE, TRAFFIC_PACKAGE, TRAFFIC_VIEWS, TRAFFIC_WINDOW,
                           classify_go_path, go_packages, verify_python_suites)

FILTERS = {domain["name"]: domain["regex"] for domain in TEST_DOMAINS if domain.get("regex")}
OPTIONAL = frozenset(OPTIONAL_TESTS)
ADMIN = "relaygauge_test_admin"
WORKSPACE = evidence.WORKSPACE
CLI_SMOKE_TIMEOUT = 180


def timestamp():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


@contextmanager
def measured_stage(report, name):
    if "checkpoints" in report and name not in ("orchestrator", "mysql_cleanup"):
        evidence.checkpoint(report, name)
    stage = {"name": name, "started_at": timestamp(), "status": "running"}
    stage_started = time.monotonic()
    report.setdefault("stages", []).append(stage)
    try:
        yield
    except KeyboardInterrupt:
        stage["status"] = "interrupted"
        raise
    except BaseException:
        stage["status"] = "fail"
        raise
    else:
        stage["status"] = "pass"
    finally:
        stage["finished_at"] = timestamp()
        stage["duration_seconds"] = round(time.monotonic() - stage_started, 3)


def git_changed_files(base):
    offline = dict(test_environment(os.environ, "affected"), GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="")

    def paths(*args):
        try:
            return subprocess.check_output(["git", *args], text=True, stderr=subprocess.DEVNULL,
                                           env=offline, timeout=10).split("\0")
        except subprocess.TimeoutExpired:
            raise RuntimeError("Git 选测超时，请核对本地仓库和 --base") from None
        except (OSError, ValueError, subprocess.SubprocessError):
            raise RuntimeError("无法取得选测范围，请核对 Git、本地仓库和 --base") from None

    files = set(paths("diff", "--name-only", "--no-renames", "-z", "--end-of-options", base or "HEAD", "--"))
    files.update(paths("ls-files", "--others", "--exclude-standard", "-z"))
    return sorted(files - {""})


def join_test_regex(parts):
    unique = sorted({part for part in parts if part})
    return "|".join(unique) if unique else None


def go_companion_test_names(path, snapshot=None):
    """Return tests from a same-stem Go test file, or None if no safe target exists."""
    source = Path(path)
    if source.name.endswith("_test.go"):
        test_file = source
    else:
        test_file = source.with_name(source.stem + "_test.go")
    if not (test_file.is_file() if snapshot is None else str(test_file) in snapshot):
        return None
    text = test_file.read_text(encoding="utf-8") if snapshot is None else snapshot.read(str(test_file))
    names = sorted(set(re.findall(r"^func (Test[A-Z][A-Za-z0-9_]*)\s*\(",
                                  text, re.MULTILINE)))
    return (str(test_file), names) if names else None


def node_companion_test(path, snapshot=None):
    """Return the same-stem Node test file when the source has an unambiguous companion."""
    source = Path(path)
    if source.name.endswith(".test.cjs"):
        candidate = source
    else:
        candidate = source.with_name(source.stem + ".test.cjs")
    exists = candidate.is_file() if snapshot is None else str(candidate) in snapshot
    return str(candidate) if exists else None


def affected_selection(paths, source=None):
    whole_package = False
    python_tests = set()
    selection = {
        "paths": paths, "node": False, "go": False, "needs_mysql": False,
        "go_packages": set(), "go_regex": [], "go_test_files": set(),
        "node_files": set(), "node_all": False, "reasons": [], "full": False,
        "tooling": False, "accept": False,
    }

    def reason(message):
        if message not in selection["reasons"]:
            selection["reasons"].append(message)

    for raw_path in paths:
        path = raw_path.replace("\\", "/")
        suites = {suite for suite, inputs in PYTHON_SUITES.items() if path == suite or path in inputs}
        if path in FULL_RUNNER_PATHS or path == ".github/workflows/ci.yml":
            reason(f"{path} 编排或 CI 改动 → 全部 Python 专项")
            python_tests.update(PYTHON_SUITES)
        elif suites:
            for suite in sorted(suites):
                reason(f"{path} → Python 专项 {suite}")
            python_tests.update(suites)
        elif path.startswith(("scripts/", ".githooks/")) and path not in NON_DELIVERY_SCRIPTS:
            reason(f"{path} 未归类 → 全部 Python 专项")
            python_tests.update(PYTHON_SUITES)
        if path == "requirements.txt":
            selection["accept"] = True
            reason("requirements.txt → 浏览器验收依赖")
        if path.startswith(("web/", "browser-extension/", "scripts/accept-", "scripts/seed-codex-overview-",
                            "cmd/", "internal/testupstream/", "internal/routeprobe/", "testdata/test-upstream")) or (
                path.startswith("internal/relaygauge/") and re.search(
                    r"(http|browser|site_egress|station_egress|overview|route_fixture|local_workspace|app_startup|workspace_auth|codex_routes)", path)):
            selection["accept"] = True
        if path.startswith(("web/", "browser-extension/")):
            selection["node"] = True
            target = node_companion_test(path, source)
            if target:
                selection["node_files"].add(target)
                reason(f"{path} → 同名 Node 测试 {target}")
            else:
                selection["node_all"] = True
                reason(f"{path} 无唯一同名 Node 测试 → 全部前端和扩展 Node 测试")
            continue
        if path in {"go.mod", "go.sum"} or path.startswith(("cmd/", "internal/")) and path.endswith(".go"):
            selection["go"] = True
        if path in FULL_RUNNER_PATHS:
            selection["full"] = True
            selection["go"] = True
            selection["tooling"] = True
            reason("测试编排器改动 → 编排器自测和完整回归")
        elif path.startswith("scripts/"):
            selection["tooling"] = True
            reason("辅助脚本改动 → 编排器自测与改动脚本语法检查")
        if path.startswith("deploy/") and ("ranking" in path or path.endswith(".sql")):
            selection["go"] = True
            selection["needs_mysql"] = True
            selection["go_packages"].add("./internal/relaygauge")
            selection["go_regex"].append(FILTERS["billing"])
            reason("数据库/排名部署脚本改动 → billing 专项")
        if path in {"go.mod", "go.sum"} or path.startswith("cmd/") and path.endswith(".go"):
            selection["full"] = True
            selection["needs_mysql"] = True
            selection["go_packages"] = {"./..."}
            selection["go_regex"] = []
            reason("Go 入口或依赖改动 → 全部 Go 回归")
            continue
        if path.startswith("internal/relaygauge/") and path.endswith(".go"):
            selection["go"] = True
            selection["go_packages"].add("./internal/relaygauge")
            domain = classify_go_path(path)
            if domain and domain["name"] == "relaygauge_core":
                whole_package = True
                selection["accept"] = True
                selection["needs_mysql"] = True
                selection["go_regex"] = []
                reason(f"{path} 属于 relaygauge_core 公共入口 → relaygauge 全包测试")
            else:
                target = go_companion_test_names(path, source)
                if target:
                    test_file, names = target
                    selection["go_test_files"].add(test_file)
                    selection["go_regex"].append("^(" + "|".join(re.escape(name) for name in names) + ")$")
                    # Unknown relaygauge domains may still use database fixtures.
                    selection["needs_mysql"] = True if domain is None else bool(domain.get("mysql"))
                    reason(f"{path} → 同名 Go 测试 {test_file}（{len(names)} 个顶层用例）")
                elif domain and domain.get("regex"):
                    selection["needs_mysql"] = bool(domain.get("mysql"))
                    selection["go_regex"].append(domain["regex"])
                    reason(f"{path} 无同名测试文件 → {domain['name']} 测试域专项")
                else:
                    # Unknown changes can affect database-backed behavior; fail safe.
                    whole_package = True
                    selection["needs_mysql"] = True
                    selection["go_regex"] = []
                    reason(f"{path} 无法细分 → 带临时 MySQL 的 relaygauge 全包测试")
            continue
        domain = classify_go_path(path) if path.endswith(".go") else None
        if domain and domain["kind"] == "go_package":
            selection["go"] = True
            selection["needs_mysql"] |= bool(domain.get("mysql"))
            selection["go_packages"].update(domain["packages"])
            reason(f"{path} 属于 {domain['name']} 测试域 → {domain['name']} 包测试")
            continue
        if path.startswith("internal/") and path.endswith(".go"):
            package = "./" + "/".join(Path(path).parts[:2])
            selection["go"] = True
            selection["go_packages"].add(package)
            reason(f"{path} → {package} 测试")

    if selection["full"]:
        selection["node"] = True
        selection["node_all"] = True
        selection["node_files"].clear()
        selection["go_test_files"].clear()
        selection["accept"] = True
        reason("完整回归范围 → 全部 Go 与 Node 测试")
    if selection["accept"]:
        reason("涉及工作台或验收流程 → 本地浏览器、扩展及路线验收")
        selection["needs_mysql"] = True
        selection["go"] = True
        selection["go_packages"].add("./internal/relaygauge")
        selection["go_regex"].append(f"^{WORKSPACE}$")
    if selection["go"] and not selection["go_packages"]:
        selection["go_packages"].add("./internal/relaygauge")
    if any(package != "./internal/relaygauge" for package in selection["go_packages"]):
        selection["go_regex"] = []
        reason("包含独立 Go 包改动 → 该包运行全部测试")
    if selection["go_regex"] and not selection["full"] and not whole_package:
        selection["go_regex"] = [join_test_regex(selection["go_regex"])]
    else:
        selection["go_regex"] = []
    if selection["full"]:
        selection["go_packages"] = {"./..."}
        selection["needs_mysql"] = True
    if whole_package:
        selection["go_test_files"].clear()
    selection["python_tests"] = sorted(python_tests)
    return selection


def mysql(env, sql, bootstrap=False):
    user = "root" if bootstrap else env["PELICAN_TEST_MYSQL_USER"]
    password = "" if bootstrap else env["PELICAN_TEST_MYSQL_PASSWORD"]
    return subprocess.run(
        ["mysql", "--no-defaults", "--protocol=socket", "-BN",
         "--connect-timeout=3", "-S", env["PELICAN_TEST_MYSQL_SOCKET"], "-u", user],
        input=sql, text=True, stdout=subprocess.PIPE, check=True, timeout=10,
        stderr=subprocess.DEVNULL if env.get("RELAYGAUGE_TEST_DIAGNOSTIC") else None,
        # MySQL 8.0 still reads .mylogin.cnf with --no-defaults and lacks
        # --no-login-paths. Use a path that cannot contain a login file.
        env={**env, "MYSQL_TEST_LOGIN_FILE": "/dev/null/.mylogin.cnf", "MYSQL_PWD": password},
    ).stdout.strip()


def check_socket(path, pid):
    # A forwarded socket can also be a local file. Verify the listening process.
    with socket.socket(socket.AF_UNIX) as conn:
        conn.connect(path)
        peer, _, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if pid <= 0 or peer != pid:
        raise RuntimeError("socket 未连接本次启动的 mysqld")


def snapshot(env, datadir, pid):
    path = env["PELICAN_TEST_MYSQL_SOCKET"]
    if env["PELICAN_TEST_MYSQL_USER"] != ADMIN or not env["PELICAN_TEST_MYSQL_PASSWORD"]:
        raise RuntimeError("需要专用测试账号")
    check_socket(path, pid)
    identity = mysql(env, "SELECT @@hostname, @@socket, @@server_uuid, CURRENT_USER(), @@datadir, @@skip_networking")
    host, server_socket, uuid, account, directory, offline = identity.split("\t")
    if (host != socket.gethostname() or not Path(path).samefile(server_socket) or not uuid
            or account != ADMIN + "@localhost" or Path(directory) != datadir or offline != "1"):
        raise RuntimeError("MySQL 测试实例身份异常")
    databases = mysql(env, "SHOW DATABASES").splitlines()
    for name in databases:
        if name not in ("information_schema", "mysql", "performance_schema", "sys") and not re.fullmatch(
                r"pelican_test_[0-9a-f]{16}", name):
            raise RuntimeError("实例包含非测试数据库，停止写入")
    accounts = mysql(env, "SELECT user, host FROM mysql.user ORDER BY user, host")
    return identity, sorted(databases), accounts


def create_table_seconds(env):
    # The disposable server has no other clients doing DDL. This timer is
    # part of store startup, not an additional interval to add to it.
    value = mysql(env, """SELECT SUM_TIMER_WAIT FROM performance_schema.events_statements_summary_global_by_event_name
                         WHERE EVENT_NAME='statement/sql/create_table'""")
    return int(value) / 1e12 if value else 0


class GuardExited(RuntimeError):
    pass


class MySQLProcess:
    def __init__(self):
        self.reset()

    def reset(self):
        self.guard = None
        self.pid = None
        self.pidfd = None
        self.tail = b""
        self.recovered = False

    def shutdown_confirmed(self):
        if self.guard is None:
            return True
        status = self.guard.poll()
        return status is not None and (status == 0 or self.recovered)

    def receive_pid(self):
        if not select.select([self.guard.stdout], [], [], 10)[0]:
            raise RuntimeError("临时 MySQL PID 交接超时")
        identity = self.guard.stdout.readline()
        if not identity.strip().isdigit():
            raise RuntimeError("临时 MySQL 未启动")
        self.pid = int(identity)
        try:
            descriptor = pidfd_call("pidfd_open", self.pid, 0)
        except ProcessLookupError:
            return
        try:
            status = Path(f"/proc/{self.pid}/status").read_text()
            if f"PPid:\t{self.guard.pid}" in status.splitlines():
                self.pidfd = descriptor
        except (FileNotFoundError, ProcessLookupError):
            pass
        finally:
            if self.pidfd is None:
                os.close(descriptor)

    def recover_server(self):
        if self.pidfd is None:
            return
        with suppress(ProcessLookupError):
            pidfd_call("pidfd_send_signal", self.pidfd, signal.SIGKILL, None, 0)
        self.recovered = bool(select.select([self.pidfd], [], [], 10)[0])

    def terminate(self):
        with suppress(BrokenPipeError):
            os.write(self.guard.stdin.fileno(), SHUTDOWN)

    def stop(self, initializing):
        running = self.guard.poll() is None
        try:
            if self.pid is not None and not initializing and running:
                self.terminate()
                self.guard.wait(timeout=20)
        finally:
            self.guard.stdin.close()
            try:
                if self.guard.wait(timeout=10):
                    self.recover_server()
                    raise GuardExited("临时 MySQL 看护进程异常退出")
            except subprocess.TimeoutExpired:
                self.recover_server()
                if self.recovered:
                    self.guard.kill()
                else:
                    self.guard.send_signal(signal.SIGCONT)
                try:
                    self.guard.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    raise RuntimeError("临时 MySQL 看护进程未退出") from None
                raise RuntimeError("临时 MySQL 看护进程清理超时") from None
            result = self.guard.stdout.readline()
            self.tail = self.guard.stdout.read()
        if self.pid is None or (initializing and running):
            return
        if not result:
            raise RuntimeError("临时 MySQL 看护进程异常退出")
        status, requested = map(int, result.split())
        if initializing and status:
            raise subprocess.CalledProcessError(status, ["mysqld", "--initialize-insecure"])
        if not initializing and (not requested or status not in (0, -signal.SIGTERM)):
            raise RuntimeError(f"临时 MySQL 异常退出 ({status})")

    @contextmanager
    def run(self, args, env, initializing=False):
        launcher = Path(__file__).with_name("exec_test_mysql.py")
        command = [sys.executable, "-I", "-S", str(launcher), *args]
        self.reset()
        try:
            with defer_interrupts():
                self.guard = subprocess.Popen(command, env=env, start_new_session=True,
                                              stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                              stderr=subprocess.DEVNULL)
                self.receive_pid()
            yield self.guard
        finally:
            if self.guard is not None:
                with defer_interrupts(), self.guard.stdout:
                    try:
                        self.stop(initializing)
                    finally:
                        if self.pidfd is not None:
                            os.close(self.pidfd)
                            self.pidfd = None


def initialize_mysql(instance, args, env, storage):
    try:
        with instance.run([*args, "--initialize-insecure"], env, initializing=True) as guard:
            guard.wait(timeout=60)
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired, OSError):
        if storage == "tmpfs" and instance.shutdown_confirmed():
            return False
        raise
    return True


def remove_mysql_directory(work):
    shutil.rmtree(work)
    if os.path.lexists(work):
        raise RuntimeError("临时 MySQL 目录残留")


@contextmanager
def temporary_mysql(env, disk, diagnostic=None):
    with mysql_attempt(env, disk, diagnostic) as current:
        if current is not None:
            yield current
            return
    print("mysqld 无法在 tmpfs 初始化，改用私有磁盘临时目录", file=sys.stderr)
    with mysql_attempt(env, True, diagnostic) as fallback:
        yield fallback


@contextmanager
def mysql_attempt(env, disk, diagnostic):
    parent, storage = storage_root(disk)
    instance = MySQLProcess()
    work = None
    try:
        try:
            with defer_interrupts():
                work = tempfile.mkdtemp(prefix="relaygauge-test-", dir=parent)
                if diagnostic is not None:
                    diagnostic['instance_removed'] = False
            root = Path(work)
            data = root / "data"
            data.mkdir()
        except OSError:
            if storage != "tmpfs":
                raise
            yield None
            return
        path = str(root / "mysql.sock")
        env["PELICAN_TEST_MYSQL_PASSWORD"] = secrets.token_hex(24)
        env.update(PELICAN_TEST_MYSQL_SOCKET=path, PELICAN_TEST_MYSQL_USER=ADMIN,
                   RELAYGAUGE_TEST_PARALLEL_DB="1", RELAYGAUGE_TEST_MYSQL_STORAGE=storage, TMPDIR=work)
        args = ["--no-defaults", f"--datadir={data}", f"--tmpdir={work}",
                f"--socket={path}", f"--pid-file={work}/mysqld.pid", "--secure-file-priv=NULL",
                "--skip-networking", "--mysqlx=OFF", "--log-error-verbosity=1"]
        if not initialize_mysql(instance, args, env, storage):
            yield None
            return
        with instance.run(args, env) as guard:
            deadline = time.monotonic() + 30
            while not Path(path).is_socket():
                if guard.poll() is not None or time.monotonic() >= deadline:
                    raise RuntimeError("临时 MySQL 未就绪")
                time.sleep(0.05)
            check_socket(path, instance.pid)
            env["RELAYGAUGE_TEST_MYSQL_PID"] = str(instance.pid)
            mysql(env, f"""
                CREATE USER '{ADMIN}'@'localhost' IDENTIFIED BY '{env["PELICAN_TEST_MYSQL_PASSWORD"]}';
                GRANT ALL ON *.* TO '{ADMIN}'@'localhost' WITH GRANT OPTION;
                ALTER USER 'root'@'localhost' ACCOUNT LOCK;
            """, bootstrap=True)
            print(f"临时 MySQL 已启动，PID {instance.pid}，存储 {storage}", flush=True)
            yield data, instance.pid
    except Exception as error:
        codes = sorted(set(re.findall(rb"\bMY-\d{6}\b", instance.tail)))
        if codes:
            print("临时 MySQL 错误码:", b", ".join(codes).decode(), file=sys.stderr)
        if isinstance(error, subprocess.TimeoutExpired) and error.cmd == getattr(instance.guard, "args", None):
            raise subprocess.TimeoutExpired(["mysqld"], error.timeout) from None
        raise
    finally:
        with defer_interrupts():
            if not instance.shutdown_confirmed():
                raise RuntimeError("无法确认临时 MySQL 退出，保留本轮目录等待复核")
            if work:
                remove_mysql_directory(work)
                if diagnostic is not None:
                    diagnostic['instance_removed'] = True


def run_mysql_fault(phase, storage):
    with defer_interrupts(), tempfile.TemporaryDirectory() as work:
        path = Path(work) / "receipt.json"
        command = [sys.executable, "scripts/test_mysql_lifecycle.py", phase, "--receipt", str(path)]
        if storage == "tmpfs":
            command.append("--tmpfs")
        try:
            subprocess.run(command, env=test_environment(os.environ, "quick"), check=True)
        except subprocess.CalledProcessError as error:
            raise subprocess.CalledProcessError(error.returncode, ["MySQL 故障注入", phase]) from None
        try:
            receipt = json.loads(path.read_text())
        except (OSError, ValueError):
            raise RuntimeError(f"缺少有效的 MySQL 故障凭证: {phase}") from None
        verify_receipt(receipt, phase, storage)
        return receipt


@contextmanager
def database(mode, env, report, fault_tests=False, *, deadline=None):
    if mode == "quick":
        report["cleanup"] = "not_required"
        for key in list(env):
            if key.startswith(("PELICAN_TEST_", "RELAYGAUGE_TEST_")) or key == "RELAYGAUGE_LIVE_PRICE_TEST":
                del env[key]
        yield
        return
    if os.getuid() == 0:
        raise RuntimeError("请以普通用户运行数据库测试")
    report["cleanup"] = "unverified"
    report.update(mysql_identity="unverified", mysql_inventory="unverified")
    failure = None
    diagnostic = report.get('diagnostic')
    with measured_stage(report, "mysql_lifecycle"):
        instances = ExitStack()
        try:
            with measured_stage(report, "mysql_startup"), mysql_repeat.limit(deadline):
                instance = temporary_mysql(env, False, diagnostic) if diagnostic else temporary_mysql(env, mode == "disk")
                data, pid = instances.enter_context(instance)
                report["mysql_storage"] = env.get("RELAYGAUGE_TEST_MYSQL_STORAGE", "unknown")
            with mysql_repeat.limit(deadline):
                before = snapshot(env, data, pid)
            report["mysql_identity"] = "pass"

            def inventory():
                current = snapshot(env, data, pid)
                return dict(identity=current[0] == before[0], databases=current[1] == before[1],
                            accounts=current[2] == before[2])

            try:
                if fault_tests:
                    with measured_stage(report, "mysql_fault_tests"):
                        report["mysql_faults"] = []
                        report["mysql_fault_evidence"] = []
                        for phase in ("initialize", "running", "guard"):
                            report["mysql_fault_cleanup"] = "unverified"
                            started = time.monotonic()
                            try:
                                receipt = run_mysql_fault(phase, report["mysql_storage"])
                            except subprocess.CalledProcessError as error:
                                code = FaultCode.from_exit(error.returncode)
                                report['mysql_fault_failure'] = dict(
                                    phase=phase, code=code.name, elapsed_ms=round((time.monotonic() - started) * 1000))
                                raise
                            report["mysql_fault_cleanup"] = "pass"
                            if snapshot(env, data, pid) != before:
                                raise RuntimeError("故障注入影响了并行实例")
                            report["mysql_fault_evidence"].append(receipt)
                            report["mysql_faults"].append(receipt["phase"])
                yield inventory
            except (Exception, KeyboardInterrupt) as error:
                # Finish verification and instance teardown even on a test failure.
                failure = error
            if snapshot(env, data, pid) == before:
                report["mysql_inventory"] = "pass"
                print("MySQL 实例、库和账号清单复核通过")
            elif isinstance(failure, KeyboardInterrupt):
                print("测试已中断，正在回收整个临时实例", file=sys.stderr)
            else:
                raise RuntimeError("测试前后的实例、库或账号清单不一致，请检查本次残留") from failure
        except mysql_repeat.Deadline:
            if diagnostic and diagnostic.get('instance_removed'):
                report['cleanup'] = 'pass'
            raise
        finally:
            with defer_interrupts():
                if "mysql_storage" in report:
                    with measured_stage(report, "mysql_cleanup"):
                        instances.close()
                    if "checkpoints" in report:
                        evidence.checkpoint(report, "mysql_cleanup", stop=False)
                else:
                    instances.close()
    report["cleanup"] = report.get("mysql_fault_cleanup", "pass")
    if failure is not None:
        raise failure


def test_environment(source, mode):
    allowed = set()
    if mode not in ('quick', 'delivery'):
        allowed.update({"RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_ROWS", "RELAYGAUGE_RANKING_WRITES"})
    if mode == "full":
        allowed.update({"PELICAN_TEST_BACKUP_DIR", "RELAYGAUGE_TEST_CODEX"})
        allowed.update("PELICAN_TEST_WORKBENCH_" + name for name in runner_preflight.WORKBENCHES)
    env = {k: v for k, v in source.items() if (k in allowed or not k.startswith(("PELICAN_", "MYSQL_", "RELAYGAUGE_")))
           and k.lower() not in ("http_proxy", "https_proxy", "all_proxy", "no_proxy", "pythonoptimize")}
    env["GOFLAGS"] = ""
    env["TZ"] = "UTC"
    return env


@contextmanager
def local_upstream(env, mode):
    if not mode:
        yield
        return
    root = Path(env["TMPDIR"])
    binary = root / "test-upstream"
    child_env = {k: v for k, v in env.items() if not k.startswith(("PELICAN_", "RELAYGAUGE_"))}
    subprocess.run(["go", "build", "-o", binary, "./cmd/test-upstream"], env=child_env, check=True)
    log = root / "upstream.log"
    with log.open("x") as stream:
        proc = subprocess.Popen([binary, "-listen", "127.0.0.1:0"], env=child_env, stderr=stream, start_new_session=True)
    try:
        deadline = time.monotonic() + 10
        while proc.poll() is None and time.monotonic() < deadline:
            line, sep, _ = log.read_text().partition("\n")
            if sep:
                entry = json.loads(line)
                address = entry.get("address", "")
                if entry.get("event") == "test_upstream.listening" and re.fullmatch(r"127\.0\.0\.1:[1-9]\d{0,4}", address):
                    break
                raise RuntimeError("模拟上游监听地址无效")
            time.sleep(0.05)
        else:
            raise RuntimeError("模拟上游启动失败")
        conn = http.client.HTTPConnection(address, timeout=3)
        try:
            conn.request("GET", "/healthz")
            if conn.getresponse().status != 200:
                raise RuntimeError("模拟上游健康检查失败")
        finally:
            conn.close()
        env.update(RELAYGAUGE_TEST_SESSION=mode, RELAYGAUGE_TEST_PYTHON=sys.executable,
                   RELAYGAUGE_TEST_UPSTREAM="http://" + address)
        print(f"本地模拟上游已启动 http://{address}", flush=True)
        yield
    finally:
        if proc.poll() is not None:
            raise RuntimeError("模拟上游意外退出")
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise


def unexpected_skips(tests, mode="full", inputs=()):
    return [name for name, result in tests.items() if result["status"] == "skip"
            and (not evidence.expected_skip(name, mode, inputs) or result.get("reason") == "unexpected_skip")]


def run_go(args, env, selection, report):
    timeout = "0" if args.mode == "serve" else "40m"
    command = ["go", "test", "-json", f"-timeout={timeout}", f"-parallel={args.parallel}"]
    if args.mode != "quick" or report.get("formal"):
        command.append("-count=1")
    if args.mode != "quick":
        env["RELAYGAUGE_TEST_TIMINGS"] = "1"
    if args.mode == "race":
        command.extend(["-race", db_traffic.race_view_overlay(Path(env["TMPDIR"]).resolve())])
    if args.mode in ("serve", "accept"):
        command.extend(["-run", f"^{WORKSPACE}$"])
    elif args.mode in FILTERS:
        command.extend(["-run", FILTERS[args.mode]])
    elif args.mode == "affected" and selection and selection.get("go_regex"):
        command.extend(["-run", selection["go_regex"][0]])
    if args.shuffle:
        command.append("-shuffle=on")
    command.extend(go_packages(args.mode, selection))
    print(" ".join("-overlay=<views>" if arg.startswith("-overlay=") else arg for arg in command), flush=True)
    execute_go(command, args, env, selection, report)


def go_events(proc, sampling):
    while True:
        try:
            line = next(proc.stdout, None)
        except KeyboardInterrupt as error:
            if sampling and proc.poll() is None:
                raise db_traffic.SamplingInterrupted from error
            raise
        if line is None:
            return
        event = json.loads(line)
        if sampling and (event['Action'] in ('pass', 'skip', 'fail', 'build-fail')
                         or 'DB_TRAFFIC ' in event.get('Output', '')):
            sampling = False
        yield event


def execute_go(command, args, env, selection, report, *, compiled_test=None, compiled_cwd=None):
    tests, phases, logs = {}, Counter(), defaultdict(list)
    diagnostic = args.mode == "mysql-repeat"
    report.update(shuffle_seeds={}, go_packages={}, go_started=[])
    parallel = [int(arg.split("=")[1]) for arg in command if str(arg).startswith(("-parallel=", "-test.parallel="))]
    if len(parallel) == 1:
        report["go_parallel"] = parallel[0]
    timings = defaultdict(Counter)
    payload = None
    started = time.monotonic()
    measure_ddl = args.mode not in ("quick", "disk") and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    ddl_before = create_table_seconds(env) if measure_ddl else 0
    proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE, text=True, start_new_session=True,
                            stderr=subprocess.DEVNULL if diagnostic else None,
                            cwd=(compiled_cwd or TRAFFIC_PACKAGE) if compiled_test else None)
    try:
        for event in go_events(proc, compiled_test in (TRAFFIC_WINDOW, TRAFFIC_VIEWS)):
            if diagnostic:
                mysql_repeat.observe(report, event)
            package = event.get("Package", "")
            test = event.get("Test", "")
            name = package + "/" + test
            action = event["Action"]
            output = event.get("Output", "")
            if action == "run" and test and "/" not in test:
                report["go_started"].append(name)
            if not test and action in ("pass", "fail", "skip"):
                report["go_packages"][package] = action
            if action == "build-output" and not diagnostic:
                print(output, file=sys.stderr, end="")
                continue
            if output:
                if test == WORKSPACE and env.get("RELAYGAUGE_TEST_SESSION") == "accept":
                    browser = re.fullmatch(r"browser_passed (workspace|route) (\d+(?:\.\d+){3}) (\d+\.\d+\.\d+)", output.strip())
                    if browser:
                        report["browser"]["scenarios"].append(dict(scenario=browser[1], version=browser[2],
                                                                  playwright_version=browser[3]))
                if test == WORKSPACE and env.get("RELAYGAUGE_TEST_SESSION") and not output.startswith(("===", "---", "    ")):
                    print(output, end="", flush=True)
                if not diagnostic:
                    logs[name].append(output)
                seed = re.fullmatch(r"-test.shuffle (-?\d+)", output.strip())
                if seed and not diagnostic:
                    report["shuffle_seeds"][package] = int(seed[1])
                    print(package, output.strip())
                phase = re.search(r"test_phase (\w+) (\d+)", output)
                if phase and (not diagnostic or phase[1] in mysql_repeat.DATABASE_PHASES):
                    if diagnostic:
                        report["phase_counts"][phase[1]] += 1
                    phases[phase[1]] += int(phase[2])
                    timings[name][phase[1]] += int(phase[2])
            if action in ("fail", "build-fail") and not compiled_test:
                # A crash can terminate a package without a final test event.
                for key, lines in logs.items():
                    if key == name or (not test and key.startswith(package + "/")):
                        print("".join(lines), file=sys.stderr)
            if test and action in ("pass", "fail", "skip"):
                if name in tests:
                    raise RuntimeError("Go 用例重复结束，无法核实结果")
                if test == compiled_test and not diagnostic:
                    payload = "".join(logs[name])
                tests[name] = dict(status=action, seconds=event.get("Elapsed", 0))
                if name in timings:
                    tests[name]["phases"] = {k: v / 1e6 for k, v in timings[name].items()}
                if action == "skip":
                    category = evidence.expected_skip(name, args.mode, report.get("optional_inputs", ()))
                    if category == "quick_mysql" and not any(line.strip().endswith(
                            "run ./scripts/test.sh full for a disposable MySQL instance") for line in logs[name]):
                        category = None
                    reason = "基准测试不允许跳过" if compiled_test else (category or "unexpected_skip")
                    tests[name]["reason"] = reason
                    if category:
                        tests[name]["skip_category"] = category
                    if args.mode != "quick" and not diagnostic:
                        print(f"跳过 {test}  {reason}")
                logs.pop(name, None)
        status = proc.wait()
    finally:
        if diagnostic and proc.returncode is None:
            with suppress(ProcessLookupError):
                os.killpg(proc.pid, signal.SIGKILL)
            proc.wait()
        if proc.poll() is None:
            if args.mode == "serve" and (Path(env["TMPDIR"]) / "workspace").is_dir():
                (Path(env["TMPDIR"]) / "workspace" / "stop").touch()
            else:
                with suppress(ProcessLookupError):
                    os.killpg(proc.pid, signal.SIGTERM)
            try:
                # Keep draining go test's JSON output during graceful teardown.
                proc.communicate(timeout=10)
            except subprocess.TimeoutExpired:
                with suppress(ProcessLookupError):
                    os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
        proc.stdout.close()
        report.update(tests=tests, go_exit=proc.returncode,
                      phases={phase: value / 1e6 if diagnostic else round(value / 1e6, 3)
                              for phase, value in phases.items()})
    elapsed = round(time.monotonic() - started, 3)
    seconds = report['phases']
    ddl = round(create_table_seconds(env) - ddl_before, 3) if measure_ddl else None
    report.update(go_seconds=elapsed, create_table_seconds=ddl)
    if diagnostic:
        return
    if compiled_test:
        if status or payload is None or not phases['create_database'] or any(
                result['status'] != 'pass' for result in tests.values()):
            raise RuntimeError(f"{compiled_test} 未成功执行或缺少建库记录，不能判定")
        return payload
    print(f"Go 用时 {elapsed} 秒（含子用例）", dict(Counter(x["status"] for x in tests.values())))
    if args.mode == "quick":
        print("快速模式未执行 MySQL 集成和外部验收，不能替代 full")
    print("最慢的 20 项（父子用例耗时可能重叠）")
    for name in sorted(tests, key=lambda n: tests[n]["seconds"], reverse=True)[:20]:
        if tests[name]["seconds"]:
            print(f'{tests[name]["seconds"]:7.2f}s  {name.removeprefix("relaygauge/internal/")}')
    if seconds:
        print("测试准备和清理累计秒数（含并行）", seconds)
    if ddl is not None:
        print(f"其中 CREATE TABLE 累计 {ddl} 秒")
    inputs = report.get("optional_inputs", ())
    if env.get("RELAYGAUGE_TEST_SESSION") == "accept":
        report["accept"] = tests.get("relaygauge/internal/relaygauge/" + WORKSPACE, {}).get("status", "not_run")
        report["browser"]["status"] = report["accept"]
        if report["accept"] != "pass":
            raise RuntimeError("本地工作台验收未执行或失败")
    if status or not tests:
        raise RuntimeError(f"Go 测试未通过或没有执行用例 ({status})")
    requires_database = args.mode not in ("quick",) and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    if unexpected_skips(tests, args.mode, inputs) or not all(
            evidence.consistent_condition(name, tests, args.mode, inputs) for name in tests if tests[name]["status"] != "skip"):
        raise RuntimeError("Go 用例执行条件不符或有非预期跳过项")
    if requires_database and not phases["create_database"]:
        raise RuntimeError("MySQL 未执行")


def verify_cli_smoke(events):
    expected = {"TestAstraCLI", "TestAstraCLI/offline_features", "TestAstraCLI/high"}
    actions = defaultdict(list)
    for line in events:
        event = json.loads(line)
        action = event["Action"]
        if action in ("run", "pass", "fail", "skip", "build-fail"):
            if event.get("Package") != evidence.GO_PREFIX.rstrip("/"):
                raise RuntimeError("CLI 窄测包不符")
            actions[event.get("Test", "")].append(action)
    if actions.pop("", None) != ["pass"] or actions != dict.fromkeys(expected, ["run", "pass"]):
        raise RuntimeError("CLI 窄测失败、跳过或覆盖不足")


def cli_smoke(argv):
    parser = evidence.SafeParser(prog="./scripts/test.sh cli-smoke", allow_abbrev=False,
                                 description="使用 RELAYGAUGE_TEST_CODEX 窄测离线开关、模拟请求及进程回收，不作正式验收。")
    parser.parse_args(argv)
    binary = os.environ.get("RELAYGAUGE_TEST_CODEX", "")
    if not os.path.isabs(binary) or not os.access(binary, os.X_OK) or not os.path.isfile(binary):
        raise RuntimeError("请用 RELAYGAUGE_TEST_CODEX 指定已审核的 CLI 可执行文件绝对路径")
    env = test_environment(os.environ, "quick")
    env.update(RELAYGAUGE_TEST_CODEX=binary, GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
    command = ["go", "test", "-json", "-count=1", "-timeout=2m", "-run",
               "^TestAstraCLI$/^(offline_features|high)$", TRAFFIC_PACKAGE]
    try:
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryFile(mode="w+", dir=root) as events:
            env.update(TMPDIR=root, GOTMPDIR=root)
            with child_scope({}, independent=True):
                subprocess.run(command, env=env, stdout=events, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL,
                               timeout=CLI_SMOKE_TIMEOUT, start_new_session=True, check=True)
            events.seek(0)
            verify_cli_smoke(events)
    except subprocess.TimeoutExpired:
        raise RuntimeError("CLI 窄测超时") from None
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        raise RuntimeError("无法运行 CLI 窄测，请核对本机 Go、依赖和 CLI") from None
    print("CLI 离线开关、模拟请求与进程回收通过，不替代 full")


def parse_args(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if argv[:1] == ["mysql-repeat"]:
        return mysql_repeat.parse(argv[1:])
    parser = evidence.SafeParser(prog="./scripts/test.sh", allow_abbrev=False,
                                     epilog="只读核验：verify-report --help；隔离诊断：mysql-repeat --help 或 cli-smoke --help")
    parser.add_argument("mode", choices=[*evidence.MODES, "serve"])
    parser.add_argument("--baseline", help="db-traffic 对照的本地可信 Git 提交，默认同版本自对照")
    parser.add_argument("--smoke", action="store_true", help="db-traffic 短窗诊断，不能用于验收")
    traffic_mode = parser.add_mutually_exclusive_group()
    traffic_mode.add_argument("--views", action="store_true", help="仅回放四个独立页面场景，不参与加权或正式总体验收")
    traffic_mode.add_argument("--mixed-only", action="store_true", help="仅执行同构建的四个混合短窗，用于本机诊断")
    traffic_mode.add_argument("--reads", action="store_true", help="仅执行 db-traffic 单次读取及规模并发矩阵")
    traffic_mode.add_argument("--pools", action="store_true", help="仅对照同一构建的数据库连接策略")
    checkpoint = parser.add_mutually_exclusive_group()
    checkpoint.add_argument("--checkpoint", type=Path, help="逐窗写入新的流量断点目录")
    checkpoint.add_argument("--resume", type=Path, help="从已有流量断点目录继续同一排程")
    parser.add_argument("--parallel", type=int, choices=[1, 2, 4, 8], default=8)
    parser.add_argument("--shuffle", action="store_true", help="随机运行 Go 用例，显示种子")
    parser.add_argument("--report", type=Path, help="保存阶段结果、计时和 Go 用例状态到新 JSON 文件")
    parser.add_argument("--formal", action="store_true", help="正式验收，要求干净版本和新报告")
    parser.add_argument("--wait-seconds", type=int, help="重型回归冲突时限时等待，默认立即失败")
    parser.add_argument("--parallel-verification", action="store_true", help="仅用于并发隔离与清理验证，必须记录报告")
    parser.add_argument("--base", help="affected 模式的 Git 比较基线，默认 HEAD")
    action = parser.add_mutually_exclusive_group()
    action.add_argument("--dry-run", action="store_true", help="只显示 affected 模式选择结果，不运行测试")
    action.add_argument("--preflight", action="store_true", help="只预检本轮依赖，不运行测试或启动数据库")
    args = parser.parse_args(argv)
    if args.wait_seconds is not None and not 1 <= args.wait_seconds <= 86400:
        parser.error("--wait-seconds 应为 1 至 86400 秒")
    if args.parallel_verification and (not args.report or args.formal or args.preflight or args.dry_run):
        parser.error("并行验证需要 --report，不能用于正式验收、预检或预览")
    if (args.reads or args.pools) and (args.mode != "db-traffic" or args.formal or args.baseline is not None
                       or args.checkpoint or args.resume or not (args.report or args.preflight)):
        parser.error("--reads、--pools 仅用于独立 db-traffic --report 或预检，不与双版本、正式验收、混合短窗或断点合用")
    if args.mode == "db-traffic" and args.shuffle:
        parser.error("db-traffic 使用固定配对顺序，不支持 --shuffle")
    if args.views and (args.mode != 'db-traffic' or args.formal):
        parser.error("--views 仅用于 db-traffic 页面专项，不能与 --mixed-only 或 --formal 合用")
    if args.mixed_only and (args.mode != 'db-traffic' or not args.smoke or args.baseline is not None
                            or args.checkpoint or args.resume):
        parser.error("--mixed-only 仅用于 db-traffic --smoke，不能指定基线或断点")
    if args.mode != "db-traffic" and (args.baseline is not None or args.smoke or args.checkpoint or args.resume):
        parser.error("--baseline、--smoke、--checkpoint 和 --resume 只适用于 db-traffic")
    if args.checkpoint and (args.checkpoint.exists() or args.checkpoint.is_symlink() or not args.checkpoint.parent.is_dir()):
        parser.error("断点目录必须是已有目录下的新目录")
    if args.resume and not (args.resume / 'manifest.json').is_file():
        parser.error("未找到流量断点清单")
    if args.formal and (not args.report or args.preflight or args.dry_run or args.smoke or args.resume or args.mode == "serve"):
        parser.error("正式验收要求 --report 新文件，不能仅预检、预览、冒烟、续跑或手动调试")
    if args.formal and args.mode == "affected" and not args.base:
        parser.error("正式 affected 必须提供 --base")
    if args.report and (os.path.lexists(args.report) or not args.report.parent.is_dir()):
        parser.error("报告路径应为已有目录下的新文件")
    root = args.resume or args.checkpoint
    if root and args.report and args.report.resolve().is_relative_to(root.resolve()):
        parser.error("报告必须写在流量断点目录之外")
    if args.mode != "affected" and (args.base or args.dry_run):
        parser.error("--base 和 --dry-run 只适用于 affected 模式")
    return args


def selected_files(paths, source=None):
    selection = affected_selection(paths, source)
    return {key: sorted(value) if isinstance(value, set) else value for key, value in selection.items()}


def select_tests(args, report):
    selection = None
    if args.mode in ("affected", "delivery"):
        verify_python_suites()
    if args.mode == "delivery":
        selection = {"python_tests": sorted(PYTHON_SUITES)}
    if args.mode == "affected":
        try:
            report["base"] = evidence.resolve(args.base or "HEAD")
        except RuntimeError:
            if args.formal:
                raise
        if args.formal and report["base"] == report["commit"]:
            raise RuntimeError("正式 affected 不允许与自身比较")
        selection = selected_files(git_changed_files(report["base"] or args.base))
    return selection


def announce_selection(selection):
    print("affected 改动文件:")
    for path in selection["paths"]:
        print(f"  - {path}")
    print("affected 测试选择:")
    for reason in selection["reasons"] or ["没有匹配到代码改动"]:
        print(f"  - {reason}")
    print(json.dumps({key: value for key, value in selection.items() if key != "paths"}, ensure_ascii=False, sort_keys=True))


def main():
    if sys.argv[1:2] == ["cli-smoke"]:
        return cli_smoke(sys.argv[2:])
    if sys.argv[1:2] == ["verify-report"]:
        sys.exit(evidence.review(sys.argv[2:], selected_files))
    args = parse_args()
    started = time.monotonic()
    report = dict(format_version=1, run_id=secrets.token_hex(16), started_at=timestamp(), formal=args.formal,
                  evidence=dict(valid=False, reasons=[] if args.formal else ["development"]), checkpoints=[],
                  mode=args.mode, parallel=args.parallel, shuffle=args.shuffle, base=None, baseline=None,
                  python_counts={}, checked_scripts=[], stages=[], planned_stages=[], preflight={},
                  optional_inputs=[], ranking_rows=None,
                  selection=None, status="fail", cleanup="not_started",
                  preflight_only=args.preflight,
                  host_os=platform.system(), python_version=platform.python_version())
    if args.mode == "mysql-repeat":
        report["diagnostic"] = mysql_repeat.plan(args)
    if args.dry_run:
        announce_selection(select_tests(args, report))
        return
    try:
        evidence.checkpoint(report, "before_selection")
        selection = report["selection"] = select_tests(args, report)
        plan = runner_preflight.scope(args.mode, selection)
        env = test_environment(os.environ, args.mode if plan['needs_mysql'] else 'quick')
        if args.mode == 'mysql-repeat':
            env.update(GOPROXY="off", GOSUMDB="off", GOVCS="*:off", RELAYGAUGE_TEST_DIAGNOSTIC="1")
        report.update(optional_inputs=evidence.optional_inputs(env), ranking_rows=evidence.ranking_rows(env))
        if plan['needs_mysql']:
            report['mysql_environment'] = evidence.mysql_environment(env)
        selected = plan['accept']
        report["browser"] = dict(selected=selected, status="not_run" if selected else "not_selected", scenarios=[])
        report["planned_stages"] = evidence.stages(args.mode, selection, args.preflight)
        with runner_coordination.coordinate(args, report, select_tests), child_scope(report):
            if args.mode == "affected":
                announce_selection(selection)
            with measured_stage(report, "orchestrator"):
                with measured_stage(report, "preflight"):
                    runner_preflight.check(args, selection, env, report)
                    report["baseline"] = report["preflight"].get("baseline", {}).get("commit")
                if args.preflight:
                    report["status"] = "preflight_only"
                    print("仅完成环境预检，不代表测试通过。")
                    return
                try:
                    execute(args, selection, env, report)
                finally:
                    evidence.checkpoint(report, "after_cleanup", stop=False)
        report["status"] = "pass"
    except mysql_repeat.Deadline:
        report["diagnostic"]["stop_reason"] = "batch_timeout"
        raise
    except (OSError, subprocess.SubprocessError, ValueError):
        if args.mode == "mysql-repeat":
            raise RuntimeError("隔离诊断环境或子进程异常，请核对阶段与清理状态") from None
        raise
    except KeyboardInterrupt:
        report["status"] = "interrupted"
        raise
    finally:
        evidence.checkpoint(report, "final", stop=False)
        report["finished_at"] = timestamp()
        report["seconds"] = round(time.monotonic() - started, 3)
        report["end_to_end_seconds"] = report["seconds"]
        if args.mode == "mysql-repeat":
            mysql_repeat.summarize(report)
        evidence.finalize(report, selected_files)
        print("阶段耗时基线:")
        for stage in report.get("stages", []):
            print(f'  {stage["name"]}: {stage["status"]}, {stage["duration_seconds"]:.3f}s '
                  f'({stage["started_at"]} – {stage["finished_at"]})')
        print(f'  end_to_end: {report["status"]}, {report["end_to_end_seconds"]:.3f}s '
              f'({report["started_at"]} – {report["finished_at"]})')
        if args.report:
            with args.report.open("x") as stream:
                json.dump(report, stream, indent=2, sort_keys=True)
    if report["status"] == "fail":
        raise RuntimeError("正式证据无效：" + "；".join(report["evidence"]["reasons"]))
    result = f"执行完成，流量判定：{report['traffic']['verdict']}" if args.mode == 'db-traffic' else '通过'
    print(f"{args.mode} {result}，共 {report['seconds']:.2f} 秒")


def captured(command, env, *, stderr=None):
    with tempfile.TemporaryFile(mode='w+', encoding='utf-8') as output:
        result = subprocess.run(command, env=env, stdout=output, stderr=stderr, start_new_session=True)
        output.seek(0)
        result.stdout = output.read()
        return result


def run_node(files, env, report):
    counts = Counter()
    report.update(node="fail", node_files=files, node_results=[], node_counts=counts)
    for path in files:
        with child_scope(report):
            node = captured(["node", "--test", "--test-reporter=tap", path], env, stderr=subprocess.DEVNULL)
        summary = re.findall(r"^# (tests|pass|fail|skipped|cancelled|todo) (\d+)$", node.stdout, re.MULTILINE)
        totals = {key: int(value) for key, value in summary}
        names = re.findall(r"^\s*ok \d+ - (.+)$", node.stdout, re.MULTILINE)
        cases = sum(name not in (path, './' + path, os.path.abspath(path)) for name in names)
        counts.update(totals)
        report["node_results"].append(dict(file=path, exit=node.returncode, counts=totals, cases=cases))
        if len(summary) != 6 or not evidence.node_passed(report["node_results"][-1]):
            raise RuntimeError(f"Node 失败、空跑、跳过或缺少完整结果：{path}")
    report["node"] = "pass"
    print(f"Node 通过 {counts['pass']} 项，覆盖 {len(files)} 个文件", flush=True)


def execute(args, selection, env, report):
    if args.mode == "mysql-repeat":
        deadline = time.monotonic() + args.batch_timeout
        with tempfile.TemporaryDirectory() as directory:
            binary = Path(directory).resolve() / "diagnostic.test"
            run = mysql_repeat.DiagnosticRun(args, env, report, binary, deadline)
            with measured_stage(report, "go_build"):
                mysql_repeat.build(run)
            with database(args.mode, env, report, deadline=deadline) as inventory, measured_stage(report, "go_tests"):
                mysql_repeat.sample(run, inventory, execute_go, timestamp)
        return
    with measured_stage(report, "orchestrator_tests"), child_scope(report):
        report["orchestrator_passed"] = run_framework_tests()
    if args.mode in ("affected", "delivery"):
        if args.mode == "affected" and selection["tooling"]:
            with measured_stage(report, "script_checks"):
                report["checked_scripts"] = check_changed_scripts(selection["paths"], env)
        for suite in selection["python_tests"]:
            with measured_stage(report, suite), child_scope(report):
                print(f"运行 Python 专项 {suite}", flush=True)
                result = captured([sys.executable, "-I", "-B", "scripts/run_python_suite.py", suite], env)
                print(result.stdout, end="")
                result.check_returncode()
                count = re.search(r"^suite_passed=([1-9]\d*)\n\Z", result.stdout, re.MULTILINE)
                if not count:
                    raise RuntimeError("缺少 Python 专项完成凭证")
                report.setdefault("python_counts", {})[suite] = int(count[1])
        if args.mode == "delivery":
            return
    if args.mode == "db-traffic":
        report['orchestrator_count'] = len(report['orchestrator_passed'])
        frozen = db_traffic.freeze(report['baseline'], args.smoke)

        def invoke(binary, environment, test, *, cwd=None):
            evidence.checkpoint(report, "traffic_run")
            entry = dict(build=binary.name, test=test)
            report.setdefault('go_runs', []).append(entry)
            command = ['go', 'tool', 'test2json', '-t', '-p', TRAFFIC_GO_PACKAGE,
                       binary, '-test.v=test2json', '-test.run', f'^{test}$',
                       '-test.timeout=2h' if (args.reads or args.pools) and not args.smoke else '-test.timeout=12m',
                       f'-test.parallel={args.parallel}']
            with measured_stage(entry, 'go_tests'):
                return execute_go(command, args, dict(environment, RELAYGAUGE_TEST_TIMINGS='1'), None, entry,
                                  compiled_test=test, compiled_cwd=cwd)

        @contextmanager
        def traffic_database():
            with database(args.mode, env, report):
                with measured_stage(report, 'db_traffic'), child_scope(report):
                    yield

        if args.pools:
            import db_traffic_pools as experiment
        elif args.reads:
            import db_traffic_reads as experiment
        else:
            experiment = db_traffic
        experiment.run(args, env, report, invoke, frozen, traffic_database())
        return
    plan = runner_preflight.scope(args.mode, selection)
    if plan["node"]:
        with measured_stage(report, "node_tests"):
            if args.mode == "affected" and selection and not selection.get("node_all"):
                files = sorted(selection.get("node_files", ()))
            else:
                files = [str(file) for root in ("web", "browser-extension") for file in sorted(Path(root).glob("*.test.cjs"))]
            if not files:
                raise RuntimeError("affected 选中了 Node 测试但没有可运行的测试文件")
            run_node(files, env, report)
    if plan["go"]:
        db_mode = args.mode if plan["needs_mysql"] else "quick"
        mode = "accept" if plan["accept"] else ("serve" if args.mode == "serve" else None)
        fault_tests = db_mode in ("full", "disk") or bool(selection and selection["full"])
        with database(db_mode, env, report, fault_tests=fault_tests), local_upstream(env, mode):
            with measured_stage(report, "go_tests"), child_scope(report):
                run_go(args, env, selection, report)
    if args.mode == "affected" and not (plan["node"] or plan["go"] or selection["tooling"] or selection["python_tests"]):
        print("affected 未发现需要执行的代码测试。")


def run_framework_tests():
    """Test the test-selection and safety logic before invoking project tests."""
    result = captured([sys.executable, "scripts/test_run_tests.py"], test_environment(os.environ, "quick"))
    result.check_returncode()
    try:
        passed = json.loads(result.stdout)
    except ValueError:
        raise RuntimeError("编排器自测缺少有效结果") from None
    verify_self_tests(passed)
    return passed


def check_changed_scripts(paths, env):
    checked = []
    for path in paths:
        file = Path(path)
        if not file.is_file() or not file.parts or file.parts[0] != "scripts":
            continue
        if file.suffix == ".py":
            subprocess.run([sys.executable, "-m", "py_compile", str(file)], env=env, check=True)
        elif file.suffix == ".sh":
            subprocess.run(["bash", "-n", str(file)], env=env, check=True)
        else:
            continue
        checked.append(path)
    return checked


def interrupt(signum, frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupt)
    signal.signal(signal.SIGHUP, interrupt)
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
