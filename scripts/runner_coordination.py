"""同一 Git 公共目录下，本机重型回归的进程锁。"""

from contextlib import contextmanager, ExitStack
from datetime import datetime, timezone
import fcntl
import json
import os
from pathlib import Path
import re
import stat
import sys
import time

import runner_evidence as evidence
from test_manifest import HEAVY_MODES, heavy_run


def describe(owner):
    start = datetime.strptime(owner["started_at"], "%Y-%m-%dT%H:%M:%S.%fZ").replace(tzinfo=timezone.utc)
    elapsed = max(0, int((datetime.now(timezone.utc) - start).total_seconds()))
    if owner["mode"] not in HEAVY_MODES | {"affected"} or not re.fullmatch("[0-9a-f]{32}", owner["run_id"]):
        raise ValueError
    return f'{owner["mode"]}，运行编号 {owner["run_id"]}，开始 {owner["started_at"]}，已运行 {elapsed} 秒'


def changed(state):
    state["status"] = "changed"
    raise RuntimeError("重型回归版本或选测范围变化，或无法复核，请重新发起")


def check_head(report):
    try:
        commit = evidence.resolve("HEAD")
    except RuntimeError:
        changed(report["coordination"])
    if commit != report["commit"]:
        changed(report["coordination"])


def fingerprint(args, report):
    check_head(report)
    try:
        baseline = evidence.resolve(args.baseline) if args.baseline else None
        paths = evidence.git("diff", "--name-only", "--no-renames", "-z", "HEAD", "--")
        paths += evidence.git("ls-files", "--others", "--exclude-standard", "-z")
        stamps = {}
        for path in filter(None, paths.split("\0")):
            try:
                info = os.lstat(path)
                stamps[path] = (info.st_ino, info.st_ctime_ns, info.st_size)
            except FileNotFoundError:
                stamps[path] = None
        return baseline, stamps
    except (OSError, RuntimeError):
        changed(report["coordination"])


def register(directory, slot, report):
    """目录锁保护登记，执行名额和描述分别用不继承到 fork 子进程的 POSIX 锁。"""
    state = report["coordination"]
    try:
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        return None, None
    try:
        for name in os.listdir(directory):
            if not re.fullmatch(r"[0-9a-f]{32}\.lock", name):
                continue
            try:
                descriptor = os.open(name, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
            except FileNotFoundError:
                continue
            try:
                info = os.fstat(descriptor)
                if not stat.S_ISREG(info.st_mode) or info.st_nlink > 1 or info.st_uid != os.getuid():
                    raise OSError
                try:
                    fcntl.lockf(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    owner = json.loads(os.read(descriptor, 1024))
                    description = describe(owner)
                    if not (state["parallel_verification"] and owner.get("parallel_verification") is True):
                        return None, (owner["run_id"], description)
                else:
                    if info.st_nlink:
                        state["previous_cleanup_unverified"] = True
            finally:
                os.close(descriptor)
        operation = fcntl.LOCK_SH if state["parallel_verification"] else fcntl.LOCK_EX
        try:
            fcntl.lockf(slot, operation | fcntl.LOCK_NB)
        except BlockingIOError:
            return None, None
        owner = {key: report[key] for key in ("mode", "run_id", "started_at")}
        owner["parallel_verification"] = state["parallel_verification"]
        data = json.dumps(owner).encode()
        descriptor = os.open(report["run_id"] + ".lock", os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600, dir_fd=directory)
        try:
            fcntl.lockf(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
            if os.write(descriptor, data) != len(data):
                raise OSError
            return descriptor, None
        except BaseException:
            os.close(descriptor)
            raise
    finally:
        fcntl.flock(directory, fcntl.LOCK_UN)


def acquire(directory, slot, limit, report):
    state = report["coordination"]
    started = time.monotonic()
    last_holder = None
    next_progress = started
    next_check = started
    try:
        while True:
            if limit and time.monotonic() - started >= limit:
                state["status"] = "timeout"
                raise RuntimeError("等待重型回归超时，请重新发起")
            descriptor, owner = register(directory, slot, report)
            if descriptor is not None:
                if limit and time.monotonic() - started >= limit:
                    state["status"] = "timeout"
                return descriptor
            run_id, description = owner or (None, "持锁任务暂无法核实")
            if not limit and owner:
                state["status"] = "busy"
                raise RuntimeError(f"重型回归冲突：{description}，请稍后重新发起")
            now = time.monotonic()
            if limit and ((owner and run_id != last_holder) or now >= next_progress):
                elapsed = int(now - started)
                print(f"等待重型回归：{description}；已等待 {elapsed} 秒，剩余等待预算 {max(0, limit - elapsed)} 秒",
                      file=sys.stderr, flush=True)
                last_holder = run_id
                next_progress = now + 30
            if not owner:
                if not limit and now - started > 0.5:
                    raise OSError
                time.sleep(0.01)
                continue
            if now >= next_check:
                check_head(report)
                next_check = time.monotonic() + 0.5
            time.sleep(0.1)
    except KeyboardInterrupt:
        state["status"] = "interrupted"
        raise
    finally:
        state["wait_seconds"] = round(time.monotonic() - started, 3)


@contextmanager
def coordinate(args, report, select_tests):
    state = report["coordination"] = dict(status="not_required", parallel_verification=args.parallel_verification)
    if args.preflight or not heavy_run(args.mode, report["selection"]):
        if args.parallel_verification:
            raise RuntimeError("仅重型回归支持并行验证")
        evidence.checkpoint(report, "after_acquire")
        yield
        return
    state["status"] = "error"
    if report["commit"] is None:
        changed(state)
    path = Path(evidence.git("rev-parse", "--git-common-dir")) / "relaygauge-heavy"
    if args.wait_seconds:
        original = fingerprint(args, report)
    with ExitStack() as resources:
        try:
            path.mkdir(mode=0o700, exist_ok=True)
            directory = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
            resources.callback(os.close, directory)
            info = os.fstat(directory)
            if info.st_mode & 0o077 or info.st_uid != os.getuid():
                raise OSError
            slot = os.open(path.with_suffix(".slot"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
            resources.callback(os.close, slot)
            info = os.fstat(slot)
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid():
                raise OSError
            state["previous_cleanup_unverified"] = False
            descriptor = acquire(directory, slot, args.wait_seconds, report)
            resources.callback(os.close, descriptor)
        except (OSError, ValueError, TypeError, KeyError, AttributeError):
            raise RuntimeError("重型回归锁不可用，请复核") from None
        if state["previous_cleanup_unverified"]:
            print("警告：发现遗留运行描述，锁已释放不代表清理成功，请复核子进程和临时 MySQL。", file=sys.stderr)
        try:
            if state["status"] == "timeout":
                raise RuntimeError("等待重型回归超时，请重新发起")
            state["status"] = "acquired"
            evidence.checkpoint(report, "after_acquire", stop=False)
            if any(report[field] != report["checkpoints"][-1][field] for field in ("commit", "tree", "worktree")):
                changed(state)
            if args.wait_seconds and original != fingerprint(args, report):
                changed(state)
            if args.mode == "affected":
                current = dict(report, base=None)
                try:
                    selection = select_tests(args, current)
                except RuntimeError:
                    changed(state)
                if selection != report["selection"] or current["base"] != report["base"]:
                    changed(state)
            yield
        finally:
            if report["cleanup"] == "unverified" or report.get("process_cleanup") == "unverified":
                print("警告：本轮清理未确认，请复核子进程和临时 MySQL。", file=sys.stderr)
            else:
                try:
                    record = path / (report["run_id"] + ".lock")
                    if not os.path.samestat(record.lstat(), os.fstat(descriptor)):
                        raise OSError
                    record.unlink()
                except OSError:
                    print("警告：无法确认本轮锁记录已清理，请复核。", file=sys.stderr)
