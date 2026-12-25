"""按本次测试范围探测依赖，不执行测试。"""

import ctypes
from functools import partial
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import tarfile
import tempfile
import time

from exec_test_mysql import INTERRUPTS, PR_SET_CHILD_SUBREAPER, pidfd_call, storage_root, wait_for_children
from test_manifest import GITLEAKS_SUITES, TRAFFIC_CALIBRATIONS, TRAFFIC_WINDOW

WORKBENCHES = ("A", "B", "C", "LEGACY", "PRE_STREAMING", "PRE_RETIREMENT")


def scope(mode, selection):
    if mode == "affected":
        return {name: selection[name] for name in ("node", "go", "needs_mysql", "accept")}
    return dict(node=mode in ("quick", "full", "disk"), go=mode != "delivery",
                needs_mysql=mode not in ("quick", "delivery"), accept=mode == "accept")


def output(*command, env=None):
    return subprocess.check_output(command, env=env, text=True).strip()


def worker(probe, channel, env):
    try:
        with open(os.devnull, "r+b") as sink:
            for descriptor in (0, 1, 2):
                os.dup2(sink.fileno(), descriptor)
        os.environ.clear()
        os.environ.update(env)
        try:
            details = probe()
        except FileNotFoundError:
            details = dict(reason="缺少程序或文件")
        except (TimeoutError, subprocess.TimeoutExpired):
            details = dict(reason="探测超时")
        except Exception:
            details = dict(reason="无法执行或验证")
        channel.sendall(json.dumps(details).encode())
    except BaseException:
        os._exit(1)
    os._exit(0)


def isolated(probe, timeout, env):
    reader, writer = socket.socketpair()
    with reader, writer:
        try:
            pid = os.fork()
            if not pid:
                worker(probe, writer, env)
            writer.close()
            exits = wait_for_children(time.monotonic() + timeout)
            if exits.get(pid) != 0:
                return dict(reason="探测进程异常退出")
            return json.loads(reader.recv(4096))
        except TimeoutError:
            return dict(reason="探测超时")
        finally:
            previous = signal.pthread_sigmask(signal.SIG_BLOCK, INTERRUPTS)
            try:
                wait_for_children(time.monotonic() + 5, force=True)
            finally:
                signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def python_version():
    version = output(sys.executable, "-I", "-B", "-c",
                     "import ctypes, json, platform, socket, tarfile, unittest; print(platform.python_version())")
    if not re.fullmatch(r"3\.\d+\.\d+", version) or int(version.split(".")[1]) < 9:
        return dict(reason="Python 版本不符")
    return dict(version=version)


def git_version():
    version = re.match(r"git version (\d+\.\d+\.\d+)\b", output("git", "--version"))
    return dict(version=version[1]) if version else dict(reason="无法核实 Git 版本")


def node_version():
    output("node", "--test", "--test-reporter=tap", "--help")
    version = output("node", "-p", 'typeof require("node:test") === "function" && process.version')
    if not re.fullmatch(r"v\d+\.\d+\.\d+", version):
        return dict(reason="node:test 不可用")
    return dict(version=version)


def go_version(env):
    version = re.match(r"go version go(\d+\.\d+\.\d+)\s", output("go", "version", env=env))
    required = re.search(r"^go\s+(\d+\.\d+(?:\.\d+)?)\b", Path("go.mod").read_text(), re.MULTILINE)
    if not version or not required:
        return dict(reason="无法核实 Go 工具链版本")
    if tuple(map(int, version[1].split("."))) < tuple(map(int, required[1].split("."))):
        return dict(reason=f"需要 Go ≥ {required[1]}", version=version[1])
    return dict(version=version[1])


def cgo(env):
    if output("go", "env", "CGO_ENABLED", env=env) != "1":
        return dict(reason="cgo 未启用")
    return {}


def compiler(env):
    command = shlex.split(output("go", "env", "CC", env=env))
    subprocess.run([*command, "-x", "c", "-c", "-o", os.devnull, "-"], env=env, check=True,
                   input=b"int main(void) { return 0; }\n")
    return {}


def traffic_baseline(ref, env):
    if not hasattr(tarfile, "data_filter"):
        return dict(reason="Python 缺少 tarfile.data_filter")
    offline = dict(env, GIT_NO_LAZY_FETCH="1", GIT_ALLOW_PROTOCOL="")
    commit = output("git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}", env=offline)
    if not re.fullmatch(r"[0-9a-f]{40}(?:[0-9a-f]{24})?", commit):
        return dict(reason="无法确认提交")
    for test in (*TRAFFIC_CALIBRATIONS, TRAFFIC_WINDOW):
        output("git", "grep", "-qE", rf"^func {test}\(", commit, "--", ":(glob)internal/relaygauge/*_test.go", env=offline)
    return dict(commit=commit)


def codex_version(binary):
    if os.sep in binary and not os.path.isabs(binary):
        return dict(reason="CLI 将在不同工作目录运行，不能使用相对路径")
    text = output(binary, "--version").removeprefix("codex-cli ")
    version = re.fullmatch(r"(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)"
                           r"(?:-([\w-]+(?:\.[\w-]+)*))?(?:\+[\w-]+(?:\.[\w-]+)*)?", text, re.ASCII)
    if not version or "_" in text:
        return dict(reason="无法核实 CLI 版本")
    release = tuple(map(int, version.groups()[:3]))
    prerelease = version[4]
    if prerelease and any(part.isdigit() and len(part) > 1 and part.startswith("0") for part in prerelease.split(".")):
        return dict(reason="无效的 CLI 预发布版本")
    if release < (0, 179, 0) or (release == (0, 179, 0) and prerelease):
        return dict(reason="CLI 版本过低")
    return dict(version=".".join(version.groups()[:3]), prerelease=bool(prerelease))


def workbench(binary, digest_required):
    if not binary:
        return dict(reason="A/B 需成对提供，LEGACY 也需要 A/B")
    if os.sep in binary:
        path = Path("internal/relaygauge") / binary
    elif digest_required:
        return dict(reason="升级校验需要可直接读取的程序路径")
    else:
        path = Path(shutil.which(binary) or ".")
    if not path.is_file() or not os.access(path, os.R_OK | os.X_OK):
        return dict(reason="程序不存在、不可读或不可执行")
    return {}


def backup_directory(directory):
    if not directory:
        return dict(storage="test_temp")
    parent = (Path("internal/relaygauge") / directory).resolve(strict=True)
    if parent.is_relative_to(Path.cwd()) or parent.stat().st_mode & 0o077:
        return dict(reason="需要仓库外的私有备份目录")
    with tempfile.TemporaryDirectory(dir=parent) as root:
        sample = Path(root) / "probe"
        sample.write_bytes(b"probe")
        if sample.read_bytes() != b"probe":
            return dict(reason="备份目录无法读写")
    return dict(storage="private")


def upgrade_probes(env):
    binaries = {name: env.get("PELICAN_TEST_WORKBENCH_" + name) for name in WORKBENCHES}
    legacy = bool(binaries["LEGACY"])
    paired = legacy or binaries["A"] or binaries["B"]
    for name, binary in binaries.items():
        if binary or (paired and name in ("A", "B")):
            digest = legacy and name in ("A", "B", "LEGACY")
            hint = f"请核对 PELICAN_TEST_WORKBENCH_{name}，使用可读可执行的本地程序路径"
            yield "workbench_" + name.lower(), partial(workbench, binary, digest), hint
    if legacy:
        hint = "请为 PELICAN_TEST_BACKUP_DIR 准备仓库外的私有可写目录，或省略以使用临时目录"
        yield "backup", partial(backup_directory, env.get("PELICAN_TEST_BACKUP_DIR")), hint
        yield "mysqldump", partial(mysql_version, "mysqldump"), "升级恢复演练需准备 MySQL 8+ 的 mysqldump"


def gitleaks():
    from security_hooks import tool_status
    status = tool_status(os.environ)
    reasons = {"missing": "找不到 Gitleaks", "wrong-version": "Gitleaks 版本不符", "unavailable": "无法运行 Gitleaks"}
    return dict(version="8.30.1") if status == "ok" else dict(reason=reasons[status])


def mysql_version(tool):
    offline = dict(os.environ, MYSQL_TEST_LOGIN_FILE="/dev/null/.mylogin.cnf")
    text = output(tool, "--no-defaults", "--version", env=offline)
    version = re.search(rf"\b{tool}\s+Ver\s+(\d+\.\d+\.\d+)", text)
    if not version or "MariaDB" in text or int(version[1].split(".")[0]) < 8:
        return dict(reason="未识别到兼容的 MySQL 程序")
    return dict(version=version[1])


def mysql_storage(disk):
    parent, storage = storage_root(disk)
    with tempfile.TemporaryDirectory(dir=parent) as directory:
        sample = Path(directory) / "probe"
        sample.touch(mode=0o700)
        if not os.access(sample, os.W_OK | os.X_OK):
            return dict(reason="临时目录不可写或不可执行")
    return dict(storage=storage)


def mysql_identity():
    if os.getuid() == 0:
        return dict(reason="数据库测试不能以 root 运行")
    descriptor = pidfd_call("pidfd_open", os.getpid(), 0)
    try:
        pidfd_call("pidfd_send_signal", descriptor, 0, None, 0)
    finally:
        os.close(descriptor)
    status = Path("/proc/self/status").read_text().splitlines()
    if f"PPid:\t{os.getppid()}" not in status or not Path("/proc/self/cmdline").read_bytes():
        return dict(reason="无法核实本轮进程身份")
    first, second = socket.socketpair()
    with first, second:
        if first.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED) != os.getpid():
            return dict(reason="无法核实 socket 对端")
    return {}


def chromium(root):
    from importlib.metadata import version

    pin = re.search(r"^playwright==(\d+\.\d+\.\d+)$", Path("requirements.txt").read_text(), re.MULTILINE)
    try:
        if not pin or version("playwright") != pin[1]:
            return dict(reason="Playwright 版本与 requirements.txt 不符")
        from playwright.sync_api import sync_playwright
    except ImportError:
        return dict(reason="当前 Python 无法加载 Playwright")
    os.environ["TMPDIR"] = tempfile.tempdir = root
    try:
        return launch_chromium(sync_playwright, root, pin[1])
    except Exception:
        return dict(reason="Chromium 启动、空白页检查或关闭失败", playwright_version=pin[1])


def launch_chromium(sync_playwright, root, version):
    with sync_playwright() as playwright:
        context = playwright.chromium.launch_persistent_context(
            Path(root) / "profile", channel="chromium", headless=True,
            args=["--no-proxy-server", "--disable-background-networking", "--host-resolver-rules=MAP * ~NOTFOUND"],
        )
        try:
            page = context.new_page()
            if page.url != "about:blank":
                return dict(reason="未打开空白页")
            page.close()
            browser = context.browser.version
            if not re.fullmatch(r"\d+(?:\.\d+){3}", browser):
                return dict(reason="无法确认 Chromium 版本")
            return dict(playwright_version=version, version=browser, channel="chromium")
        finally:
            context.close()


def probes(args, selection, env):
    plan = scope(args.mode, selection)
    yield "python", python_version, "请使用 Python 3.9+ 并补齐标准库"
    yield "git", git_version, "请在 PATH 中准备 Git（选测和编排器自测）"
    if selection and GITLEAKS_SUITES.keys() & set(selection["python_tests"]):
        yield "gitleaks", gitleaks, "请按 docs/deployment.md 在 PATH 中准备 Gitleaks 8.30.1"
    if plan["node"]:
        yield "node", node_version, "请在 PATH 中准备支持 --test --test-reporter=tap 和 node:test 的 Node"
    if plan["go"]:
        offline = dict(env, GOPROXY="off", GOSUMDB="off", GOVCS="*:off")
        yield "go", partial(go_version, offline), "请准备满足 go.mod 的本地 Go 工具链"
        if args.mode == "race":
            yield "cgo", partial(cgo, offline), "请核对 go env CGO_ENABLED，race 需要启用 cgo"
            yield "cc", partial(compiler, offline), "请为 go env CC 配置可用的 C 编译器"
    if plan["needs_mysql"]:
        for tool in ("mysqld", "mysql"):
            yield tool, partial(mysql_version, tool), f"请在 PATH 中准备 MySQL 8+ 的 {tool}"
        storage_hint = "请核对 stat、可写可执行且空闲 ≥ 1 GiB 的本地临时目录；disk 必须有磁盘"
        yield "mysql_storage", partial(mysql_storage, args.mode == "disk"), storage_hint
        yield "mysql_identity", mysql_identity, "请以普通用户运行，核对 Linux pidfd、/proc 和 SO_PEERCRED 支持"
    if args.mode == "db-traffic" and args.baseline is not None:
        yield "baseline", partial(traffic_baseline, args.baseline, env), "请指定含流量夹具的本地可信提交，并准备支持安全解包的 Python"
    if env.get("RELAYGAUGE_TEST_CODEX"):
        yield "codex", partial(codex_version, env["RELAYGAUGE_TEST_CODEX"]), "请用 RELAYGAUGE_TEST_CODEX 指定已审核的 Codex CLI ≥ 0.179.0"
    yield from upgrade_probes(env)
    if plan["accept"]:
        yield "chromium", chromium, "请在当前 Python 环境准备 requirements.txt 固定的 Playwright、配套 Chromium 和系统库"


def check(args, selection, env, report):
    libc = ctypes.CDLL(None)
    if Path("/proc/thread-self/children").read_text().strip() or libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0):
        raise RuntimeError("预检需要独立运行和 Linux 子进程收割支持")
    try:
        run_probes(args, selection, env, report)
    finally:
        libc.prctl(PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)


def run_probes(args, selection, env, report):
    results = report["preflight"] = {}
    for name, probe, hint in probes(args, selection, env):
        started = time.monotonic()
        if name == "chromium":
            with tempfile.TemporaryDirectory(prefix="rg-preflight-") as root:
                details = isolated(lambda: probe(root), 15, env)
            if os.path.lexists(root):
                details = dict(reason="未确认临时浏览器配置清理")
            else:
                details["cleanup"] = "pass"
        else:
            details = isolated(probe, 5, env)
        status = "fail" if "reason" in details else "pass"
        reason = details.pop("reason", "可用")
        duration = round(time.monotonic() - started, 3)
        results[name] = dict(status=status, reason=reason, hint=hint, duration_seconds=duration, **details)
        print(f"预检 {name}: {status} ({duration:.3f}s) {reason}" + (f"；{hint}" if status == "fail" else ""), flush=True)
    if any(item["status"] != "pass" for item in results.values()):
        raise RuntimeError("环境预检失败，未执行测试")
