"""只读核对 GitHub 父工单和直接子工单的验收清单。"""

import argparse
from dataclasses import dataclass, field
from html.parser import HTMLParser
import json
import re
import subprocess
import sys
from typing import Optional


class VerificationError(Exception):
    """未取得可核实的完整工单数据。"""


class NetworkError(VerificationError):
    """可暂时重试的网络错误，不保留 gh 的原始诊断。"""


def read_api(endpoint, *options, timeout=60):
    command = ["gh", "api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json", endpoint, *options]
    try:
        result = subprocess.run(command, capture_output=True, check=True, timeout=timeout)
    except subprocess.TimeoutExpired:
        raise NetworkError("GitHub 网络查询超时") from None
    except subprocess.CalledProcessError as error:
        diagnostic = error.stderr.lower()
        if re.search(rb"http 4\d\d\b", diagnostic):
            raise VerificationError("GitHub 请求被拒绝，请检查目标和读取权限") from None
        if re.search(rb"timeout|timed out|connection (reset|refused)|temporary failure|"
                     rb"unexpected eof|network is unreachable|http (502|503|504)\b", diagnostic):
            raise NetworkError("GitHub 网络暂时异常") from None
        raise VerificationError("GitHub 查询失败，请检查 gh、网络和读取权限") from None
    except OSError:
        raise VerificationError("无法执行 gh，请检查安装和权限") from None
    try:
        return json.loads(result.stdout)
    except ValueError:
        raise VerificationError("GitHub 返回的 JSON 无效或不完整") from None


def list_rows(endpoint, label):
    result = read_api(endpoint, "--paginate", "--slurp")
    if (not isinstance(result, list) or not result
            or any(not isinstance(page, list) or (not page and len(result) > 1) for page in result)):
        raise VerificationError(f"{label} 分页格式异常")
    return [row for page in result for row in page]


class Checklist(HTMLParser):
    def __init__(self):
        super().__init__()
        self.checked = 0
        self.missing = []
        self.labels = []

    def handle_starttag(self, tag, attrs):
        if tag == "li":
            self.labels.append(None)
        elif tag == "input" and self.labels and dict(attrs).get("type") == "checkbox":
            if "checked" in dict(attrs):
                self.checked += 1
            else:
                self.labels[-1] = []
                self.missing.append(self.labels[-1])

    def handle_data(self, data):
        if self.labels and self.labels[-1] is not None:
            self.labels[-1].append(data)

    def handle_endtag(self, tag):
        if tag == "li" and self.labels:
            self.labels.pop()


@dataclass
class Issue:
    repository: str
    number: int
    state: str
    state_reason: Optional[str]
    checked: int
    missing: list[str]
    body_html: str = field(default="", repr=False)
    comment_count: Optional[int] = None

    @property
    def has_checklist(self):
        return bool(self.checked or self.missing)

    @property
    def complete(self):
        return self.checked > 0 and not self.missing

    @property
    def closed_with_gaps(self):
        return self.state == "closed" and bool(self.missing)


def parse_issue(raw):
    if (not isinstance(raw, dict) or "pull_request" in raw
            or type(raw.get("number")) is not int or raw["number"] < 1
            or raw.get("state") not in ("open", "closed")
            or not isinstance(raw.get("repository_url"), str)):
        raise VerificationError("工单字段不完整或类型异常")
    match = re.fullmatch(r"https://api\.github\.com/repos/([\w.-]+/[\w.-]+)", raw["repository_url"])
    if not match:
        raise VerificationError("无法识别工单所在仓库")
    html = raw.get("body_html")
    if html is None and "body" in raw and raw["body"] in (None, ""):
        html = ""
    if not isinstance(html, str):
        raise VerificationError("缺少工单渲染正文")
    checklist = Checklist()
    checklist.feed(html)
    checklist.close()
    missing = []
    for parts in checklist.missing:
        text = " ".join("".join(parts).split())
        missing.append("".join(char for char in text if char.isprintable()))
    return Issue(match[1], raw["number"], raw["state"], raw.get("state_reason"),
                 checklist.checked, missing, html, raw.get("comments"))


def check_issues(parent_number: int) -> list[Issue]:
    """返回父工单及所有直接子工单；无法核实时抛出 VerificationError。"""
    if type(parent_number) is not int or parent_number < 1:
        raise VerificationError("父工单编号必须是正整数")
    endpoint = f"repos/{{owner}}/{{repo}}/issues/{parent_number}"
    raw = read_api(endpoint)
    parent = parse_issue(raw)
    if parent.number != parent_number:
        raise VerificationError("返回的父工单编号不符")
    summary = raw.get("sub_issues_summary")
    if not isinstance(summary, dict) or type(summary.get("total")) is not int or summary["total"] < 0:
        raise VerificationError("缺少有效的子工单总数")
    expected = summary["total"]
    rows = list_rows(endpoint + "/sub_issues?per_page=100", "子工单")
    children = [parse_issue(child) for child in rows]
    if len(children) != expected:
        raise VerificationError(f"应有 {expected} 个子工单，实际返回 {len(children)} 个")
    issues = [parent, *children]
    if len({(issue.repository.lower(), issue.number) for issue in issues}) != len(issues):
        raise VerificationError("工单重复，请重新核对分页结果")
    return issues


def counts(checked, missing):
    return f"共 {checked + missing} 项，已勾选 {checked}，未勾选 {missing}"


def print_report(issues):
    repository = issues[0].repository
    print(f"仓库：{repository}")
    for index, issue in enumerate(issues):
        role = "子工单" if index else "父工单"
        prefix = "" if issue.repository == repository else issue.repository
        status = "已关闭" if issue.state == "closed" else "开放"
        note = "" if issue.has_checklist else "（无清单，待人工核实）"
        print(f"{role} {prefix}#{issue.number} {status}：{counts(issue.checked, len(issue.missing))}{note}")
        for label in issue.missing:
            print(f"  - [ ] {label}")
    closed = sum(issue.state == "closed" for issue in issues)
    complete = sum(issue.complete for issue in issues)
    print(f"汇总：已关闭 {closed}/{len(issues)}，清单完成 {complete}/{len(issues)}，"
          + counts(sum(issue.checked for issue in issues), sum(len(issue.missing) for issue in issues)))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("parent_number", type=int, help="父工单编号")
    try:
        issues = check_issues(parser.parse_args().parent_number)
    except VerificationError as error:
        print(f"无法核实：{error}", file=sys.stderr)
        raise SystemExit(2)
    print_report(issues)
    raise SystemExit(1 if any(issue.closed_with_gaps for issue in issues) else 0)
