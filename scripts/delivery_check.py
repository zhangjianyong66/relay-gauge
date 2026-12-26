"""只读核对集成基线、父子工单、PR、合并提交 CI 与交付证据。"""

import argparse
from dataclasses import asdict, dataclass, field
from html.parser import HTMLParser
import json
from pathlib import Path
import re
import sys
import time
from typing import Optional
from urllib.parse import quote

sys.path.insert(0, str(Path(__file__).resolve().parent))
from issue_check import NetworkError, VerificationError, check_issues, list_rows, print_report, read_api


ROOT = "repos/{owner}/{repo}"
REQUIRED = ("Security checks", "Quick checks", "Full suite with isolated MySQL",
            "Browser acceptance with isolated MySQL")


@dataclass
class AuditResult:
    blockers: list[str] = field(default_factory=list)
    pending: list[str] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)

    def report(self, phase):
        for reason in self.blockers:
            print(f"阻塞：{reason}")
        for reason in self.pending:
            print(f"待人工确认：{reason}")
        if self.errors:
            raise VerificationError("；".join(self.errors))
        if self.blockers or self.pending:
            return 1
        print("关单后复核通过" if phase == "after" else "关单前检查通过")
        return 0


def sha(value):
    return isinstance(value, str) and re.fullmatch(r"[a-f0-9]{40}", value)


def positive(value):
    return type(value) is int and value > 0


class VisibleBody(HTMLParser):
    excluded = ("pre", "code", "blockquote", "del", "s", "strike")

    def __init__(self, html, repository):
        super().__init__()
        if not isinstance(html, str):
            raise VerificationError("缺少渲染正文")
        self.repository = repository
        self.hidden = 0
        self.commits = set()
        self.parts = []
        self.feed(html)
        self.close()
        self.text = "".join(self.parts)

    def handle_starttag(self, tag, attrs):
        if tag in self.excluded:
            self.hidden += 1
        elif tag in ("br", "p", "li", "div"):
            self.parts.append("\n")
        elif tag == "a":
            if not self.hidden:
                href = dict(attrs).get("href") or ""
                prefix = f"https://github.com/{self.repository}/"
                commit = href.removeprefix(prefix + "commit/")
                if commit != href and sha(commit):
                    self.commits.add(commit)
                match = re.fullmatch(rf"{re.escape(prefix)}issues/([0-9]+)", href)
                self.parts.append("#" + match[1] if match else " ")
            self.hidden += 1

    def handle_endtag(self, tag):
        if tag in self.excluded or tag == "a":
            self.hidden = max(0, self.hidden - 1)
        if tag in ("p", "li", "div"):
            self.parts.append("\n")

    def handle_data(self, data):
        if not self.hidden:
            self.parts.append(data)


def numbers(values):
    return "、".join(f"#{number}" for number in sorted(values)) or "无"


def check_scope(pr, issues, result):
    parent = issues[0]
    body = VisibleBody(pr.get("body_html"), parent.repository)
    declared = set()
    keyword = re.compile(r"(?:refs?|close[sd]?|fix(?:es|ed)?|resolve[sd]?)\b\s*:?\s*", re.IGNORECASE)
    for line in body.text.splitlines():
        if not keyword.match(line.strip()):
            continue
        for part in re.split(r"[·,，;；、]", line):
            reference = keyword.sub("", part.strip(), count=1)
            if re.fullmatch(r"#[1-9][0-9]{0,15}", reference):
                declared.add(int(reference[1:]))
            else:
                result.pending.append("PR 声明无法完整识别，请逐项使用 Refs #编号")
                break
    local = {issue.number for issue in issues if issue.repository == parent.repository}
    print(f"PR 声明：{numbers(declared)}；未声明：{numbers(local - declared)}")
    if parent.number not in declared:
        result.blockers.append("PR 未声明父工单")
    undeclared = local - declared - {parent.number}
    if undeclared:
        result.pending.append(f"未声明子工单归属：{numbers(undeclared)}")
    if declared - local:
        result.pending.append(f"声明超出父子范围：{numbers(declared - local)}")
    return declared & local


def check_phase(args, issues, scope, result):
    closing = (args.closing or args.parent) if args.phase == "before" else None
    print(f"关单前：#{closing}" if closing else "关单后：复核全部工单")
    if closing and closing not in scope:
        result.blockers.append(f"PR 未声明待关工单 #{closing} 或不在父子范围")
    for issue in issues:
        if issue.repository != issues[0].repository:
            result.pending.append(f"跨仓库工单 {issue.repository}#{issue.number} 需单独核对")
            continue
        current = issue.number == closing
        if closing and closing != args.parent and not current and issue.state == "open":
            continue
        if not issue.has_checklist:
            result.pending.append(f"#{issue.number} 无清单")
        elif not issue.complete:
            result.blockers.append(f"#{issue.number} 清单未完成")
        if issue.state == "closed":
            if issue.state_reason == "completed":
                continue
        elif current:
            continue
        result.blockers.append(f"#{issue.number} 未以完成状态关闭")


def check_target(pr, args, repository, result, *, strict):
    if (not isinstance(pr, dict) or pr.get("number") != args.pr or type(pr.get("merged")) is not bool
            or pr.get("state") not in ("open", "closed") or type(pr.get("draft")) is not bool
            or not isinstance(pr.get("base"), dict) or not isinstance(pr["base"].get("repo"), dict)):
        raise VerificationError("PR 编号或字段异常")
    base = pr["base"]
    if strict and (not positive(pr["number"]) or not isinstance(base.get("ref"), str) or not base["ref"]
                   or not isinstance(base["repo"].get("full_name"), str) or not base["repo"]["full_name"]):
        raise VerificationError("PR 目标字段异常")
    if base["repo"].get("full_name") != repository:
        result.blockers.append("目标仓库不符")
    if base.get("ref") != args.branch:
        result.blockers.append("目标分支不符")


def check_pr(pr, args, repository, result):
    check_target(pr, args, repository, result, strict=args.ci_only)
    if not pr["merged"]:
        state = "草稿" if pr["draft"] else "已提交" if pr["state"] == "open" else "已关闭"
        result.blockers.append(f"PR #{args.pr} {state}，未合并")
    elif pr["state"] != "closed" or pr["draft"] or not sha(pr.get("merge_commit_sha")):
        raise VerificationError("PR 合并提交或状态异常")
    elif not result.blockers:
        return pr["merge_commit_sha"]


def pages(endpoint, key, api=read_api):
    result = api(endpoint, "--paginate", "--slurp")
    if not isinstance(result, list) or not result:
        raise VerificationError(f"{key} 缺少分页")
    rows = []
    for page in result:
        if (not isinstance(page, dict) or not isinstance(page.get(key), list)
                or type(page.get("total_count")) is not int
                or page["total_count"] != result[0]["total_count"]):
            raise VerificationError(f"{key} 分页格式异常")
        rows.extend(page[key])
    if len(rows) != result[0]["total_count"] or any(not isinstance(row, dict) for row in rows):
        raise VerificationError(f"{key} 分页不完整")
    return rows


def run_path(run, repository, branch, commit):
    if (not positive(run.get("id")) or not positive(run.get("run_attempt"))
            or not isinstance(run.get("repository"), dict) or run["repository"].get("full_name") != repository
            or run.get("path") != ".github/workflows/ci.yml" or run.get("event") != "push"
            or run.get("head_branch") != branch or run.get("head_sha") != commit):
        raise VerificationError("CI 运行来源、提交或轮次不符")
    return f"actions/runs/{run['id']}/attempts/{run['run_attempt']}"


OUTCOMES = {"missing": "未运行", "in_progress": "运行中", "waiting": "等待", "unknown": "未知",
            "success": "成功", "failure": "失败", "cancelled": "取消", "skipped": "跳过",
            "timed_out": "超时", "action_required": "需操作", "neutral": "中性", "stale": "已过期"}


def outcome(item):
    if item is None:
        return "missing"
    if item.get("status") != "completed":
        if item.get("status") == "in_progress":
            return "in_progress"
        return "waiting" if item.get("status") in ("pending", "queued", "requested", "waiting") else "unknown"
    result = item.get("conclusion")
    return result if isinstance(result, str) and result in OUTCOMES else "unknown"


def verified_outcome(item, label):
    state = outcome(item)
    if (state == "unknown" or "conclusion" not in item
            or (item["status"] == "completed" and state in ("in_progress", "waiting", "missing"))
            or (item["status"] != "completed" and item["conclusion"] is not None)):
        raise VerificationError(f"{label} 状态或结论异常")
    return state


def require_success(label, item, result):
    status = outcome(item)
    message = f"{label}：{OUTCOMES[status]}"
    if status == "success":
        print(message)
    else:
        result.blockers.append(message)


def required_jobs(run, path, api=read_api, *, strict=False):
    jobs = pages(f"{ROOT}/{path}/jobs?per_page=100", "jobs", api)
    seen = set()
    for job in jobs:
        if strict:
            if (not isinstance(job.get("name"), str) or not job["name"].strip()
                    or not positive(job.get("id")) or job["id"] in seen):
                raise VerificationError("CI 任务名称或 ID 无效，或任务 ID 重复")
            seen.add(job["id"])
        if (job.get("head_sha") != run["head_sha"] or job.get("head_branch") != run["head_branch"]
                or not positive(job.get("run_id")) or job["run_id"] != run["id"]
                or not positive(job.get("run_attempt")) or job["run_attempt"] != run["run_attempt"]):
            raise VerificationError("CI 任务来源、提交或轮次不符")
    required = {}
    for name in REQUIRED:
        matches = [job for job in jobs if job.get("name") == name]
        if len(matches) > 1:
            raise VerificationError(f"{name} 重复")
        required[name] = matches[0] if matches else None
    return required


def contains_merge(merge, commit, api=read_api, *, strict=False):
    comparison = api(f"{ROOT}/compare/{merge}...{commit}?per_page=1")
    if (not isinstance(comparison, dict) or comparison.get("status") not in ("ahead", "behind", "diverged")
            or not isinstance(comparison.get("base_commit"), dict) or comparison["base_commit"].get("sha") != merge
            or not isinstance(comparison.get("merge_base_commit"), dict)
            or not sha(comparison["merge_base_commit"].get("sha"))):
        if strict:
            raise VerificationError("目标分支比较数据不完整或来源异常")
        return False
    ancestor = comparison["merge_base_commit"]["sha"]
    if strict and comparison["status"] != {merge: "ahead", commit: "behind"}.get(ancestor, "diverged"):
        raise VerificationError("目标分支比较状态与共同祖先矛盾")
    return comparison["status"] == "ahead" and ancestor == merge


def branch_tip(branch, api=read_api):
    ref = quote(branch, safe="")
    target = api(f"{ROOT}/branches/{ref}")
    if (not isinstance(target, dict) or target.get("name") != branch
            or not isinstance(target.get("commit"), dict) or not sha(target["commit"].get("sha"))):
        raise VerificationError("目标分支信息异常")
    return target["commit"]["sha"]


def workflow(branch):
    return f"{ROOT}/actions/workflows/ci.yml/runs?branch={quote(branch, safe='')}&event=push"


def exact_run(runs_url, merge, api=read_api):
    runs = pages(f"{runs_url}&head_sha={merge}&per_page=100", "workflow_runs", api)
    if len(runs) > 1:
        raise VerificationError("目标提交 CI 运行不唯一")
    return runs[0] if runs else None


def check_ci(repository, branch, merge, merged_at, result):
    print(f"已合并：{merge}")
    tip = branch_tip(branch)
    runs_url = workflow(branch)
    run = exact_run(runs_url, merge)
    if run is not None:
        path = run_path(run, repository, branch, merge)
        print(f"CI：https://github.com/{repository}/{path}")
    success = outcome(run) == "success"
    if not success:
        require_success("合并提交 CI", run, result)
    if run is not None:
        for name, job in required_jobs(run, path).items():
            require_success(name, job, result)
    if not isinstance(merged_at, str) or not re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", merged_at):
        raise VerificationError("缺少有效合并时间")
    relations = {tip: tip == merge or contains_merge(merge, tip)}
    if not relations[tip]:
        result.blockers.append("无法证明目标分支包含合并提交")
    candidates = pages(f"{runs_url}&created={quote('>=' + merged_at)}&per_page=100", "workflow_runs")
    seen = set()
    for candidate in candidates:
        commit = candidate.get("head_sha")
        if not sha(commit):
            raise VerificationError("候选运行提交异常")
        path = run_path(candidate, repository, branch, commit)
        if candidate["id"] in seen:
            raise VerificationError("候选运行重复")
        seen.add(candidate["id"])
        if commit == merge:
            if run is not None and any(candidate.get(field) != run.get(field)
                                       for field in ("id", "run_attempt", "status", "conclusion")):
                success = False
                result.blockers.append("合并提交 CI 在检查期间发生变化，请重新检查："
                                       f"{OUTCOMES[outcome(candidate)]} https://github.com/{repository}/{path}")
            continue
        if commit not in relations:
            relations[commit] = contains_merge(merge, commit)
        relation = "包含合并提交" if relations[commit] else "未证实包含合并提交"
        print(f"替代候选：{commit} {relation}，不能替代原提交 CI")
        label = "分支最新提交" if commit == tip else "后续提交"
        print(f"{label} CI：{OUTCOMES[outcome(candidate)]} https://github.com/{repository}/{path}")
    if success:
        require_success("合并提交 CI", run, result)
    if tip != merge and not any(candidate["head_sha"] == tip for candidate in candidates):
        print(f"分支最新提交 CI：未运行 {tip}")


@dataclass(frozen=True)
class RunSnapshot:
    run_id: Optional[int] = None
    run_attempt: Optional[int] = None
    status: Optional[str] = None
    conclusion: Optional[str] = None

    def transition(self, previous):
        if previous.run_id is None:
            return "first"
        if self.run_id != previous.run_id or self.run_attempt < previous.run_attempt:
            raise VerificationError("CI 运行 ID 变化或轮次倒退")
        if self.run_attempt != previous.run_attempt:
            return "new_attempt"
        if self == previous:
            return "stable"
        return "conflict" if previous.status == "completed" else "advanced"


@dataclass
class CIReport:
    pr: Optional[int]
    branch: str
    base_sha: Optional[str] = None
    head_sha: Optional[str] = None
    merge_sha: Optional[str] = None
    contains_merge: Optional[bool] = None
    run: RunSnapshot = field(default_factory=RunSnapshot)
    url: Optional[str] = None
    jobs: dict = field(default_factory=lambda: dict.fromkeys(REQUIRED, "unknown"))
    result: str = "blocked"
    reasons: list[str] = field(default_factory=list)
    query_count: int = 1
    retries: int = 0
    elapsed_seconds: float = 0

    @property
    def label(self):
        return "基线 CI" if self.base_sha else "合并提交 CI"

    def observe(self, run, url):
        snapshot = RunSnapshot(run["id"], run["run_attempt"], run["status"], run["conclusion"])
        transition = snapshot.transition(self.run)
        if transition == "new_attempt":
            self.jobs = dict.fromkeys(REQUIRED, "unknown")
        if transition == "conflict":
            self.reasons.append(f"同轮已完成的 CI 状态或结论变化：{OUTCOMES[self.run.conclusion]} → {OUTCOMES[outcome(run)]}")
            self.jobs = {name: "unknown" if state == "success" else state for name, state in self.jobs.items()}
            if self.run.conclusion != "success":
                return transition
        self.run = snapshot
        self.url = url
        return transition

    def progress(self):
        if not self.run.run_id:
            return "等待 CI：未出现"
        jobs = "，".join(f"{name}：{OUTCOMES[state]}" for name, state in self.jobs.items())
        return f"等待 CI：{self.url} {self.run.status}；{jobs}"

    def output(self, machine):
        if machine:
            fields = asdict(self)
            fields.update(fields.pop("run"))
            for key in (("merge_sha", "contains_merge") if self.base_sha else ("base_sha", "head_sha")):
                del fields[key]
            print(json.dumps(fields, ensure_ascii=False))
        else:
            if self.base_sha:
                candidate = f"PR #{self.pr} 预期 head：{self.head_sha}" if self.pr else "仅预查，未核对 PR"
                print(f"{self.branch} 预期基线：{self.base_sha}，{candidate}；CI 仅对应基线")
            else:
                relation = {None: "未知", True: "是", False: "否"}[self.contains_merge]
                print(f"PR #{self.pr} → {self.branch}，合并提交：{self.merge_sha or '未知'}，目标分支包含：{relation}")
            print(f"CI：{self.url or '无'} {self.run.status or ''} {self.run.conclusion or ''}")
            for name, state in self.jobs.items():
                print(f"{name}：{OUTCOMES[state]}")
            print(f"查询 {self.query_count} 次，网络重试 {self.retries} 次，耗时 {self.elapsed_seconds} 秒")
            print({"passed": "CI 验收通过", "blocked": "阻塞", "unverified": "无法核实"}[self.result],
                  "；".join(self.reasons))
        return {"passed": 0, "blocked": 1, "unverified": 2}[self.result]


class CIQuery:
    def __init__(self, minutes):
        self.started = time.monotonic()
        self.deadline = self.started + minutes * 60 if minutes else None
        self.retries = 0

    def remaining(self):
        if self.deadline is None:
            return 60
        seconds = self.deadline - time.monotonic()
        if seconds <= 0:
            raise TimeoutError
        return seconds

    def pause(self):
        time.sleep(min(30, self.remaining()))
        self.remaining()

    def once(self, endpoint, *options):
        try:
            return read_api(endpoint, *options, timeout=min(60, self.remaining()))
        finally:
            self.remaining()

    def __call__(self, endpoint, *options):
        while True:
            try:
                return self.once(endpoint, *options)
            except NetworkError:
                if self.deadline is None or self.retries >= 3:
                    raise
            self.pause()
            self.retries += 1


def check_baseline(args, repository, report, api):
    if args.pre_merge:
        pr = api(f"{ROOT}/pulls/{args.pr}")
        result = AuditResult()
        check_target(pr, args, repository, result, strict=True)
        report.reasons.extend(result.blockers)
        if pr["merged"] or pr["draft"] or pr["state"] != "open":
            report.reasons.append("需要开放且非草稿的未合并 PR")
        if (not sha(pr["base"].get("sha")) or not isinstance(pr.get("head"), dict)
                or not sha(pr["head"].get("sha"))):
            raise VerificationError("PR 基线或源提交信息异常")
        if pr["base"]["sha"] != args.base_sha or pr["head"]["sha"] != args.head_sha:
            report.reasons.append("PR base 或 head 与冻结版本不符，请重新评估验收范围")
    if branch_tip(args.branch, api) != args.base_sha:
        report.reasons.append("目标分支顶端与冻结基线不符，请重新核对远端")


def inspect_ci(args, report, api):
    repo = api(ROOT)
    repository = repo.get("full_name") if isinstance(repo, dict) else None
    if not isinstance(repository, str) or not re.fullmatch(r"[\w.-]+/[\w.-]+", repository):
        raise VerificationError("目标仓库信息异常")
    if args.ci_only:
        result = AuditResult()
        report.merge_sha = check_pr(api(f"{ROOT}/pulls/{args.pr}"), args, repository, result)
        if result.blockers:
            report.reasons = result.blockers
            return
    previous = None
    while True:
        if report.base_sha:
            check_baseline(args, repository, report, api)
            if report.reasons:
                return
            if args.pre_merge and report.query_count == 1 and not contains_merge(args.base_sha, args.head_sha, api, strict=True):
                report.reasons.append("候选提交不包含冻结基线，请先同步并重评验收范围")
                return
        else:
            tip = branch_tip(args.branch, api)
            report.contains_merge = None
            report.contains_merge = tip == report.merge_sha or contains_merge(report.merge_sha, tip, api, strict=True)
            if not report.contains_merge:
                report.reasons.append("目标分支不包含合并提交")
                return
        pending = inspect_run(repository, report, api)
        if not pending and not report.reasons:
            if report.base_sha:
                retries = api.retries
                check_baseline(args, repository, report, api)
                if report.reasons:
                    return
                if api.retries != retries:
                    report.query_count += 1
                    continue
            report.result = "passed"
        if not args.wait or not pending:
            return
        progress = report.progress()
        if progress != previous:
            print(progress, file=sys.stderr)
            previous = progress
        api.pause()
        report.query_count += 1
        report.reasons.clear()


def read_run(repository, report, api):
    commit = report.base_sha or report.merge_sha
    run = exact_run(workflow(report.branch), commit, api)
    if run is None:
        if report.run.run_id is not None:
            raise VerificationError(f"{report.label} 运行消失")
        return
    path = run_path(run, repository, report.branch, commit)
    verified_outcome(run, report.label)
    transition = report.observe(run, f"https://github.com/{repository}/{path}")
    return run, path, transition


def inspect_run(repository, report, api):
    current = read_run(repository, report, api)
    if not current:
        report.reasons.append(f"{report.label} 未出现")
        return True
    initial_attempt = report.run.run_attempt
    while True:
        run, path, _ = current
        failed_run = report.run.conclusion not in (None, "success")
        jobs = required_jobs(run, path, api.once if failed_run else api, strict=True)
        report.jobs = {name: verified_outcome(job, name) if job else "missing" for name, job in jobs.items()}
        failures = [f"{name}：{OUTCOMES[state]}" for name, state in report.jobs.items()
                    if state not in ("success", "missing", "in_progress", "waiting")]
        current = read_run(repository, report, api.once if failed_run or failures else api)
        transition = current[2]
        if transition == "new_attempt":
            if api.deadline is None and run["run_attempt"] != initial_attempt:
                report.reasons.append("CI 轮次连续变化，请重新检查")
                return False
            continue
        if transition == "conflict":
            return False
        if transition == "advanced":
            if failures:
                report.reasons.extend(failures)
                return False
            if report.run.conclusion == "success" and api.deadline is not None:
                continue
            report.reasons.append(f"复查时 CI 状态或结论变化：{OUTCOMES[outcome(current[0])]}")
            return report.run.status != "completed"
        break
    for name, state in report.jobs.items():
        if state == "missing" and report.run.status == "completed":
            raise VerificationError(f"缺少必需任务：{name}")
    state = outcome(run)
    if state != "success":
        report.reasons.append(f"{report.label}：{OUTCOMES[state]}")
    for name, state in report.jobs.items():
        if state != "success":
            report.reasons.append(f"{name}：{OUTCOMES[state]}")
    return report.run.status != "completed" and not failures


def ci_only(args):
    api = CIQuery((args.timeout_minutes or 60) if args.wait else None)
    report = CIReport(args.pr, args.branch, base_sha=args.base_sha, head_sha=args.head_sha)
    try:
        inspect_ci(args, report, api)
    except TimeoutError:
        report.reasons.append("等待 CI 超时")
    except VerificationError as error:
        report.result = "unverified"
        report.reasons.append(str(error))
    report.elapsed_seconds = round(time.monotonic() - api.started, 3)
    report.retries = api.retries
    return report.output(args.json)


def pr_commits(pr):
    rows = list_rows(f"{ROOT}/pulls/{pr['number']}/commits?per_page=100", "PR 提交")
    if (not positive(pr.get("commits")) or len(rows) != pr["commits"]
            or any(not isinstance(row, dict) or not sha(row.get("sha")) for row in rows)
            or len({row["sha"] for row in rows}) != len(rows)):
        raise VerificationError("PR 提交列表不完整或重复")
    return {pr["merge_commit_sha"], *(row["sha"] for row in rows)}


UNRESOLVED = re.compile(
    r"(?:未|没(?:有)?|不)(?:全部|能|完全|能全部|实际)?(?:通过|完成|成功|验证|验收|测试|运行|执行|跑|结束|成立|属实)"
    r"|(?:仅|只)(?:有|通过|完成|执行)?了?(?:一|少|大)?部分|部分(?:用例|测试|检查|验证|回归)?(?:通过|成功)"
    r"|待(?:确认|验收|验证|测试|复核|人工|上线|办|执行|补充|处理)|仍需|尚需|未解决|阻塞|撤销|撤回|作废|否定"
    r"|不认可|(?:结论|结果|验收|记录|证据)(?:已)?(?:无效|有误|错误|失效)"
    r"|(?:已|被)(?:取消|跳过)|(?:取消|跳过)(?:用例\s*[：:]|(?!、|和|用例|场景|状态))"
    r"|等待|预计|[?？]|失败(?!即停|用例|场景|回滚)|\b(?:failed|pending|blocked|skipped)\b", re.IGNORECASE)


CHANGE = re.compile(r"(?:改动|变更|修改|实现|修复|新增|摘要|交付内容|改动摘要|变更摘要)\s*[：:]")
CONDITIONAL = re.compile(r"如果|假如|若|当(?!前|天|日|时)|只要|除非")
TEST_COUNTS = re.compile(r"(?<![\d/])(\d+)\s*/\s*(\d+)(?![\d/])")
VERIFIED = re.compile(r"(?:测试|回归|检查|实测|复验|验收|affected|full|race|accept|\bCI)"
                      r"[ ：:、，\d项均已全部]{0,14}(?:通过|成功)(?=$|[\s，。；、：！,.;:!（(])", re.IGNORECASE)


def has_unresolved(text):
    if UNRESOLVED.search(text):
        return True
    return any(passed != total for line in text.splitlines() if VERIFIED.search(line)
               for passed, total in TEST_COUNTS.findall(line))


def needs_manual_review(issue, text):
    requirements = VisibleBody(issue.body_html, issue.repository).text
    return bool(re.search(r"(?:人工|手动)验收", text + "\n" + requirements))


def check_explanation(issue, text, result):
    number = issue.number
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    summary = verified = False
    for line in lines:
        evidence = VERIFIED.search(line)
        if evidence and not CHANGE.match(line):
            if not CONDITIONAL.search(line, 0, evidence.start()):
                verified = True
        elif len(line) >= 6 and not re.match(
                r"(?:合并提交|相关提交|主要提交|验证|测试|回归|验收|人工|CI|PR|\d{4}-|https?://)", line):
            summary = True
    if not summary:
        result.pending.append(f"#{number} 缺少改动摘要")
    if not verified or has_unresolved(text):
        result.pending.append(f"#{number} 验证说明缺失、未通过或存在待办")
    if needs_manual_review(issue, text):
        print(f"人工验收：#{number} 仅核对记录，不代替人工判断")
        if not re.search(r"(?:人工|手动)验收[：: ]*已?(?:通过|完成|不适用)", text):
            result.pending.append(f"#{number} 人工验收未确认")


def review_comments(issue, comments):
    repository, number = issue.repository, issue.number
    seen = set()
    record = correction = None
    for comment in comments:
        if (not isinstance(comment, dict) or not positive(comment.get("id")) or comment["id"] in seen
                or comment.get("issue_url") != f"https://api.github.com/repos/{repository}/issues/{number}"):
            raise VerificationError(f"#{number} 评论来源或编号异常")
        seen.add(comment["id"])
        if comment.get("author_association") not in ("OWNER", "MEMBER", "COLLABORATOR"):
            continue
        body = VisibleBody(comment.get("body_html"), repository)
        if body.commits or re.search(r"(?:交付|改动|变更|提交|验证|测试|验收)[：:]", body.text):
            record = comment["id"], body
            correction = None
        elif has_unresolved(body.text):
            correction = comment["id"]
    if type(issue.comment_count) is not int or issue.comment_count != len(seen):
        raise VerificationError(f"#{number} 评论数量不符")
    return record, correction


def check_record(issue, commits, result):
    repository, number = issue.repository, issue.number
    endpoint = f"{ROOT}/issues/{number}/comments?per_page=100"
    record, correction = review_comments(issue, list_rows(endpoint, f"#{number} 评论"))
    if not record:
        result.pending.append(f"#{number} 缺少可信交付记录")
        return
    record_id, body = record
    permalink = f"https://github.com/{repository}/issues/{number}#issuecomment-"
    print(f"交付评论：{permalink}{record_id}")
    if correction:
        result.pending.append(f"#{number} 交付后有否定或待办：{permalink}{correction}")
    links = body.commits & commits
    if not links:
        result.pending.append(f"#{number} 缺少本次交付的永久提交链接")
    for commit in sorted(links):
        print(f"  https://github.com/{repository}/commit/{commit}")
    check_explanation(issue, body.text, result)


def audit(args):
    issues = check_issues(args.parent)
    print_report(issues)
    result = AuditResult()
    repository = issues[0].repository
    print(f"PR #{args.pr} 预期目标：{repository}:{args.branch}")
    pr = read_api(f"{ROOT}/pulls/{args.pr}")
    merge = check_pr(pr, args, repository, result)
    scope = check_scope(pr, issues, result)
    check_phase(args, issues, scope, result)
    if args.closing and args.closing != args.parent:
        print(f"本次仅检查 #{args.closing} 的交付记录，不代表父单可关闭")
        scope &= {args.closing}
    if not pr["merged"]:
        result.pending.append("合并后再核对 CI 与交付记录")
    if merge:
        print(f"永久链接：https://github.com/{repository}/commit/{merge}")
        try:
            check_ci(repository, args.branch, merge, pr.get("merged_at"), result)
        except VerificationError as error:
            result.errors.append(f"CI：{error}")
        try:
            commits = pr_commits(pr)
        except VerificationError as error:
            result.errors.append(f"PR 提交：{error}")
        else:
            for issue in issues:
                if issue.repository == repository and issue.number in scope:
                    try:
                        check_record(issue, commits, result)
                    except VerificationError as error:
                        result.errors.append(f"交付评论 #{issue.number}：{error}")
    return result.report(args.phase)


class DeliveryParser(argparse.ArgumentParser):
    def error(self, message):
        super().error("参数无效，请用 --help 核对参数名称和取值")

    def invalid(self, message):
        super().error(message)


if __name__ == "__main__":
    parser = DeliveryParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("parent", type=int, nargs="?", help="父工单编号")
    parser.add_argument("pr", type=int, nargs="?", help="PR 编号")
    parser.add_argument("--phase", choices=("before", "after"))
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--ci-only", action="store_true", help="仅核实合并提交 CI")
    modes.add_argument("--base-ci", action="store_true", help="正式验收前仅预查 reg 基线 CI")
    modes.add_argument("--pre-merge", action="store_true", help="合并前核对开放 PR、冻结版本与 reg 基线 CI")
    parser.add_argument("--base-sha", help="预期 reg 基线完整 SHA")
    parser.add_argument("--head-sha", help="预期 PR 源提交完整 SHA")
    parser.add_argument("--wait", action="store_true", help="等待对应 CI 完成")
    parser.add_argument("--timeout-minutes", type=int, help="等待总时限（默认 60 分钟）")
    parser.add_argument("--pr", type=int, dest="ci_pr", help="独立验收的 PR 编号")
    parser.add_argument("--json", action="store_true", help="以 JSON 输出独立验收结果")
    parser.add_argument("--branch", default="reg", help="预期目标分支（默认 reg）")
    parser.add_argument("--closing", type=int, help="关单前本次要关闭的工单（默认父单）")
    args = parser.parse_args()
    if args.timeout_minutes is not None and (not args.wait or not 1 <= args.timeout_minutes <= sys.maxsize):
        parser.invalid("--timeout-minutes 仅限 --wait，须为正整数")
    if args.base_ci or args.pre_merge:
        if args.branch != "reg" or not sha(args.base_sha):
            parser.invalid("基线检查需要 reg 和完整 --base-sha")
        if args.pre_merge and (not sha(args.head_sha) or args.head_sha == args.base_sha):
            parser.invalid("--pre-merge 需要与基线不同的完整 --head-sha")
        if args.base_ci and (args.ci_pr is not None or args.head_sha is not None):
            parser.invalid("--base-ci 不核对 PR，合并前请用 --pre-merge")
    elif args.base_sha is not None or args.head_sha is not None:
        parser.invalid("冻结版本参数仅用于基线检查")
    independent = args.ci_only or args.base_ci or args.pre_merge
    if independent:
        if any(value is not None for value in (args.parent, args.phase, args.closing)):
            parser.invalid("独立检查不接受工单和阶段参数")
        args.pr = args.ci_pr
    elif args.pr is None or not args.phase or args.ci_pr is not None or args.json or args.wait:
        parser.invalid("联合检查需要父工单、PR 和 --phase，不接受独立验收选项")
    if args.closing is not None and (args.phase != "before" or args.closing < 1):
        parser.invalid("--closing 仅限关单前的正整数编号")
    if (not args.base_ci and not positive(args.pr)) or not re.fullmatch(r"[\w./-]+", args.branch):
        parser.invalid("PR 编号或分支名无效")
    try:
        raise SystemExit(ci_only(args) if independent else audit(args))
    except VerificationError as error:
        print(f"无法核实：{error}", file=sys.stderr)
        raise SystemExit(2)
