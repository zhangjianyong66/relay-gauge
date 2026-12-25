"""看护本轮 mysqld：编排器请求时正常停机，控制管道断开时强制回收。"""

import os
import select
import signal
import subprocess
import sys

INTERRUPTS = {signal.SIGINT, signal.SIGTERM, signal.SIGHUP}
SHUTDOWN = b"T"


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
    signal.pthread_sigmask(signal.SIG_UNBLOCK, INTERRUPTS)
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
