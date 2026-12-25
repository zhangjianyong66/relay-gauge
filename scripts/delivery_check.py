"""只读核对父子工单、PR、合并提交 CI 与交付证据。"""

import argparse
from html.parser import HTMLParser
from pathlib import Path
import re
import sys
from urllib.parse import quote

sys.path.insert(0, str(Path(__file__).resolve().parent))
from issue_check import VerificationError, check_issues, print_report, read_api


ROOT = "repos/{owner}/{repo}"
REQUIRED = ("Security checks", "Quick checks", "Full suite with isolated MySQL",
            "Browser acceptance with isolated MySQL")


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


def check_scope(pr, issues, blockers, pending):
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
                pending.append("PR 声明无法完整识别，请逐项使用 Refs #编号")
                break
    local = {issue.number for issue in issues if issue.repository == parent.repository}
    print(f"PR 声明：{numbers(declared)}；未声明：{numbers(local - declared)}")
    if parent.number not in declared:
        blockers.append("PR 未声明父工单")
    if declared - local:
        pending.append(f"声明超出父子范围：{numbers(declared - local)}")
    return declared & local


def check_phase(args, issues, scope, blockers, pending):
    closing = (args.closing or args.parent) if args.phase == "before" else None
    print(f"关单前：#{closing}" if closing else "关单后：复核全部工单")
    if closing and closing not in scope:
        blockers.append(f"PR 未声明待关工单 #{closing} 或不在父子范围")
    for issue in issues:
        if issue.repository != issues[0].repository:
            pending.append(f"跨仓库工单 {issue.repository}#{issue.number} 需单独核对")
            continue
        current = issue.number == closing
        if closing and closing != args.parent and not current and issue.state == "open":
            continue
        if not issue.has_checklist:
            pending.append(f"#{issue.number} 无清单")
        elif not issue.complete:
            blockers.append(f"#{issue.number} 清单未完成")
        if issue.state == "closed":
            if issue.state_reason == "completed":
                continue
        elif current:
            continue
        blockers.append(f"#{issue.number} 未以完成状态关闭")


def check_pr(pr, args, repository, blockers):
    if (not isinstance(pr, dict) or pr.get("number") != args.pr or type(pr.get("merged")) is not bool
            or pr.get("state") not in ("open", "closed") or type(pr.get("draft")) is not bool
            or not isinstance(pr.get("base"), dict) or not isinstance(pr["base"].get("repo"), dict)):
        raise VerificationError("PR 编号或字段异常")
    base = pr["base"]
    if base["repo"].get("full_name") != repository:
        blockers.append("目标仓库不符")
    if base.get("ref") != args.branch:
        blockers.append("目标分支不符")
    if not pr["merged"]:
        state = "草稿" if pr["draft"] else "已提交" if pr["state"] == "open" else "已关闭"
        blockers.append(f"PR #{args.pr} {state}，未合并")
    elif pr["state"] != "closed" or pr["draft"] or not sha(pr.get("merge_commit_sha")):
        raise VerificationError("PR 合并提交或状态异常")
    elif not blockers:
        return pr["merge_commit_sha"]


def pages(endpoint, key):
    result = read_api(endpoint, "--paginate", "--slurp")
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


def outcome(item):
    if item is None:
        return "未运行"
    if item.get("status") != "completed":
        if item.get("status") == "in_progress":
            return "运行中"
        return "等待" if item.get("status") in ("pending", "queued", "requested", "waiting") else "未知"
    result = item.get("conclusion")
    if not isinstance(result, str):
        return "未知"
    return {"success": "成功", "failure": "失败", "cancelled": "取消", "skipped": "跳过",
            "timed_out": "超时", "action_required": "需操作", "neutral": "中性"}.get(result, "未知")


def check_jobs(run, path, blockers):
    jobs = pages(f"{ROOT}/{path}/jobs?per_page=100", "jobs")
    for job in jobs:
        if (job.get("head_sha") != run["head_sha"] or job.get("head_branch") != run["head_branch"]
                or not positive(job.get("run_id")) or job["run_id"] != run["id"]
                or not positive(job.get("run_attempt")) or job["run_attempt"] != run["run_attempt"]):
            raise VerificationError("CI 任务来源、提交或轮次不符")
    for name in REQUIRED:
        matches = [job for job in jobs if job.get("name") == name]
        if len(matches) > 1:
            raise VerificationError(f"{name} 重复")
        result = outcome(matches[0] if matches else None)
        if result == "成功":
            print(f"{name}：成功")
        else:
            blockers.append(f"{name}：{result}")


def check_ci(repository, branch, merge, blockers):
    print(f"已合并：{merge}")
    ref = quote(branch, safe="")
    target = read_api(f"{ROOT}/branches/{ref}")
    if (not isinstance(target, dict) or target.get("name") != branch
            or not isinstance(target.get("commit"), dict) or not sha(target["commit"].get("sha"))):
        raise VerificationError("目标分支信息异常")
    tip = target["commit"]["sha"]
    runs_url = f"{ROOT}/actions/workflows/ci.yml/runs?branch={ref}&event=push"
    runs = pages(f"{runs_url}&head_sha={merge}&per_page=100", "workflow_runs")
    if len(runs) > 1:
        raise VerificationError("合并提交 CI 运行不唯一")
    run = runs[0] if runs else None
    if run is not None:
        path = run_path(run, repository, branch, merge)
        print(f"CI：https://github.com/{repository}/{path}")
    if outcome(run) != "成功":
        blockers.append(f"合并提交 CI：{outcome(run)}")
    else:
        print("合并提交 CI：成功")
    if run is not None:
        check_jobs(run, path, blockers)
    if tip == merge:
        return
    comparison = read_api(f"{ROOT}/compare/{merge}...{tip}?per_page=1")
    contains = (isinstance(comparison, dict) and comparison.get("status") == "ahead"
                and isinstance(comparison.get("base_commit"), dict) and comparison["base_commit"].get("sha") == merge
                and isinstance(comparison.get("merge_base_commit"), dict)
                and comparison["merge_base_commit"].get("sha") == merge)
    if not contains:
        blockers.append("无法证明目标分支包含合并提交")
    relation = "包含合并提交" if contains else "未证实包含合并提交"
    print(f"替代候选：{tip} {relation}，不能替代原提交 CI")
    candidates = pages(f"{runs_url}&head_sha={tip}&per_page=100", "workflow_runs")
    if not candidates:
        print("分支最新提交 CI：未运行")
    for candidate in candidates:
        path = run_path(candidate, repository, branch, tip)
        print(f"分支最新提交 CI：{outcome(candidate)} https://github.com/{repository}/{path}")


def list_rows(endpoint, label):
    result = read_api(endpoint, "--paginate", "--slurp")
    if (not isinstance(result, list) or not result
            or any(not isinstance(page, list) or (not page and len(result) > 1) for page in result)):
        raise VerificationError(f"{label} 分页格式异常")
    return [row for page in result for row in page]


def pr_commits(pr):
    rows = list_rows(f"{ROOT}/pulls/{pr['number']}/commits?per_page=100", "PR 提交")
    if (not positive(pr.get("commits")) or len(rows) != pr["commits"]
            or any(not isinstance(row, dict) or not sha(row.get("sha")) for row in rows)
            or len({row["sha"] for row in rows}) != len(rows)):
        raise VerificationError("PR 提交列表不完整或重复")
    return {pr["merge_commit_sha"], *(row["sha"] for row in rows)}


def check_explanation(issue, text, pending):
    number = issue.number
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    summary = any(len(line) >= 6 and not re.match(
        r"(?:合并提交|相关提交|主要提交|验证|测试|回归|验收|人工|CI|PR|\d{4}-|https?://)", line) for line in lines)
    if not summary:
        pending.append(f"#{number} 缺少改动摘要")
    verified = re.search(r"(?:测试|回归|检查|实测|复验|验收|affected|full|race|accept|\bCI)"
                         r"[ ：:、，\d项均已全部]{0,14}(?:通过|成功)(?![?？])", text, re.IGNORECASE)
    unresolved = re.search(r"(?:未|没有|不)(?:全部|能|完全|能全部)?(?:通过|完成|成功|验证|验收|测试|运行|结束)"
                           r"|待(?:确认|验收|验证|测试|复核|人工|上线|办)|仍需|尚需|未解决|阻塞|取消了验证"
                           r"|等待|被跳过|预计通过|[?？]|失败(?!即停|用例|场景|回滚)|\b(?:failed|pending|blocked)\b",
                           text, re.IGNORECASE)
    if not verified or unresolved:
        pending.append(f"#{number} 验证说明缺失、未通过或存在待办")
    requirements = VisibleBody(issue.body_html, issue.repository).text
    if re.search(r"(?:人工|手动)验收", text + "\n" + requirements):
        print(f"人工验收：#{number} 仅核对记录，不代替人工判断")
        if not re.search(r"(?:人工|手动)验收[：: ]*已?(?:通过|完成|不适用)", text):
            pending.append(f"#{number} 人工验收未确认")


def check_record(issue, commits, pending):
    repository, number = issue.repository, issue.number
    endpoint = f"{ROOT}/issues/{number}/comments?per_page=100"
    seen = set()
    records = []
    for comment in list_rows(endpoint, f"#{number} 评论"):
        if (not isinstance(comment, dict) or not positive(comment.get("id")) or comment["id"] in seen
                or comment.get("issue_url") != f"https://api.github.com/repos/{repository}/issues/{number}"):
            raise VerificationError(f"#{number} 评论来源或编号异常")
        seen.add(comment["id"])
        if comment.get("author_association") in ("OWNER", "MEMBER", "COLLABORATOR"):
            records.append(comment)
    if type(issue.comment_count) is not int or issue.comment_count != len(seen):
        raise VerificationError(f"#{number} 评论数量不符")
    if not records:
        pending.append(f"#{number} 缺少可信交付记录")
        return
    record = records[-1]
    body = VisibleBody(record.get("body_html"), repository)
    print(f"交付评论：https://github.com/{repository}/issues/{number}#issuecomment-{record['id']}")
    links = body.commits & commits
    if not links:
        pending.append(f"#{number} 缺少本次交付的永久提交链接")
    for commit in sorted(links):
        print(f"  https://github.com/{repository}/commit/{commit}")
    check_explanation(issue, body.text, pending)


def audit(args):
    issues = check_issues(args.parent)
    print_report(issues)
    blockers = []
    pending = []
    errors = []
    repository = issues[0].repository
    print(f"PR #{args.pr} 预期目标：{repository}:{args.branch}")
    pr = read_api(f"{ROOT}/pulls/{args.pr}")
    merge = check_pr(pr, args, repository, blockers)
    scope = check_scope(pr, issues, blockers, pending)
    check_phase(args, issues, scope, blockers, pending)
    if args.closing and args.closing != args.parent:
        print(f"本次仅检查 #{args.closing} 的交付记录，不代表父单可关闭")
        scope &= {args.closing}
    if not pr["merged"]:
        pending.append("合并后再核对 CI 与交付记录")
    if merge:
        print(f"永久链接：https://github.com/{repository}/commit/{merge}")
        try:
            check_ci(repository, args.branch, merge, blockers)
        except VerificationError as error:
            errors.append(f"CI：{error}")
        try:
            commits = pr_commits(pr)
        except VerificationError as error:
            errors.append(f"PR 提交：{error}")
        else:
            for issue in issues:
                if issue.repository == repository and issue.number in scope:
                    try:
                        check_record(issue, commits, pending)
                    except VerificationError as error:
                        errors.append(f"交付评论 #{issue.number}：{error}")
    for reason in blockers:
        print(f"阻塞：{reason}")
    for reason in pending:
        print(f"待人工确认：{reason}")
    if errors:
        raise VerificationError("；".join(errors))
    if blockers or pending:
        return 1
    print("关单后复核通过" if args.phase == "after" else "关单前检查通过")
    return 0


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("parent", type=int, help="父工单编号")
    parser.add_argument("pr", type=int, help="PR 编号")
    parser.add_argument("--phase", choices=("before", "after"), required=True)
    parser.add_argument("--branch", default="reg", help="预期目标分支（默认 reg）")
    parser.add_argument("--closing", type=int, help="关单前本次要关闭的工单（默认父单）")
    args = parser.parse_args()
    if args.closing is not None and (args.phase != "before" or args.closing < 1):
        parser.error("--closing 仅限关单前的正整数编号")
    if args.pr < 1 or not re.fullmatch(r"[\w./-]+", args.branch):
        parser.error("PR 编号或分支名无效")
    try:
        raise SystemExit(audit(args))
    except VerificationError as error:
        print(f"无法核实：{error}", file=sys.stderr)
        raise SystemExit(2)
