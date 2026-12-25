"""Scan index blobs, worktree files, release snapshots or each outgoing commit."""
import argparse
import fnmatch
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
CONFIG = ROOT / '.gitleaks.toml'
# Only the exact reviewed line, file and rule are exempt, never an entire fixture.
REVIEWED = ROOT / 'scripts/reviewed-lines.json'
BLOCKED = ('*.env', 'sensitive-patterns.json', '.gitleaks.local.toml',
           '.env', '.env.*', '.netrc', 'mysql.json', 'credentials.json', 'master-key',
           'access-password', 'database-password', 'node-id', 'id_rsa', 'id_ed25519',
           '*.pem', '*.p12', '*.pfx', '*.key', '*.db', '*.sqlite*', '*.dump', '*.sql.gz',
           '*.backup.sql', '*.har', '*.log', '*.zip', '*.bundle', 'gitleaks-report.*')


def git(*args):
    return subprocess.check_output(['git', *args], stderr=subprocess.DEVNULL)


def private_rules():
    try:
        name = os.fsdecode(git('config', '--get', 'relaygauge.sensitivePatterns')).rstrip('\n')
    except subprocess.CalledProcessError as error:
        if error.returncode == 1:
            return []  # Public checkout, no private list configured.
        raise
    return [rule.lower().encode() for rule in read_private_settings(Path(name))]


def read_private_settings(path):
    info = path.lstat()
    if (not path.is_absolute() or path.resolve().is_relative_to(ROOT) or
            not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or
            stat.S_IMODE(info.st_mode) != 0o600):
        raise ValueError('unsafe private settings')
    rules = json.loads(path.read_bytes())
    if not isinstance(rules, list) or not rules or not all(
            isinstance(s, str) and s.strip() and '\n' not in s for s in rules):
        raise ValueError('invalid private settings')
    return rules


def read_file(path):
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError('not a regular file')
    return path.read_bytes()


def snapshot(root):
    if root.is_symlink() or not root.is_dir():
        raise ValueError('invalid root')
    def fail(error):
        raise error
    for folder, dirs, names in os.walk(root, onerror=fail):
        for name in dirs + names:
            if name.lower() == '.git' or (Path(folder) / name).is_symlink():
                raise ValueError('git metadata or symlink')
        for name in names:
            path = Path(folder) / name
            relative = path.relative_to(root)
            if (relative.is_relative_to('.trellis/workspace') and
                    relative != Path('.trellis/workspace/index.md')):
                raise ValueError('personal workspace')
            yield str(relative), read_file(path)


def working():
    paths = git('ls-files', '--cached', '--others', '--exclude-standard', '-z')
    for name in paths.split(b'\0')[:-1]:
        path = Path(os.fsdecode(name))
        if any(parent.is_symlink() for parent in path.parents):
            raise ValueError('symlink parent')
        try:
            yield str(path), read_file(path)
        except FileNotFoundError:
            continue  # Locally deleted tracked file.


def changed_blobs(command, seen):
    # Raw records contain the new blob ID, independent of unstaged edits and filters.
    raw = git(*command, '-r', '-z', '--raw', '--no-abbrev', '--no-renames',
              '--diff-filter=d', '--').split(b'\0')[:-1]
    for i in range(0, len(raw), 2):
        _, mode, _, oid, _ = raw[i].split()
        name = os.fsdecode(raw[i + 1])
        if mode not in (b'100644', b'100755'):
            raise ValueError('non-file Git object')
        if (name, oid) not in seen:
            seen.add((name, oid))
            yield name, git('cat-file', 'blob', oid)


def commit_range(base, head):
    def resolve(ref):
        return git('rev-parse', '--verify', '--end-of-options', ref + '^{commit}').decode().strip()
    if git('rev-parse', '--is-shallow-repository').strip() != b'false':
        raise ValueError('incomplete history')
    target = resolve(head)
    revision = target if re.fullmatch('0{40}|0{64}', base) else resolve(base) + '..' + target
    seen = set()
    for row in git('rev-list', '--parents', revision).splitlines():
        commit, *parents = row.split()
        yield 'commit-' + commit[:12].decode(), git('show', '-s', '--format=%B', commit)
        # Every side commit is visited too. Compare merges to their first parent.
        yield from changed_blobs(['diff-tree', '--root', '--no-commit-id', *parents[:1], commit], seen)


def blocked(name):
    path = Path(name.lower())
    if path.name in ('.env.example', '.env.sample') or str(path) == 'deploy/config.example.env':
        return False
    return (any(fnmatch.fnmatchcase(path.name, p) for p in BLOCKED) or
            '.relaygauge' in path.parts)


def run_gitleaks(folder, files):
    # Anonymous files: do not expose original paths in diagnostics or allow path-based skips.
    reviewed = json.loads(REVIEWED.read_bytes())
    result = subprocess.run([
        'gitleaks', 'dir', '--config', str(CONFIG), '--no-banner', '--no-color',
        '--ignore-gitleaks-allow', '--redact=100', '--exit-code', '42',
        '--report-format', 'json', '--report-path', '-', str(folder),
    ], cwd=folder, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=180)
    findings = json.loads(result.stdout)
    if not isinstance(findings, list) or result.returncode != (42 if findings else 0):
        raise ValueError('invalid scan result')
    for item in findings:
        key = Path(item['File']).name
        name = files[key]
        line, rule = int(item['StartLine']), item['RuleID']
        if not re.fullmatch('[a-z0-9._-]+', rule):
            raise ValueError('invalid rule')
        allowed = reviewed.get(name, {}).get(rule)
        if allowed and line == item['EndLine']:
            text = (folder / key).read_bytes().split(b'\n')[line - 1].strip()
            if hashlib.sha256(text).hexdigest() in allowed:
                continue
        yield name, line, rule


def scan(entries, rules):
    issues = set()
    hidden = set()
    with tempfile.TemporaryDirectory(prefix='sensitive-') as tmp:
        folder = Path(tmp)
        files = {}
        for name, data in entries:
            if name.startswith('.trellis/workspace/') and name != '.trellis/workspace/index.md':
                hidden.add(name)
            if blocked(name):
                issues.add((name, 0, 'private-artifact'))
            encoded = os.fsencode(name)
            if rules:
                normalized = data.lower().replace(b'\\/', b'/')
                for i, pattern in enumerate(rules, 1):
                    if pattern in encoded.lower():
                        hidden.add(name)
                        issues.add((name, 0, f'private-{i}'))
                    at = normalized.find(pattern)
                    if at >= 0:
                        issues.add((name, 1 + normalized.count(b'\n', 0, at), f'private-{i}'))
            key = f'{len(files)}.txt'
            files[key] = name
            (folder / key).write_bytes(data)
        if files:
            names = list(files.values())
            # Keep the filename list separate from contents and handle control characters.
            (folder / 'names.txt').write_bytes(b'\n'.join(os.fsencode(n).replace(b'\n', b'?') for n in names))
            files['names.txt'] = None
            for name, line, rule in run_gitleaks(folder, files):
                if name is None:
                    name = names[line - 1]
                    hidden.add(name)
                    line = 0
                issues.add((name, line, rule))
    for name, line, rule in sorted(issues):
        location = ('file-' + hashlib.sha256(os.fsencode(name)).hexdigest()[:12]
                    if name in hidden else json.dumps(name, ensure_ascii=True))
        print(f'{location}:{line} [{rule}] 请在本地核实并脱敏。', file=sys.stderr)
    return bool(issues)


def main():
    parser = argparse.ArgumentParser()
    modes = parser.add_subparsers(dest='mode', required=True)
    modes.add_parser('staged')
    modes.add_parser('working')
    modes.add_parser('message').add_argument('path', type=Path)
    modes.add_parser('snapshot').add_argument('path', type=Path)
    history = modes.add_parser('range')
    history.add_argument('base')
    history.add_argument('head')
    args = parser.parse_args()
    if args.mode in ('snapshot', 'message'):
        args.path = args.path.absolute()
    os.chdir(ROOT)
    if not CONFIG.is_file() or not REVIEWED.is_file():
        raise ValueError('missing public rules')
    if subprocess.check_output(['gitleaks', 'version'], stderr=subprocess.DEVNULL).strip() != b'8.30.1':
        raise ValueError('wrong version')
    rules = private_rules()
    if args.mode == 'staged':
        entries = changed_blobs(['diff', '--cached'], set())
    elif args.mode == 'working':
        entries = working()
    elif args.mode == 'message':
        entries = [('commit-message', read_file(args.path))]
    elif args.mode == 'snapshot':
        entries = snapshot(args.path)
    else:
        entries = commit_range(args.base, args.head)
    if scan(entries, rules):
        return 1
    print('敏感信息检查通过（公共规则' + (' + 私有规则' if rules else '') + '）。')
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (OSError, ValueError, IndexError, KeyError, TypeError, AttributeError, subprocess.SubprocessError):
        print('检查未完成：请核对 Gitleaks 8.30.1、规则文件、Git 范围和文件类型。', file=sys.stderr)
        sys.exit(2)
