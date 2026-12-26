"""只读检查开工或交付前的工作树、集成基线、安全钩子和可选工单。"""

import argparse
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import security_hooks
from issue_check import VerificationError, list_rows, parse_issue, read_api


class Parser(argparse.ArgumentParser):
    def error(self, message):
        self.exit(2, "预检参数无效，请用 --help 查看用法。\n")


def git(*args):
    result = subprocess.run(["git", "--no-optional-locks", "-c", "core.fsmonitor=false", *args],
                            capture_output=True, stdin=subprocess.DEVNULL, check=True, timeout=30)
    return os.fsdecode(result.stdout).removesuffix("\n")


def check_branch():
    try:
        ref = git("symbolic-ref", "--quiet", "HEAD")
    except subprocess.CalledProcessError as error:
        if error.returncode != 1:
            raise
        print("当前分支：游离 HEAD")
        return 1
    if not ref.startswith("refs/heads/"):
        raise ValueError
    branch = ref.removeprefix("refs/heads/")
    print("当前分支：" + (branch if re.fullmatch(r"[\w./-]+", branch) else "已脱敏"))
    return 0


def overlap(paths, targets):
    parents = {parent for target in targets for parent in target.parents}
    return sum(path in targets or path in parents or not targets.isdisjoint(path.parents) for path in paths)


def worktree_paths():
    records = git("status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all",
                  "--ignore-submodules=none")
    return {PurePosixPath(record[3:]) for record in records.split("\0") if record}


def check_freshness(branch, baseline):
    remote = f"refs/heads/{branch}"
    git("remote", "get-url", "origin")
    row = git("ls-remote", "--exit-code", "--refs", "origin", remote)
    tip, ref = row.split("\t")
    if ref != remote or not re.fullmatch(r"[0-9a-f]{40}(?:[0-9a-f]{24})?", tip):
        raise ValueError
    if tip != baseline:
        print("远端基线：本地跟踪引用已过期，仅列本地快照差异")
        return 1
    print("远端基线：本地跟踪引用与远端一致")
    return 0


def check_divergence(baseline, dirty, targets):
    if git("rev-parse", "--is-shallow-repository") != "false":
        raise ValueError
    head = git("rev-parse", "--verify", "HEAD^{commit}")
    common, = git("merge-base", "--all", head, baseline).splitlines()
    ahead, behind = map(int, git("rev-list", "--left-right", "--count", f"{head}...{baseline}").split())
    changes = git("diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", "--no-textconv",
                  "--ignore-submodules=none", common, baseline, "--")
    upstream = {PurePosixPath(name) for name in changes.split("\0") if name}
    print(f"HEAD 相对本地跟踪快照：领先 {ahead}，落后 {behind}；上游变更 {len(upstream)}")
    if dirty is not None:
        print(f"工作区与上游重叠：{overlap(dirty, upstream)}")
    if targets:
        print(f"上游与目标重叠：{overlap(upstream, targets)}")
    return int(behind > 0)


def check_hooks():
    diagnosis = security_hooks.diagnose()
    print(f"安全钩子：{'健康' if diagnosis.healthy else '异常'}，配置 {diagnosis.config.state}")
    return int(not diagnosis.healthy)


def issue_metadata(raw):
    if not isinstance(raw, dict):
        raise ValueError
    return parse_issue(dict(raw, body_html=""))


def body_blockers(body):
    if body is None:
        return set()
    if not isinstance(body, str):
        raise ValueError
    numbers = set()
    fence = None
    for line in body.splitlines():
        if fence:
            closing = line.strip()
            if closing.startswith(fence) and not closing.strip(fence[0]):
                fence = None
            continue
        content = re.sub(r"^(?:[-*+]|[0-9]{1,9}[.)])\s+(?:\[[ xX]\]\s+)?", "", line.strip())
        opening = re.fullmatch(r"(`{3,})[^`]*|(~{3,}).*", content)
        if opening:
            fence = opening[1] or opening[2]
            continue
        declaration = re.match(r"Blocked\s+by\s*[:：]\s*(.*)", content, re.I)
        if not declaration:
            continue
        refs = declaration[1].strip()
        if not re.fullmatch(r"#[1-9][0-9]*(?:(?:\s*[,，、]\s*|\s+)#[1-9][0-9]*)*[.。]?", refs):
            raise ValueError
        numbers.update(map(int, re.findall(r"#([0-9]+)", refs)))
    return numbers


def check_issue(number):
    issues = "repos/{owner}/{repo}/issues/"
    endpoint = issues + str(number)
    raw = read_api(endpoint)
    issue = issue_metadata(raw)
    if issue.number != number:
        raise ValueError
    print(f"工单 #{number}：{issue.state}")
    summary = raw.get("issue_dependencies_summary")
    if not isinstance(summary, dict):
        raise ValueError
    total, remaining = summary.get("total_blocked_by"), summary.get("blocked_by")
    if type(total) is not int or type(remaining) is not int or not 0 <= remaining <= total:
        raise ValueError
    rows = list_rows(endpoint + "/dependencies/blocked_by?per_page=100", "原生阻塞依赖")
    blockers = [issue_metadata(row) for row in rows]
    identities = {(item.repository.lower(), item.number) for item in [issue, *blockers]}
    if (len(blockers) != total or len(identities) != total + 1
            or sum(item.state == "open" for item in blockers) != remaining):
        raise ValueError
    print(f"原生阻塞依赖：{total}，未关闭 {remaining}，已关闭 {total - remaining}")
    repository = issue.repository.lower()
    for dependency in sorted(body_blockers(raw['body'])):
        if dependency == number:
            raise ValueError
        if (repository, dependency) in identities:
            continue
        item = issue_metadata(read_api(issues + str(dependency)))
        if item.number != dependency or item.repository.lower() != repository:
            raise ValueError
        blockers.append(item)
    print(f"正文补充阻塞依赖：{len(blockers) - total}")
    status = int(issue.state != "open")
    for item in blockers:
        scope = "跨仓" if item.repository.lower() != issue.repository.lower() else ""
        state = item.state
        if state == "closed":
            if item.state_reason not in ("completed", "not_planned", "duplicate"):
                raise ValueError
            state += f"/{item.state_reason}"
        print(f"  {scope}#{item.number}：{state}")
        if item.state != "closed" or item.state_reason != "completed":
            status = 1
    return status


def check(label, action, *args):
    try:
        return action(*args)
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError, VerificationError):
        print(f"{label}：未知，无法核实")
        return 2


def preflight(branch, targets, issue):
    os.chdir(security_hooks.ROOT)
    os.environ.update(GIT_OPTIONAL_LOCKS="0", GIT_TERMINAL_PROMPT="0", GIT_NO_LAZY_FETCH="1")
    if Path(git("rev-parse", "--show-toplevel")) != security_hooks.ROOT:
        raise ValueError
    git("check-ref-format", f"refs/heads/{branch}")
    print(f"目标集成分支：origin/{branch}")
    status = check("当前分支", check_branch)
    dirty = None
    try:
        dirty = worktree_paths()
        print(f"工作区改动：{len(dirty)}")
        if targets:
            print(f"工作区与目标重叠：{overlap(dirty, targets)}")
        status = max(status, int(bool(dirty)))
    except (OSError, ValueError, subprocess.SubprocessError):
        print("工作区改动与重叠：未知，无法核实")
        status = 2
    try:
        baseline = git("show-ref", "--verify", "--hash", f"refs/remotes/origin/{branch}")
    except (OSError, subprocess.SubprocessError):
        print("远端基线与领先落后：未知，无法读取本地跟踪引用")
        status = 2
    else:
        status = max(status, check("远端基线新鲜度", check_freshness, branch, baseline),
                     check("领先落后与上游重叠", check_divergence, baseline, dirty, targets))
    status = max(status, check("安全钩子", check_hooks))
    if issue is not None:
        status = max(status, check("工单与阻塞依赖", check_issue, issue))
    return status


def main():
    parser = Parser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--branch", default="reg", help="目标集成分支（默认 reg）")
    parser.add_argument("--path", action="append", default=[], help="仓库相对文件或目录，可重复")
    parser.add_argument("--issue", type=int, help="读取指定 GitHub 工单的原生与正文阻塞依赖")
    args = parser.parse_args()
    targets = {PurePosixPath(path) for path in args.path}
    if (not re.fullmatch(r"[\w][\w./-]*", args.branch) or (args.issue is not None and args.issue < 1)
            or "" in args.path or any(path.is_absolute() or ".." in path.parts for path in targets)):
        parser.error("参数无效")
    status = check("工作树或目标分支", preflight, args.branch, targets, args.issue)
    print("预检结果：" + ("通过", "需人工确认", "无法核实")[status])
    return status


if __name__ == "__main__":
    sys.exit(main())
