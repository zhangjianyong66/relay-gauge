"""在独立 Linux 子收割进程中验证真实临时 MySQL 的异常回收。"""

import argparse
from contextlib import contextmanager
import ctypes
import json
import os
from pathlib import Path
import select
import signal
import sys
import tempfile
import time
from unittest.mock import patch

import run_tests
from check_mysql_faults import FaultCode as Code
from exec_test_mysql import PR_SET_CHILD_SUBREAPER, wait_for_children


class Fault(RuntimeError):
    def __init__(self, code, message=''):
        super().__init__(code.name, message)
        self.code = code


def fault_code(error):
    if isinstance(error, Fault):
        return error.code
    if isinstance(error, ProcessLookupError):
        return Code.PROCESS_EXITED_EARLY
    if isinstance(error, TimeoutError):
        return Code.RECOVERY_TIMEOUT
    return Code.UNEXPECTED


def inject(root, phase, instance, data):
    process = Path(f"/proc/{instance.pid}")
    if instance.pidfd is None or (data.parent / "mysqld.log").exists():
        raise Fault(Code.IDENTITY_UNVERIFIED)
    if phase == "initialize":
        deadline = time.monotonic() + 10
        while not any(data.iterdir()) and time.monotonic() < deadline:
            time.sleep(0.01)
        if select.select([instance.pidfd], [], [], 0)[0]:
            raise Fault(Code.PROCESS_EXITED_EARLY)
        if not any(data.iterdir()) or b"--initialize-insecure" not in (process / "cmdline").read_bytes().split(b"\0"):
            raise Fault(Code.INITIALIZE_NOT_REACHED)
    run_tests.pidfd_call("pidfd_send_signal", instance.pidfd, signal.SIGSTOP, None, 0)
    deadline = time.monotonic() + 2
    while True:
        if select.select([instance.pidfd], [], [], 0)[0]:
            raise Fault(Code.PROCESS_EXITED_EARLY)
        if time.monotonic() >= deadline:
            raise Fault(Code.STOP_TIMEOUT)
        state = next(line.split()[1] for line in (process / "status").read_text().splitlines() if line.startswith("State:"))
        if state == "T":
            break
        time.sleep(0.01)
    marker = root / "injection.tmp"
    marker.write_text(json.dumps(dict(server=instance.pid, guard=instance.guard.pid, phase=phase,
                                      state=state, stopped_at=time.monotonic())))
    marker.rename(root / "injection.json")
    if phase == "guard":
        instance.guard.kill()
        instance.guard.wait(timeout=5)
    else:
        os.kill(os.getpid(), signal.SIGKILL)


def run_victim(root, storage, phase):
    instance = run_tests.MySQLProcess()
    start = instance.run
    env = run_tests.test_environment(os.environ, "quick")

    @contextmanager
    def observe(args, env, initializing=False):
        with start(args, env, initializing) as guard:
            if initializing and phase == "initialize":
                inject(root, phase, instance, Path(env["TMPDIR"]) / "data")
            yield guard

    with patch.object(run_tests, "storage_root", side_effect=[(root, storage), RuntimeError("注入实例初始化失败")]), \
            patch.object(run_tests, "MySQLProcess", return_value=instance), patch.object(instance, "run", observe):
        try:
            with run_tests.temporary_mysql(env, storage == "磁盘") as (data, pid):
                run_tests.snapshot(env, data, pid)
                if run_tests.mysql(env, "SELECT @@log_error") != "stderr" or phase == "initialize":
                    raise RuntimeError("错误日志目标或故障注入阶段异常")
                inject(root, phase, instance, data)
        except run_tests.GuardExited:
            if phase == "guard" and instance.guard.returncode == -signal.SIGKILL and instance.recovered:
                (root / "guard.exit").write_text(str(instance.guard.returncode))
                return
            raise
    raise RuntimeError("没有触发预期的异常退出")


@run_tests.defer_interrupts()
def check(phase, disk):
    if Path("/proc/thread-self/children").read_text().strip():
        raise RuntimeError("故障注入必须在没有其他子进程的独立进程中运行")
    if os.getuid() == 0 or ctypes.CDLL(None).prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0):
        raise RuntimeError("需要普通用户和 Linux 子进程收割支持")
    parent, storage = run_tests.storage_root(disk)
    if storage != ("磁盘" if disk else "tmpfs"):
        raise Fault(Code.STORAGE_MISMATCH, "故障实例与主实例存储介质不一致")
    root = Path(tempfile.mkdtemp(prefix="rg-fault-", dir=parent))
    try:
        runner = os.fork()
        if not runner:
            try:
                run_victim(root, storage, phase)
            except BaseException as error:
                os._exit(fault_code(error))
            os._exit(0)
        startup_deadline = time.monotonic() + 120
        marker = root / "injection.json"
        injection = None
        while True:
            if signal.sigpending() & run_tests.INTERRUPTS:
                raise KeyboardInterrupt
            pid, status = os.waitpid(runner, os.WNOHANG)
            if injection is None and marker.exists():
                injection = json.loads(marker.read_text())
                deadline = injection["stopped_at"] + 5
            if injection and time.monotonic() >= deadline:
                raise Fault(Code.RECOVERY_TIMEOUT, "故障注入后回收超时")
            if pid:
                break
            if injection is None and time.monotonic() >= startup_deadline:
                raise Fault(Code.STARTUP_TIMEOUT)
            time.sleep(0.02)
        expected = 0 if phase == "guard" else -signal.SIGKILL
        runner_exit = os.waitstatus_to_exitcode(status)
        if runner_exit != expected:
            raise Fault(Code.from_exit(runner_exit))
        if not injection or injection["phase"] != phase:
            raise Fault(Code.IDENTITY_UNVERIFIED)
        server = injection["server"]
        exits = wait_for_children(deadline)
        if phase == "guard" and exits.get(server) != -signal.SIGKILL:
            raise Fault(Code.RECOVERY_UNVERIFIED)
        if phase != "guard" and any(exits.values()):
            raise Fault(Code.RECOVERY_UNVERIFIED)
        if Path(f"/proc/{server}").exists():
            raise Fault(Code.RECOVERY_UNVERIFIED)
        guard_exit = int((root / "guard.exit").read_text()) if phase == "guard" else exits[injection["guard"]]
        elapsed = time.monotonic() - injection["stopped_at"]
        if not 0 <= elapsed <= 5:
            raise Fault(Code.RECOVERY_TIMEOUT, "故障注入后回收超时")
    finally:
        wait_for_children(time.monotonic() + 10, force=True)
        try:
            run_tests.remove_mysql_directory(root)
        except (OSError, RuntimeError):
            raise Fault(Code.CLEANUP_FAILED, '目录残留或清理失败') from None
    if signal.sigpending() & run_tests.INTERRUPTS:
        raise KeyboardInterrupt
    print(f"真实 MySQL 故障注入通过: {phase}", flush=True)
    return dict(phase=injection["phase"], state=injection["state"], storage=storage, runner_exit=runner_exit,
                guard_exit=guard_exit, server_exit=exits.get(server), recovery_ms=round(elapsed * 1000), cleanup="pass")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("phase", choices=("initialize", "running", "guard"))
    parser.add_argument("--tmpfs", action="store_true")
    parser.add_argument("--receipt", type=Path)
    args = parser.parse_args()
    started = time.monotonic()
    try:
        receipt = check(args.phase, not args.tmpfs)
        signal.pthread_sigmask(signal.SIG_UNBLOCK, run_tests.INTERRUPTS)
        if args.receipt:
            with args.receipt.open("x") as stream:
                json.dump(receipt, stream)
    except KeyboardInterrupt:
        sys.exit(130)
    except Exception as error:
        code = fault_code(error)
        storage = 'tmpfs' if args.tmpfs else '磁盘'
        elapsed = round((time.monotonic() - started) * 1000)
        print(f'故障注入失败: {args.phase} {code.name} storage={storage} elapsed_ms={elapsed}', file=sys.stderr)
        sys.exit(code)
