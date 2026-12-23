"""ModelCheck 本机测试。临时库只在本次运行的私有 tmpfs 目录中创建。"""

import argparse
from collections import Counter, defaultdict
from contextlib import contextmanager, nullcontext
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

from test_manifest import FULL_RUNNER_PATHS, OPTIONAL_TESTS, TEST_DOMAINS, classify_go_path

FILTERS = {domain["name"]: domain["regex"] for domain in TEST_DOMAINS if domain.get("regex")}
OPTIONAL = frozenset(OPTIONAL_TESTS)
ADMIN = "modelcheck_test_admin"


def git_changed_files(base):
    target = base or "HEAD"
    result = subprocess.run(
        ["git", "diff", "--name-only", "--diff-filter=ACMRTUXBD", target, "--"],
        text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
    )
    files = {line.strip() for line in result.stdout.splitlines() if line.strip()}
    result = subprocess.run(
        ["git", "ls-files", "--others", "--exclude-standard"],
        text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True,
    )
    files.update(line.strip() for line in result.stdout.splitlines() if line.strip())
    return sorted(files)


def join_test_regex(parts):
    unique = sorted({part for part in parts if part})
    return "|".join(unique) if unique else None


def affected_selection(paths):
    selection = {
        "paths": paths, "node": False, "go": False, "needs_mysql": False,
        "go_packages": set(), "go_regex": [], "reasons": [], "full": False,
        "tooling": False,
    }

    def reason(message):
        if message not in selection["reasons"]:
            selection["reasons"].append(message)

    for raw_path in paths:
        path = raw_path.replace("\\", "/")
        if path.startswith(("web/", "browser-extension/")):
            selection["node"] = True
            reason("web/browser-extension 改动 → 前端和扩展 Node 测试")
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
            selection["go_packages"].add("./internal/modelcheck")
            selection["go_regex"].append(FILTERS["billing"])
            reason("数据库/排名部署脚本改动 → billing 专项")
        if path == "go.mod" or path == "go.sum":
            selection["full"] = True
            selection["needs_mysql"] = True
            selection["go_packages"] = {"./..."}
            selection["go_regex"] = []
            reason("Go 依赖改动 → 全部 Go 回归")
            continue
        if path.startswith("internal/modelcheck/") and path.endswith(".go"):
            selection["go"] = True
            selection["go_packages"].add("./internal/modelcheck")
            domain = classify_go_path(path)
            if domain and domain["name"] == "modelcheck_core":
                selection["needs_mysql"] = True
                selection["go_regex"] = []
                reason(f"{path} 属于 modelcheck_core 公共入口 → modelcheck 全包测试")
            elif domain and domain.get("regex"):
                selection["needs_mysql"] = bool(domain.get("mysql"))
                selection["go_regex"].append(domain["regex"])
                reason(f"{path} 属于 {domain['name']} 测试域 → {domain['name']} 专项")
            else:
                # Unknown modelcheck changes can alter database-backed behavior.
                # A full package run must therefore receive the disposable DB.
                selection["needs_mysql"] = True
                selection["go_regex"] = []
                reason(f"{path} 无法细分 → 带临时 MySQL 的 modelcheck 全包测试")
            continue
        domain = classify_go_path(path) if path.endswith(".go") else None
        if domain and domain["kind"] == "go_package":
            selection["go"] = True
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
        reason("完整回归范围 → 全部 Go 与 Node 测试")
    if selection["go"] and not selection["go_packages"]:
        selection["go_packages"].add("./internal/modelcheck")
    if any(package != "./internal/modelcheck" for package in selection["go_packages"]):
        selection["go_regex"] = []
        reason("包含独立 Go 包改动 → 该包运行全部测试")
    if selection["go_regex"] and not selection["full"]:
        selection["go_regex"] = [join_test_regex(selection["go_regex"])]
    else:
        selection["go_regex"] = []
    if selection["full"]:
        selection["go_packages"] = {"./..."}
        selection["needs_mysql"] = True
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
        env={**os.environ, "MYSQL_TEST_LOGIN_FILE": "/dev/null/.mylogin.cnf", "MYSQL_PWD": password},
    ).stdout.strip()


def check_disk_socket(path):
    # A forwarded socket can also be a local file. Verify the listening process.
    pid = int(subprocess.check_output(["systemctl", "show", "mysql", "-p", "MainPID", "--value"]))
    with socket.socket(socket.AF_UNIX) as conn:
        conn.connect(path)
        peer, _, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if pid <= 0 or peer != pid:
        raise RuntimeError("socket 未连接本机 mysql 服务")


def snapshot(env, datadir=None):
    path = env["PELICAN_TEST_MYSQL_SOCKET"]
    if env["PELICAN_TEST_MYSQL_USER"] != ADMIN or not env["PELICAN_TEST_MYSQL_PASSWORD"]:
        raise RuntimeError("需要专用测试账号")
    if datadir is None:
        check_disk_socket(path)
    identity = mysql(env, "SELECT @@hostname, @@socket, @@server_uuid, CURRENT_USER(), @@datadir, @@skip_networking")
    host, server_socket, uuid, account, directory, offline = identity.split("\t")
    if (host != socket.gethostname() or not Path(path).samefile(server_socket) or not uuid
            or account != ADMIN + "@localhost" or (datadir and (Path(directory) != datadir or offline != "1"))):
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


@contextmanager
def temporary_mysql(env):
    tmpfs = subprocess.check_output(["stat", "-f", "-c", "%T", "/tmp"], text=True).strip() == "tmpfs"
    if not tmpfs and env.get("MODELCHECK_TEST_ALLOW_NON_TMPFS") != "1":
        raise RuntimeError("/tmp 不是 tmpfs，未启动临时 MySQL。CI 请显式设置 MODELCHECK_TEST_ALLOW_NON_TMPFS=1")
    if shutil.disk_usage("/tmp").free < 1024**3:
        raise RuntimeError("/tmp 可用空间不足 1 GiB")
    with tempfile.TemporaryDirectory(prefix="mc-test-", dir="/tmp") as work:
        root = Path(work)
        data = root / "data"
        data.mkdir()
        path = str(root / "mysql.sock")
        env["PELICAN_TEST_MYSQL_PASSWORD"] = secrets.token_hex(24)
        env.update(PELICAN_TEST_MYSQL_SOCKET=path, PELICAN_TEST_MYSQL_USER=ADMIN,
                   MODELCHECK_TEST_PARALLEL_DB="1", TMPDIR=work)
        args = ["mysqld", "--no-defaults", f"--datadir={data}", f"--tmpdir={work}",
                f"--socket={path}", f"--pid-file={work}/mysqld.pid", "--secure-file-priv=NULL",
                "--skip-networking", "--mysqlx=OFF", "--log-error-verbosity=1"]
        args.append(f"--log-error={work}/mysqld.log")
        try:
            subprocess.run([*args, "--initialize-insecure"], check=True, timeout=60)
        except subprocess.SubprocessError:
            if (root / "mysqld.log").exists():
                print((root / "mysqld.log").read_text()[-2000:], file=sys.stderr)
            raise
        server = subprocess.Popen(args, start_new_session=True)
        try:
            deadline = time.monotonic() + 30
            while not Path(path).is_socket():
                if server.poll() is not None or time.monotonic() >= deadline:
                    print((root / "mysqld.log").read_text()[-2000:], file=sys.stderr)
                    raise RuntimeError("临时 MySQL 未就绪")
                time.sleep(0.05)
            mysql(env, f"""
                CREATE USER '{ADMIN}'@'localhost' IDENTIFIED BY '{env["PELICAN_TEST_MYSQL_PASSWORD"]}';
                GRANT ALL ON *.* TO '{ADMIN}'@'localhost' WITH GRANT OPTION;
                ALTER USER 'root'@'localhost' ACCOUNT LOCK;
            """, bootstrap=True)
            storage_note = "tmpfs" if tmpfs else "CI 私有临时目录"
            print(f"临时 MySQL 已启动，PID {server.pid}，存储 {storage_note}，目录 {work}", flush=True)
            yield data
        finally:
            if server.poll() is None:
                server.terminate()
            try:
                status = server.wait(timeout=20)
            except subprocess.TimeoutExpired:
                server.kill()
                server.wait()
                raise
            if status and status != -signal.SIGTERM:
                raise RuntimeError(f"临时 MySQL 异常退出 ({status})")


@contextmanager
def database(mode, env):
    if mode == "quick":
        for key in list(env):
            if key.startswith(("PELICAN_TEST_", "MODELCHECK_TEST_")) or key == "MODELCHECK_LIVE_PRICE_TEST":
                del env[key]
        yield
        return
    if os.getuid() == 0:
        raise RuntimeError("请以普通用户运行数据库测试")
    with (nullcontext() if mode == "disk" else temporary_mysql(env)) as data:
        before = snapshot(env, data)
        try:
            yield
        finally:
            if snapshot(env, data) == before:
                print("MySQL 实例、库和账号清单复核通过")
            elif data and sys.exc_info()[0] is KeyboardInterrupt:
                print("测试已中断，正在回收整个临时实例", file=sys.stderr)
            else:
                raise RuntimeError("测试前后的实例、库或账号清单不一致，请检查本次残留")


def run_go(args, env, selection=None):
    command = ["go", "test", "-json", "-timeout=40m", f"-parallel={args.parallel}"]
    if args.mode != "quick":
        command.append("-count=1")
        env["MODELCHECK_TEST_TIMINGS"] = "1"
    if args.mode == "race":
        command.append("-race")
    if args.mode in FILTERS:
        command.extend(["-run", FILTERS[args.mode]])
    elif args.mode == "affected" and selection and selection.get("go_regex"):
        command.extend(["-run", selection["go_regex"][0]])
    if args.shuffle:
        command.append("-shuffle=on")
    if args.mode in ("race", "route"):
        command.append("./internal/modelcheck")
    elif args.mode == "affected" and selection:
        command.extend(selection["go_packages"])
    else:
        command.append("./...")
    print(" ".join(command), flush=True)
    tests, phases, logs = {}, Counter(), defaultdict(list)
    timings = defaultdict(Counter)
    started = time.monotonic()
    measure_ddl = args.mode not in ("quick", "disk") and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    ddl_before = create_table_seconds(env) if measure_ddl else 0
    proc = subprocess.Popen(command, env=env, stdout=subprocess.PIPE, text=True, start_new_session=True)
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
                logs[name].append(output)
                if output.startswith("-test.shuffle "):
                    print(package, output.strip())
                phase = re.search(r"test_phase (\w+) (\d+)", output)
                if phase:
                    phases[phase[1]] += int(phase[2])
                    timings[name][phase[1]] += int(phase[2])
            if action in ("fail", "build-fail"):
                # A crash can terminate a package without a final test event.
                for key, lines in logs.items():
                    if key == name or (not test and key.startswith(package + "/")):
                        print("".join(lines), file=sys.stderr)
            if test and action in ("pass", "fail", "skip"):
                tests[name] = dict(status=action, seconds=event.get("Elapsed", 0))
                if name in timings:
                    tests[name]["phases"] = {k: v / 1e6 for k, v in timings[name].items()}
                if action == "skip":
                    reason = next((s.strip() for s in reversed(logs[name]) if s.startswith("    ") and "---" not in s), "")
                    tests[name]["reason"] = reason
                    test_name = name.removeprefix("modelcheck/internal/modelcheck/")
                    test_name = test_name.removeprefix("modelcheck/internal/")
                    if test_name in OPTIONAL_TESTS:
                        tests[name]["skip_category"] = OPTIONAL_TESTS[test_name]
                    if args.mode != "quick":
                        print(f"跳过 {test}  {reason}")
                del logs[name]
        status = proc.wait()
    finally:
        proc.stdout.close()
        if proc.poll() is None:
            os.killpg(proc.pid, signal.SIGTERM)
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
    elapsed = round(time.monotonic() - started, 3)
    print(f"Go 用时 {elapsed} 秒（含子用例）", dict(Counter(x["status"] for x in tests.values())))
    if args.mode == "quick":
        print("快速模式未执行 MySQL 集成和外部验收，不能替代 full")
    print("最慢的 20 项（父子用例耗时可能重叠）")
    for name in sorted(tests, key=lambda n: tests[n]["seconds"], reverse=True)[:20]:
        if tests[name]["seconds"]:
            print(f'{tests[name]["seconds"]:7.2f}s  {name.removeprefix("modelcheck/internal/")}')
    seconds = {k: round(v / 1e6, 3) for k, v in phases.items()}
    if seconds:
        print("测试准备和清理累计秒数（含并行）", seconds)
    ddl = round(create_table_seconds(env) - ddl_before, 3) if measure_ddl else None
    if ddl is not None:
        print(f"其中 CREATE TABLE 累计 {ddl} 秒")
    unexpected = [name for name, result in tests.items() if result["status"] == "skip"
                  and name.removeprefix("modelcheck/internal/modelcheck/") not in OPTIONAL]
    if args.report:
        with args.report.open("x") as stream:
            json.dump(dict(mode=args.mode, parallel=args.parallel, go_seconds=elapsed, phases=seconds, selection=selection,
                           create_table_seconds=ddl, tests=tests), stream, indent=2, sort_keys=True)
    if status or not tests:
        raise RuntimeError(f"Go 测试未通过或没有执行用例 ({status})")
    requires_database = args.mode not in ("quick",) and not (args.mode == "affected" and selection and not selection["needs_mysql"])
    if requires_database and (unexpected or not phases["create_database"]):
        raise RuntimeError(f"MySQL 未执行或有非预期跳过项 {unexpected}")


def main():
    parser = argparse.ArgumentParser(prog="./scripts/test.sh")
    parser.add_argument("mode", choices=["quick", "affected", *FILTERS, "full", "disk", "race"])
    parser.add_argument("--parallel", type=int, choices=[1, 2, 4], default=4)
    parser.add_argument("--shuffle", action="store_true", help="随机运行 Go 用例，显示种子")
    parser.add_argument("--report", type=Path, help="保存 Go 用例状态和计时到新 JSON 文件")
    parser.add_argument("--base", help="affected 模式的 Git 比较基线，默认 HEAD")
    parser.add_argument("--dry-run", action="store_true", help="只显示 affected 模式选择结果，不运行测试")
    args = parser.parse_args()
    if args.report and (args.report.exists() or not args.report.parent.is_dir()):
        parser.error("报告路径应为已有目录下的新文件")
    if args.mode != "affected" and (args.base or args.dry_run):
        parser.error("--base 和 --dry-run 只适用于 affected 模式")
    started = time.monotonic()
    env = os.environ.copy()
    # Do not let GOFLAGS=-run/-skip accidentally narrow a full regression.
    env["GOFLAGS"] = ""
    selection = None
    if args.mode == "affected":
        selection = affected_selection(git_changed_files(args.base))
        selection["go_packages"] = sorted(selection["go_packages"])
        print("affected 改动文件:")
        for path in selection["paths"]:
            print(f"  - {path}")
        print("affected 测试选择:")
        for reason in selection["reasons"] or ["没有匹配到代码改动"]:
            print(f"  - {reason}")
        print(json.dumps({k: v for k, v in selection.items() if k != "paths"}, ensure_ascii=False, sort_keys=True))
        if args.dry_run:
            return
    run_framework_tests()
    run_node = args.mode in ("quick", "full", "disk") or (args.mode == "affected" and selection["node"])
    if run_node:
        files = [str(file) for root in ("web", "browser-extension") for file in sorted(Path(root).glob("*.test.cjs"))]
        node = subprocess.run(["node", "--test", *files], text=True, stdout=subprocess.PIPE)
        if node.returncode:
            print(node.stdout)
            node.check_returncode()
        print("\n".join(node.stdout.splitlines()[-8:]), flush=True)
    run_go_tests = args.mode != "affected" or selection["go"]
    if run_go_tests:
        db_mode = args.mode
        if args.mode == "affected" and not selection["needs_mysql"]:
            db_mode = "quick"
        with database(db_mode, env):
            run_go(args, env, selection)
    if args.mode == "affected" and selection["tooling"]:
        check_changed_scripts(selection["paths"])
    if args.mode == "affected" and not run_node and not run_go_tests and not selection["tooling"]:
        print("affected 未发现需要执行的代码测试。")
    print(f"{args.mode} 通过，共 {time.monotonic() - started:.2f} 秒")


def run_framework_tests():
    """Test the test-selection and safety logic before invoking project tests."""
    subprocess.run([sys.executable, "scripts/test_run_tests.py"], check=True)


def check_changed_scripts(paths):
    for path in paths:
        file = Path(path)
        if not file.is_file() or not file.parts or file.parts[0] != "scripts":
            continue
        if file.suffix == ".py":
            subprocess.run([sys.executable, "-m", "py_compile", str(file)], check=True)
        elif file.suffix == ".sh":
            subprocess.run(["bash", "-n", str(file)], check=True)


def interrupt(signum, frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupt)
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(130)
    except (OSError, KeyError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
