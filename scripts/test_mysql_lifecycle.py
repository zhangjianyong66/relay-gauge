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


PR_SET_CHILD_SUBREAPER = 36


def inject(root, phase, instance, data):
    process = Path(f"/proc/{instance.pid}")
    if instance.pidfd is None or (data.parent / "mysqld.log").exists():
        raise RuntimeError("未确认真实实例身份或错误日志管道")
    if phase == "initialize":
        deadline = time.monotonic() + 10
        while not any(data.iterdir()) and time.monotonic() < deadline:
            time.sleep(0.01)
        if not any(data.iterdir()) or b"--initialize-insecure" not in (process / "cmdline").read_bytes().split(b"\0"):
            raise RuntimeError("未进入真实初始化阶段")
    run_tests.pidfd_call("pidfd_send_signal", instance.pidfd, signal.SIGSTOP, None, 0)
    deadline = time.monotonic() + 2
    while True:
        if select.select([instance.pidfd], [], [], 0)[0] or time.monotonic() >= deadline:
            raise RuntimeError("故障注入前实例已退出或未暂停")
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


def wait_for_children(deadline, force=False):
    exits = {}
    while time.monotonic() < deadline:
        try:
            pid, status = os.waitpid(-1, os.WNOHANG)
        except ChildProcessError:
            return exits
        if pid:
            exits[pid] = os.waitstatus_to_exitcode(status)
            continue
        if force:
            for child in Path("/proc/thread-self/children").read_text().split():
                os.kill(int(child), signal.SIGKILL)
        time.sleep(0.02)
    raise RuntimeError("故障注入后回收超时，仍有子进程残留")


@run_tests.defer_interrupts()
def check(phase, disk):
    if Path("/proc/thread-self/children").read_text().strip():
        raise RuntimeError("故障注入必须在没有其他子进程的独立进程中运行")
    if os.getuid() == 0 or ctypes.CDLL(None).prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0):
        raise RuntimeError("需要普通用户和 Linux 子进程收割支持")
    parent, storage = run_tests.storage_root(disk)
    if storage != ("磁盘" if disk else "tmpfs"):
        raise RuntimeError("故障实例与主实例存储介质不一致")
    root = Path(tempfile.mkdtemp(prefix="rg-fault-", dir=parent))
    try:
        runner = os.fork()
        if not runner:
            try:
                run_victim(root, storage, phase)
            except BaseException as error:
                print(f"故障注入失败: {phase} ({type(error).__name__})", file=sys.stderr, flush=True)
                os._exit(1)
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
                raise RuntimeError("故障注入后回收超时")
            if pid:
                break
            if injection is None and time.monotonic() >= startup_deadline:
                raise RuntimeError("故障注入编排器超时")
            time.sleep(0.02)
        expected = 0 if phase == "guard" else -signal.SIGKILL
        runner_exit = os.waitstatus_to_exitcode(status)
        if runner_exit != expected:
            raise RuntimeError("故障注入编排器未按预期退出")
        if not injection or injection["phase"] != phase:
            raise RuntimeError("未确认故障注入阶段")
        server = injection["server"]
        exits = wait_for_children(deadline)
        if phase == "guard" and exits.get(server) != -signal.SIGKILL:
            raise RuntimeError("未通过 pidfd 强制回收实例")
        if phase != "guard" and any(exits.values()):
            raise RuntimeError("故障注入后看护未正常退出")
        if Path(f"/proc/{server}").exists():
            raise RuntimeError("真实 mysqld 仍存活")
        guard_exit = int((root / "guard.exit").read_text()) if phase == "guard" else exits[injection["guard"]]
        elapsed = time.monotonic() - injection["stopped_at"]
        if not 0 <= elapsed <= 5:
            raise RuntimeError("故障注入后回收超时")
    finally:
        wait_for_children(time.monotonic() + 10, force=True)
        run_tests.remove_mysql_directory(root)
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
    try:
        receipt = check(args.phase, not args.tmpfs)
        signal.pthread_sigmask(signal.SIG_UNBLOCK, run_tests.INTERRUPTS)
        if args.receipt:
            with args.receipt.open("x") as stream:
                json.dump(receipt, stream)
    except KeyboardInterrupt:
        sys.exit(130)
    except RuntimeError as error:
        sys.exit(str(error))
    except Exception as error:
        sys.exit(f"故障注入失败: {args.phase} ({type(error).__name__})")
