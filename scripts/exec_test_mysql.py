"""看护本轮 mysqld：编排器请求时正常停机，控制管道断开时强制回收。"""

import ctypes
from contextlib import contextmanager, suppress
import os
from pathlib import Path
import select
import shutil
import signal
import subprocess
import sys
import time

INTERRUPTS = {signal.SIGINT, signal.SIGTERM, signal.SIGHUP}
SHUTDOWN = b"T"
PR_SET_CHILD_SUBREAPER = 36
PR_GET_CHILD_SUBREAPER = 37


@contextmanager
def defer_interrupts():
    previous = signal.pthread_sigmask(signal.SIG_BLOCK, INTERRUPTS | {signal.SIGALRM})
    try:
        yield
    finally:
        signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def child_ids():
    return set(map(int, Path('/proc/thread-self/children').read_text().split()))


def reap_new_children(existing):
    started = time.monotonic()
    notified = set()
    while True:
        children = child_ids() - existing
        if not children:
            return notified
        elapsed = time.monotonic() - started
        if elapsed >= 8:
            raise TimeoutError('无法确认后代进程清理')
        for child in children:
            with suppress(ProcessLookupError):
                if os.waitpid(child, os.WNOHANG)[0]:
                    continue
                if elapsed >= 5:
                    os.kill(child, signal.SIGKILL)
                elif child not in notified:
                    os.kill(child, signal.SIGTERM)
                notified.add(child)
        time.sleep(0.02)


@contextmanager
def child_scope(report, *, independent=False):
    libc = ctypes.CDLL(None)
    previous = ctypes.c_int()
    existing = child_ids()
    if independent and existing:
        raise RuntimeError('预检需要独立的进程环境')
    if libc.prctl(PR_GET_CHILD_SUBREAPER, ctypes.byref(previous), 0, 0, 0) or libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0):
        raise RuntimeError('需要 Linux 子进程收割支持')
    try:
        yield
    finally:
        with defer_interrupts():
            try:
                try:
                    remaining = reap_new_children(existing)
                finally:
                    if libc.prctl(PR_SET_CHILD_SUBREAPER, previous.value, 0, 0, 0):
                        raise RuntimeError('无法恢复子进程收割设置')
            except (OSError, RuntimeError):
                report['process_cleanup'] = 'unverified'
                raise RuntimeError('无法确认本轮后代进程清理') from None
            report.setdefault('process_cleanup', 'pass')
    if remaining:
        raise RuntimeError('检测到残留子进程，已回收并停止')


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
    raise TimeoutError("回收超时，仍有子进程残留")


def storage_candidates():
    for path in ("/tmp", "/dev/shm", "/var/tmp"):
        if not os.access(path, os.W_OK | os.X_OK) or os.statvfs(path).f_flag & os.ST_NOEXEC:
            continue
        if shutil.disk_usage(path).free < 1024**3:
            continue
        yield path


def storage_root(disk):
    fallback = None
    for path in storage_candidates():
        fs = subprocess.check_output(["stat", "-f", "-c", "%T", path], text=True).strip()
        if fs == "tmpfs":
            if not disk:
                return path, "tmpfs"
        elif fs not in ("ramfs", "nfs", "cifs") and fallback is None:
            fallback = path
    if not fallback:
        raise RuntimeError("缺少可执行且剩余空间至少 1 GiB 的本地临时目录")
    return fallback, "磁盘"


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


def supervise(server, interrupted):
    control = sys.stdin.fileno()
    errors = server.stderr.fileno()
    watched = [control, errors]
    tail = b""
    requested = False
    while server.poll() is None or errors in watched:
        if interrupted():
            break
        ready, _, _ = select.select(watched, [], [], 0.1)
        if control in ready:
            if os.read(control, 1) != SHUTDOWN:
                break
            if server.poll() is None:
                server.terminate()
                requested = True
        if errors in ready:
            chunk = os.read(errors, 65536)
            if chunk:
                tail = (tail + chunk)[-2000:]
            else:
                watched.remove(errors)
    return requested, tail


def main():
    if (sys.argv[1:2] != ["--no-defaults"] or "--skip-networking" not in sys.argv
            or not any(arg.startswith("--datadir=/") for arg in sys.argv)):
        sys.exit("请通过 scripts/test.sh 启动私有临时 MySQL")
    interrupted = False

    def interrupt(signum, frame):
        nonlocal interrupted
        interrupted = True

    for signum in INTERRUPTS:
        signal.signal(signum, interrupt)
    signal.pthread_sigmask(signal.SIG_UNBLOCK, INTERRUPTS | {signal.SIGALRM})
    with subprocess.Popen(["mysqld", *sys.argv[1:]], stdin=subprocess.DEVNULL,
                          stdout=subprocess.DEVNULL, stderr=subprocess.PIPE) as server:
        try:
            os.write(1, f"{server.pid}\n".encode())
            requested, tail = supervise(server, lambda: interrupted)
        except BrokenPipeError:
            return
        finally:
            if server.poll() is None:
                server.kill()
            server.wait()
        try:
            os.write(1, f"{server.returncode} {int(requested)}\n".encode() + tail)
        except BrokenPipeError:
            return


if __name__ == "__main__":
    main()
