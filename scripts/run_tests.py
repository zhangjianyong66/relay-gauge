"""RelayGauge 本机测试。所有需要数据库的模式均独占一个临时 MySQL 进程。"""

import argparse
import ctypes
from datetime import datetime, timezone
import http.client
from collections import Counter, defaultdict
from contextlib import contextmanager, suppress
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
from check_mysql_faults import verify_receipt, verify_self_tests
from exec_test_mysql import INTERRUPTS, SHUTDOWN
from test_manifest import (FULL_RUNNER_PATHS, GITLEAKS_SUITES, NON_DELIVERY_SCRIPTS, OPTIONAL_TESTS,
                           PYTHON_SUITES, TEST_DOMAINS, TRAFFIC_PACKAGE, classify_go_path, verify_python_suites)

FILTERS = {domain["name"]: domain["regex"] for domain in TEST_DOMAINS if domain.get("regex")}
OPTIONAL = frozenset(OPTIONAL_TESTS)
ADMIN = "relaygauge_test_admin"
WORKSPACE = "TestLocalWorkspaceMySQL"


def timestamp():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


@contextmanager
def measured_stage(report, name):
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
    target = base or "HEAD"
    result = subprocess.run(
        ["git", "diff", "--name-only", "--no-renames", "-z", target, "--"],
        text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
    )
    files = set(result.stdout.split("\0"))
    result = subprocess.run(
        ["git", "ls-files", "--others", "--exclude-standard", "-z"],
        text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
    )
    files.update(result.stdout.split("\0"))
    return sorted(files - {""})


def join_test_regex(parts):
    unique = sorted({part for part in parts if part})
    return "|".join(unique) if unique else None


def go_companion_test_names(path):
    """Return tests from a same-stem Go test file, or None if no safe target exists."""
    source = Path(path)
    if source.name.endswith("_test.go"):
        test_file = source
    else:
        test_file = source.with_name(source.stem + "_test.go")
    if not test_file.is_file():
        return None
    names = sorted(set(re.findall(r"^func (Test[A-Z][A-Za-z0-9_]*)\s*\(",
                                  test_file.read_text(encoding="utf-8"), re.MULTILINE)))
    return (str(test_file), names) if names else None


def node_companion_test(path):
    """Return the same-stem Node test file when the source has an unambiguous companion."""
    source = Path(path)
    if source.name.endswith(".test.cjs"):
        candidate = source
    else:
        candidate = source.with_name(source.stem + ".test.cjs")
    return str(candidate) if candidate.is_file() else None


def affected_selection(paths):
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
        if path.startswith(("web/", "browser-extension/", "scripts/accept-", "scripts/seed-codex-overview-",
                            "cmd/", "internal/testupstream/", "internal/routeprobe/", "testdata/test-upstream")) or (
                path.startswith("internal/relaygauge/") and re.search(
                    r"(http|browser|site_egress|station_egress|overview|route_fixture|local_workspace|app_startup|workspace_auth|codex_routes)", path)):
            selection["accept"] = True
        if path.startswith(("web/", "browser-extension/")):
            selection["node"] = True
            target = node_companion_test(path)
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
                target = go_companion_test_names(path)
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


def storage_root(disk):
    fallback = None
    for path in ("/tmp", "/dev/shm", "/var/tmp"):
        if not os.access(path, os.W_OK | os.X_OK) or os.statvfs(path).f_flag & os.ST_NOEXEC:
            continue
        if shutil.disk_usage(path).free < 1024**3:
            continue
        fs = subprocess.check_output(["stat", "-f", "-c", "%T", path], text=True).strip()
        if fs == "tmpfs":
            if not disk:
                return path, "tmpfs"
        elif fs not in ("ramfs", "nfs", "cifs") and fallback is None:
            fallback = path
    if not fallback:
        raise RuntimeError("缺少可执行且剩余空间至少 1 GiB 的本地临时目录")
    return fallback, "磁盘"


@contextmanager
def defer_interrupts():
    previous = signal.pthread_sigmask(signal.SIG_BLOCK, INTERRUPTS)
    try:
        yield
    finally:
        signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def pidfd_call(name, *args):
    operation = getattr(os if name == "pidfd_open" else signal, name, None)
    if operation:
        return operation(*args)
    libc = ctypes.CDLL(None, use_errno=True)
    result = getattr(libc, name)(*args)
    if result == -1:
        number = ctypes.get_errno()
        raise OSError(number, os.strerror(number))
    return result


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
def temporary_mysql(env, disk):
    with mysql_attempt(env, disk) as current:
        if current is not None:
            yield current
            return
    print("mysqld 无法在 tmpfs 初始化，改用私有磁盘临时目录", file=sys.stderr)
    with mysql_attempt(env, True) as fallback:
        yield fallback


@contextmanager
def mysql_attempt(env, disk):
    parent, storage = storage_root(disk)
    instance = MySQLProcess()
    work = None
    try:
        try:
            work = tempfile.mkdtemp(prefix="relaygauge-test-", dir=parent)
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
def database(mode, env, report, fault_tests=False):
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
    failure = None
    with measured_stage(report, "mysql_lifecycle"):
        with measured_stage(report, "mysql_startup"):
            instance = temporary_mysql(env, mode == "disk")
            data, pid = instance.__enter__()
            report["mysql_storage"] = env.get("RELAYGAUGE_TEST_MYSQL_STORAGE", "unknown")
        try:
            before = snapshot(env, data, pid)
            try:
                if fault_tests:
                    with measured_stage(report, "mysql_fault_tests"):
                        report["mysql_faults"] = []
                        report["mysql_fault_evidence"] = []
                        for phase in ("initialize", "running", "guard"):
                            report["mysql_fault_cleanup"] = "unverified"
                            receipt = run_mysql_fault(phase, report["mysql_storage"])
                            report["mysql_fault_cleanup"] = "pass"
                            if snapshot(env, data, pid) != before:
                                raise RuntimeError("故障注入影响了并行实例")
                            report["mysql_fault_evidence"].append(receipt)
                            report["mysql_faults"].append(receipt["phase"])
                yield
            except (Exception, KeyboardInterrupt) as error:
                # Finish verification and instance teardown even on a test failure.
                failure = error
            if snapshot(env, data, pid) == before:
                print("MySQL 实例、库和账号清单复核通过")
            elif isinstance(failure, KeyboardInterrupt):
                print("测试已中断，正在回收整个临时实例", file=sys.stderr)
            else:
                raise RuntimeError("测试前后的实例、库或账号清单不一致，请检查本次残留") from failure
        finally:
            with measured_stage(report, "mysql_cleanup"):
                instance.__exit__(None, None, None)
    report["cleanup"] = report.get("mysql_fault_cleanup", "pass")
    if failure is not None:
        raise failure


def test_environment(source, mode):
    allowed = {"RELAYGAUGE_TEST_INTERPOLATE", "RELAYGAUGE_RANKING_ROWS", "RELAYGAUGE_RANKING_WRITES"}
    if mode == "full":
        allowed.update({"PELICAN_TEST_BACKUP_DIR", "RELAYGAUGE_TEST_CODEX"})
        allowed.update("PELICAN_TEST_WORKBENCH_" + name for name in (
            "A", "B", "C", "LEGACY", "PRE_STREAMING", "PRE_RETIREMENT"))
    env = {k: v for k, v in source.items() if (k in allowed or not k.startswith(("PELICAN_", "MYSQL_", "RELAYGAUGE_")))
           and k.lower() not in ("http_proxy", "https_proxy", "all_proxy", "no_proxy", "pythonoptimize")}
    env["GOFLAGS"] = ""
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


def unexpected_skips(tests):
    return [name for name, result in tests.items() if result["status"] == "skip"
            and name.removeprefix("relaygauge/internal/relaygauge/") not in OPTIONAL]


def run_go(args, env, selection, report):
    timeout = "0" if args.mode == "serve" else "40m"
    command = ["go", "test", "-json", f"-timeout={timeout}", f"-parallel={args.parallel}"]
    if args.mode != "quick":
        command.append("-count=1")
        env["RELAYGAUGE_TEST_TIMINGS"] = "1"
    if args.mode == "race":
        command.append("-race")
    if args.mode in ("serve", "accept"):
        command.extend(["-run", f"^{WORKSPACE}$"])
    elif args.mode in FILTERS:
        command.extend(["-run", FILTERS[args.mode]])
    elif args.mode == "affected" and selection and selection.get("go_regex"):
        command.extend(["-run", selection["go_regex"][0]])
    if args.shuffle:
        command.append("-shuffle=on")
    if args.mode in ("race", "route", "serve", "accept"):
        command.append("./internal/relaygauge")
    elif args.mode == "affected" and selection:
        command.extend(selection["go_packages"])
    else:
        command.append("./...")
    print(" ".join(command), flush=True)
    execute_go(command, args, env, selection, report)


def execute_go(command, args, env, selection, report, *, compiled_test=None):
    tests, phases, logs = {}, Counter(), defaultdict(list)
    timings = defaultdict(Counter)
    payload = None
    started = time.monotonic()
    measure_ddl = args.mode not in ("quick", "disk") and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    ddl_before = create_table_seconds(env) if measure_ddl else 0
    proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE, text=True, start_new_session=True,
                            cwd=TRAFFIC_PACKAGE if compiled_test else None)
    try:
        for line in proc.stdout:
            event = json.loads(line)
            package = event.get("Package", "")
            test = event.get("Test", "")
            name = package + "/" + test
            action = event["Action"]
            output = event.get("Output", "")
            if action == "build-output":
                print(output, file=sys.stderr, end="")
                continue
            if output:
                if test == WORKSPACE and env.get("RELAYGAUGE_TEST_SESSION") and not output.startswith(("===", "---", "    ")):
                    print(output, end="", flush=True)
                logs[name].append(output)
                if output.startswith("-test.shuffle "):
                    print(package, output.strip())
                phase = re.search(r"test_phase (\w+) (\d+)", output)
                if phase:
                    phases[phase[1]] += int(phase[2])
                    timings[name][phase[1]] += int(phase[2])
            if action in ("fail", "build-fail") and not compiled_test:
                # A crash can terminate a package without a final test event.
                for key, lines in logs.items():
                    if key == name or (not test and key.startswith(package + "/")):
                        print("".join(lines), file=sys.stderr)
            if test and action in ("pass", "fail", "skip"):
                if test == compiled_test:
                    payload = "".join(logs[name])
                tests[name] = dict(status=action, seconds=event.get("Elapsed", 0))
                if name in timings:
                    tests[name]["phases"] = {k: v / 1e6 for k, v in timings[name].items()}
                if action == "skip":
                    reason = "基准测试不允许跳过" if compiled_test else next(
                        (s.strip() for s in reversed(logs[name]) if s.startswith("    ") and "---" not in s), "")
                    tests[name]["reason"] = reason
                    test_name = name.removeprefix("relaygauge/internal/relaygauge/")
                    test_name = test_name.removeprefix("relaygauge/internal/")
                    if test_name in OPTIONAL_TESTS:
                        tests[name]["skip_category"] = OPTIONAL_TESTS[test_name]
                    if args.mode != "quick":
                        print(f"跳过 {test}  {reason}")
                del logs[name]
        status = proc.wait()
    finally:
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
    elapsed = round(time.monotonic() - started, 3)
    seconds = {k: round(v / 1e6, 3) for k, v in phases.items()}
    ddl = round(create_table_seconds(env) - ddl_before, 3) if measure_ddl else None
    report.update(go_seconds=elapsed, phases=seconds, create_table_seconds=ddl, tests=tests)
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
    unexpected = unexpected_skips(tests)
    if env.get("RELAYGAUGE_TEST_SESSION") == "accept":
        report["accept"] = tests.get("relaygauge/internal/relaygauge/" + WORKSPACE, {}).get("status", "not_run")
        if report["accept"] != "pass":
            raise RuntimeError("本地工作台验收未执行或失败")
    if status or not tests:
        raise RuntimeError(f"Go 测试未通过或没有执行用例 ({status})")
    requires_database = args.mode not in ("quick",) and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    if requires_database and (unexpected or not phases["create_database"]):
        raise RuntimeError(f"MySQL 未执行或有非预期跳过项 {unexpected}")


def parse_args(argv=None):
    parser = argparse.ArgumentParser(prog="./scripts/test.sh")
    parser.add_argument("mode", choices=["quick", "affected", "delivery", *FILTERS, "full", "disk", "race", "accept", "serve", "db-traffic"])
    parser.add_argument("--baseline", help="db-traffic 对照的本地可信 Git 提交，默认同版本自对照")
    parser.add_argument("--smoke", action="store_true", help="db-traffic 短窗诊断，不能用于验收")
    parser.add_argument("--parallel", type=int, choices=[1, 2, 4, 8], default=8)
    parser.add_argument("--shuffle", action="store_true", help="随机运行 Go 用例，显示种子")
    parser.add_argument("--report", type=Path, help="保存阶段结果、计时和 Go 用例状态到新 JSON 文件")
    parser.add_argument("--base", help="affected 模式的 Git 比较基线，默认 HEAD")
    parser.add_argument("--dry-run", action="store_true", help="只显示 affected 模式选择结果，不运行测试")
    args = parser.parse_args(argv)
    if args.mode == "db-traffic" and args.shuffle:
        parser.error("db-traffic 使用固定配对顺序，不支持 --shuffle")
    if args.mode != "db-traffic" and (args.baseline or args.smoke):
        parser.error("--baseline 和 --smoke 只适用于 db-traffic")
    if args.report and (args.report.exists() or not args.report.parent.is_dir()):
        parser.error("报告路径应为已有目录下的新文件")
    if args.mode != "affected" and (args.base or args.dry_run):
        parser.error("--base 和 --dry-run 只适用于 affected 模式")
    return args


def main():
    args = parse_args()
    started = time.monotonic()
    run_started_at = timestamp()
    env = test_environment(os.environ, args.mode)
    selection = None
    if args.mode in ("affected", "delivery"):
        verify_python_suites()
    if args.mode == "delivery":
        selection = {"python_tests": sorted(PYTHON_SUITES)}
    if args.mode == "affected":
        selection = affected_selection(git_changed_files(args.base))
        selection["go_packages"] = sorted(selection["go_packages"])
        selection["go_test_files"] = sorted(selection["go_test_files"])
        selection["node_files"] = sorted(selection["node_files"])
        print("affected 改动文件:")
        for path in selection["paths"]:
            print(f"  - {path}")
        print("affected 测试选择:")
        for reason in selection["reasons"] or ["没有匹配到代码改动"]:
            print(f"  - {reason}")
        print(json.dumps({k: v for k, v in selection.items() if k != "paths"}, ensure_ascii=False, sort_keys=True))
        if args.dry_run:
            return
    report = dict(mode=args.mode, parallel=args.parallel, selection=selection, status="fail", cleanup="not_started",
                  host_os=platform.system(), python_version=platform.python_version())
    try:
        with measured_stage(report, "orchestrator"):
            execute(args, selection, env, report)
        report["status"] = "pass"
    except KeyboardInterrupt:
        report["status"] = "interrupted"
        raise
    finally:
        report["finished_at"] = timestamp()
        report["seconds"] = round(time.monotonic() - started, 3)
        report["started_at"] = run_started_at
        report["end_to_end_seconds"] = report["seconds"]
        print("阶段耗时基线:")
        for stage in report.get("stages", []):
            print(f'  {stage["name"]}: {stage["status"]}, {stage["duration_seconds"]:.3f}s '
                  f'({stage["started_at"]} – {stage["finished_at"]})')
        print(f'  end_to_end: {report["status"]}, {report["end_to_end_seconds"]:.3f}s '
              f'({report["started_at"]} – {report["finished_at"]})')
        if args.report:
            with args.report.open("x") as stream:
                json.dump(report, stream, indent=2, sort_keys=True)
    result = f"执行完成，流量判定：{report['traffic']['verdict']}" if args.mode == 'db-traffic' else '通过'
    print(f"{args.mode} {result}，共 {report['seconds']:.2f} 秒")


def execute(args, selection, env, report):
    with measured_stage(report, "orchestrator_tests"):
        report["orchestrator_passed"] = run_framework_tests()
    if args.mode in ("affected", "delivery"):
        if args.mode == "affected" and selection["tooling"]:
            check_changed_scripts(selection["paths"], env)
        if GITLEAKS_SUITES.keys() & set(selection["python_tests"]):
            from security_hooks import tool_status
            with measured_stage(report, "gitleaks_version"):
                status = tool_status(env)
                if status != "ok":
                    raise RuntimeError(f"安全专项需要 Gitleaks 8.30.1（{status}），请核对 PATH，按 docs/deployment.md 的敏感信息检查说明准备工具。")
        for suite in selection["python_tests"]:
            with measured_stage(report, suite):
                print(f"运行 Python 专项 {suite}", flush=True)
                subprocess.run([sys.executable, "-I", "-B", "scripts/run_python_suite.py", suite], env=env, check=True)
        if args.mode == "delivery":
            return
    if args.mode == "db-traffic":
        def invoke(binary, environment, test):
            entry = dict(build=binary.name, test=test)
            report.setdefault('go_runs', []).append(entry)
            command = ['go', 'tool', 'test2json', '-t', '-p', 'relaygauge/' + TRAFFIC_PACKAGE.removeprefix('./'),
                       binary, '-test.v=test2json', '-test.run', f'^{test}$', '-test.timeout=12m',
                       f'-test.parallel={args.parallel}']
            with measured_stage(entry, 'go_tests'):
                return execute_go(command, args, dict(environment, RELAYGAUGE_TEST_TIMINGS='1'), None, entry,
                                  compiled_test=test)

        with database(args.mode, env, report):
            with measured_stage(report, 'db_traffic'):
                db_traffic.run(args, env, report, invoke)
        return
    run_node = args.mode in ("quick", "full", "disk") or (args.mode == "affected" and selection["node"])
    if run_node:
        with measured_stage(report, "node_tests"):
            if args.mode == "affected" and selection and not selection.get("node_all"):
                files = sorted(selection.get("node_files", ()))
            else:
                files = [str(file) for root in ("web", "browser-extension") for file in sorted(Path(root).glob("*.test.cjs"))]
            if not files:
                raise RuntimeError("affected 选中了 Node 测试但没有可运行的测试文件")
            node = subprocess.run(["node", "--test", *files], env=env, text=True, stdout=subprocess.PIPE)
            report["node"] = "fail" if node.returncode else "pass"
            if node.returncode:
                print(node.stdout)
                node.check_returncode()
            print("\n".join(node.stdout.splitlines()[-8:]), flush=True)
    run_go_tests = args.mode != "affected" or selection["go"]
    if run_go_tests:
        db_mode = args.mode
        if args.mode == "affected" and not selection["needs_mysql"]:
            db_mode = "quick"
        mode = args.mode if args.mode in ("accept", "serve") else ("accept" if selection and selection["accept"] else None)
        if mode == "accept":
            subprocess.run([sys.executable, "-c", "import playwright.sync_api"], env=env, check=True)
        fault_tests = db_mode in ("full", "disk") or bool(selection and selection["full"])
        with database(db_mode, env, report, fault_tests=fault_tests), local_upstream(env, mode):
            with measured_stage(report, "go_tests"):
                run_go(args, env, selection, report)
    if args.mode == "affected" and not (run_node or run_go_tests or selection["tooling"] or selection["python_tests"]):
        print("affected 未发现需要执行的代码测试。")


def run_framework_tests():
    """Test the test-selection and safety logic before invoking project tests."""
    result = subprocess.run([sys.executable, "scripts/test_run_tests.py"], env=test_environment(os.environ, "quick"),
                            check=True, stdout=subprocess.PIPE)
    try:
        passed = json.loads(result.stdout)
    except ValueError:
        raise RuntimeError("编排器自测缺少有效结果") from None
    verify_self_tests(passed)
    return passed


def check_changed_scripts(paths, env):
    for path in paths:
        file = Path(path)
        if not file.is_file() or not file.parts or file.parts[0] != "scripts":
            continue
        if file.suffix == ".py":
            subprocess.run([sys.executable, "-m", "py_compile", str(file)], env=env, check=True)
        elif file.suffix == ".sh":
            subprocess.run(["bash", "-n", str(file)], env=env, check=True)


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
