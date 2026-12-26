"""按已审阅的本地计划交付同一仓库的父单和直接子单。"""

import argparse
import fcntl
from graphlib import CycleError, TopologicalSorter
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).resolve().parent))
import delivery_check as audit
from issue_check import VerificationError, check_issues, list_rows, parse_issue, read_api


def require(condition, reason):
    if not condition:
        raise VerificationError(reason)


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=False).encode()).hexdigest()


def order(parent, graph):
    edges = dict(graph)
    edges[parent] = set(graph) - {parent}
    try:
        return list(TopologicalSorter(edges).static_order())
    except CycleError:
        raise VerificationError('工单依赖成环或子单依赖父单') from None


def pending_lines(body):
    require(isinstance(body, str) and not re.search(r'(?m)^\s*(```|~~~)', body),
            '正文含代码围栏或非文本，需人工核对清单')
    return [index for index, line in enumerate(body.splitlines(), 1)
            if re.match(r'^ *[-+*] \[ \] +\S', line)]


def checked_body(body, lines):
    require(isinstance(lines, list) and all(map(audit.positive, lines)) and lines == pending_lines(body),
            '待勾选行与逐项确认不符')
    parts = body.splitlines(keepends=True)
    for index in lines:
        parts[index - 1] = parts[index - 1].replace('[ ]', '[x]', 1)
    return ''.join(parts)


def draft(issue, data, merge, commits, history):
    summary, verification, manual = data['summary'], data['verification'], data['manual']
    require(all(isinstance(value, str) and all(char.isprintable() for char in value)
                for value in (summary, verification, manual)) and len(summary.strip()) >= 3 and verification.strip(),
            f'#{issue.number} 须填写单行摘要与实测结果')
    if manual or audit.needs_manual_review(issue, summary + '\n' + verification):
        require(re.fullmatch(r'(通过|不适用)：\S.+', manual.strip()), '人工验收需在 manual 填写结论及依据')
    evidence = audit.VERIFIED.search(verification)
    require(evidence and not audit.CONDITIONAL.search(verification, 0, evidence.start()), '验证须单独给出实测通过结论')
    require(isinstance(data['commits'], list) and all(value in commits for value in data['commits']),
            '提交不在本次 PR 中')
    links = [f'https://github.com/{issue.repository}/commit/{value}'
             for value in dict.fromkeys([merge, *data['commits']])]
    fields = [f'改动：{summary}', *links, history, f'验证：{verification}']
    if manual:
        fields.append('人工验收：' + ('已' if manual.startswith('通过') else '') + manual)
    text = '\n\n'.join(filter(None, fields))
    result = audit.AuditResult()
    audit.check_explanation(issue, text, result)
    require(not result.pending, '；'.join(result.pending))
    return text


def pr_info(number, repository):
    require(audit.positive(number), 'PR 号无效')
    pr = read_api(f'{audit.ROOT}/pulls/{number}')
    result = audit.AuditResult()
    merge = audit.check_pr(pr, SimpleNamespace(pr=number, branch='reg', ci_only=False), repository, result)
    require(merge, 'PR 未合并到目标仓库 reg')
    return pr, merge


def history_note(previous, repository, merge):
    if previous is None:
        return ''
    _, original = pr_info(previous, repository)
    require(audit.contains_merge(original, merge, strict=True), '补修未包含原合并提交')
    run = audit.exact_run(audit.workflow('reg'), original)
    url = f'https://github.com/{repository}'
    status = 'missing'
    if run is not None:
        path = audit.run_path(run, repository, 'reg', original)
        status = f'{audit.outcome(run)} {url}/{path}'
    return f'原 PR #{previous}：{url}/commit/{original}，原 CI 记录：{status}。本次按补修合并提交验收。'


def dependencies(raw, scope, *, require_completed=False):
    number = raw['number']
    rows = list_rows(f'{audit.ROOT}/issues/{number}/dependencies/blocked_by?per_page=100', '阻塞关系')
    blockers = [parse_issue(row) for row in rows]
    total = raw['issue_dependencies_summary']['total_blocked_by']
    require(type(total) is int and len(blockers) == total == len({item.number for item in blockers}),
            f'#{number} 依赖不完整')
    for item in blockers:
        require(item.repository == scope.repository and item.number != number, f'#{number} 存在跨库或循环依赖')
        if require_completed or item.number not in scope.numbers:
            require(completed(item), f'#{number} 的依赖 #{item.number} 尚未完成')
    return sorted(item.number for item in blockers)


def completed(issue):
    return issue.state == 'closed' and issue.state_reason == 'completed'


def current(scope, number):
    raw = read_api(f'{audit.ROOT}/issues/{number}')
    issue = parse_issue(raw)
    require(issue.number == number and issue.repository == scope.repository and issue.has_checklist,
            f'#{number} 工单或清单异常')
    require(completed(issue) and issue.complete or issue.state == 'open' and
            any(user['login'] == scope.actor for user in raw['assignees']), f'#{number} 未领取或关闭状态不符')
    return issue, raw


def snapshot(parent, number, previous):
    require(previous is None or audit.positive(previous) and previous != number, '原 PR 号无效或与补修重复')
    issues = check_issues(parent)
    repo = issues[0].repository
    require(all(item.repository == repo for item in issues), '跨仓库范围须人工处理')
    pr, merge = pr_info(number, repo)
    result = audit.AuditResult()
    audit.check_scope(pr, issues, result)
    audit.check_ci(repo, 'reg', merge, pr.get('merged_at'), result)
    require(not result.blockers and not result.pending, '；'.join(result.blockers + result.pending))
    actor = read_api('user')['login']
    require(isinstance(actor, str) and actor, '未确认操作账号')
    scope = SimpleNamespace(repository=repo, actor=actor, parent=parent, pr=number, merge=merge,
                            previous=previous, history=history_note(previous, repo, merge),
                            numbers=[item.number for item in issues], commits=audit.pr_commits(pr))
    scope.rows = {item.number: current(scope, item.number) for item in issues}
    graph = {key: dependencies(raw, scope) for key, (_, raw) in scope.rows.items()}
    scope.graph = graph
    scope.order = order(parent, {key: [dep for dep in deps if dep in graph] for key, deps in graph.items()})
    return scope


def header(scope):
    return dict(repository=scope.repository, actor=scope.actor, parent=scope.parent, pr=scope.pr, merge=scope.merge,
                previous=scope.previous, history=scope.history, dependencies={str(key): value for key, value in scope.graph.items()})


def comments(number):
    return list_rows(f'{audit.ROOT}/issues/{number}/comments?per_page=100', '交付评论')


def template(scope):
    tickets = {}
    for number in scope.order:
        issue, raw = scope.rows[number]
        if completed(issue):
            continue
        body = raw['body']
        lines = pending_lines(body)
        require(len(lines) == len(issue.missing), f'#{number} 正文与渲染清单不符，需人工处理')
        notes = comments(number)
        check_notes(issue, notes)
        tickets[str(number)] = dict(before=digest(body), after=digest(checked_body(body, lines)),
                                    comments=digest_notes(notes), pending=lines, verified=[],
                                    summary='', verification='', manual='', commits=[])
    return dict(**header(scope), tickets=tickets)


def digest_notes(notes):
    return digest([(item['id'], item['user']['login'], item['author_association'], item['updated_at'], item['body'])
                   for item in notes])


def check_notes(issue, notes):
    record, correction = audit.review_comments(issue, notes)
    require(not correction and not (record and audit.has_unresolved(record[1].text)),
            f'#{issue.number} 现有评论含否定或待办，须先人工复核')
    return record


def check_target(scope, number, data, text, *, executing=True):
    issue, raw = current(scope, number)
    require(dependencies(raw, scope, require_completed=executing) == scope.graph[number], '依赖已变动')
    body = raw['body']
    require(data['pending'] == data['verified'], f'#{number} 尚有未确认的清单行')
    if digest(body) == data['before']:
        body = checked_body(body, data['verified'])
        require(len(issue.missing) == len(data['verified']), '渲染清单已变化')
    require(digest(body) == data['after'] and (body != raw['body'] or issue.complete), '正文或清单已变化')
    notes = comments(number)
    record = check_notes(issue, notes)
    posted = bool(notes and notes[-1]['body'] == text and notes[-1]['user']['login'] == scope.actor)
    require(digest_notes(notes[:-1] if posted else notes) == data['comments'], '评论已变化，需重新审阅')
    if posted or completed(issue):
        require(posted and record and record[0] == notes[-1]['id'] and scope.merge in record[1].commits,
                '未确认本次账号、评论与合并提交')
        result = audit.AuditResult()
        audit.check_explanation(issue, record[1].text, result)
        require(not result.pending, '远端交付记录未通过复核')
    return issue, body, posted


def write(scope, number, payload, *, comment=False):
    require(read_api('user')['login'] == scope.actor, '操作账号已变动')
    endpoint = f'repos/{scope.repository}/issues/{number}' + ('/comments' if comment else '')
    command = ['gh', 'api', '--method', 'POST' if comment else 'PATCH', endpoint, '--input', '-', '--silent']
    try:
        subprocess.run(command, input=json.dumps(payload).encode(), capture_output=True, check=True, timeout=60)
    except (OSError, subprocess.SubprocessError):
        raise VerificationError(f'#{number} 写入结果不确定，请重新预览，禁止盲目重试') from None


def deliver(scope, number, data, text):
    issue, body, posted = check_target(scope, number, data, text)
    if completed(issue):
        return
    if not posted:
        write(scope, number, dict(body=text), comment=True)
        issue, body, posted = check_target(scope, number, data, text)
        require(posted, '交付评论未写入')
    if not issue.complete:
        write(scope, number, dict(body=body))
        issue, _, posted = check_target(scope, number, data, text)
        require(issue.complete and posted, '清单写入或交付评论未确认')
    options = SimpleNamespace(parent=scope.parent, pr=scope.pr, branch='reg', ci_only=False,
                              phase='before', closing=number)
    require(audit.audit(options) == 0, '关单前联合检查未通过')
    issue, _, posted = check_target(scope, number, data, text)
    require(posted and issue.complete, '关单前证据已变动')
    if not completed(issue):
        write(scope, number, dict(state='closed', state_reason='completed'))
    issue, _, _ = check_target(scope, number, data, text)
    require(completed(issue), f'#{number} 未确认完成')


def execute(scope, plan, approval):
    tickets = plan['tickets']
    require(plan == dict(**header(scope), tickets=tickets) and set(tickets) <= set(map(str, scope.numbers)),
            '仓库、账号、合并提交或依赖与计划不符')
    drafts = {}
    changes = {}
    with tempfile.TemporaryDirectory() as folder:
        for number in scope.order:
            issue, _ = scope.rows[number]
            if str(number) not in tickets:
                result = audit.AuditResult()
                audit.check_record(issue, scope.commits, result)
                require(completed(issue) and not result.pending, f'#{number} 不在计划且无完整交付证据')
                continue
            data = tickets[str(number)]
            text = draft(issue, data, scope.merge, scope.commits, scope.history)
            _, body, _ = check_target(scope, number, data, text, executing=False)
            Path(folder, f'{number}.md').write_text(text + '\n\n' + body)
            lines = body.splitlines()
            changes[number] = [(index, lines[index - 1]) for index in data['verified']]
            drafts[number] = text
        subprocess.run(['./scripts/check-sensitive.sh', 'snapshot', folder], check=True)
    token = digest([plan, drafts])
    if approval is None:
        for number, text in drafts.items():
            print(f'#{number} 依赖 {scope.graph[number]}；确认行 [ ] → [x]：')
            for index, line in changes[number]:
                print(f'  {index}: {line}')
            print(text)
        print('计划摘要：' + token)
        return
    require(approval == token, '预览摘要不匹配')
    for number, text in drafts.items():
        deliver(scope, number, tickets[str(number)], text)
    require(audit.audit(SimpleNamespace(parent=scope.parent, pr=scope.pr, branch='reg', ci_only=False,
                                        phase='after', closing=None)) == 0, '关单后复核未通过')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('plan', type=Path)
    actions = parser.add_mutually_exclusive_group()
    actions.add_argument('--init', nargs=2, type=int, metavar=('PARENT', 'PR'))
    actions.add_argument('--apply', metavar='PREVIEW_DIGEST')
    parser.add_argument('--previous-pr', type=int)
    args = parser.parse_args()
    os.umask(0o077)
    require(Path.cwd() == Path(__file__).resolve().parents[1] and not args.plan.resolve().is_relative_to(Path.cwd()),
            '在仓库根目录执行，使用仓库外私有计划文件')
    if args.init:
        scope = snapshot(*args.init, args.previous_pr)
        plan = template(scope)
        with args.plan.open('x') as stream:
            json.dump(plan, stream, ensure_ascii=False, indent=2)
        print('已生成本地模板；按依赖顺序核对：', scope.order)
        return
    require(args.previous_pr is None and not args.plan.is_symlink() and args.plan.is_file(),
            '请使用普通计划文件；仅初始化时可指定原 PR')
    with args.plan.open() as stream:
        info = os.fstat(stream.fileno())
        require(info.st_uid == os.getuid() and not info.st_mode & 0o077, '计划文件须私有')
        try:
            fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise VerificationError('该计划正在使用') from None
        plan = json.load(stream)
        scope = snapshot(plan['parent'], plan['pr'], plan['previous'])
        execute(scope, plan, args.apply)


if __name__ == '__main__':
    try:
        main()
    except VerificationError as error:
        sys.exit(str(error))
    except (ValueError, TypeError, KeyError, IndexError, AttributeError, OSError, subprocess.SubprocessError):
        sys.exit('计划、远端数据或敏感信息检查异常，已停止')
