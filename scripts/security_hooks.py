"""Read-only Git security hook diagnosis for the current worktree."""
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import runpy
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
HEADER = '#!/usr/bin/env bash\nset -euo pipefail\n'
RUNNER = (HEADER + 'export PATH="$PATH:$HOME/.local/bin"\n'
          'exec python3 -I "$(dirname -- "$0")/check_sensitive.py" "$@"\n')
SCANNER = ROOT / 'scripts/check_sensitive.py'
SCANNER_SHA256 = '4f5d5972e9fe10d58134570eebd54106509102ceb3f695e667af87c82fbaff87'
HOOKS = {
    'pre-commit': HEADER + 'exec ./scripts/check-sensitive.sh staged\n',
    'commit-msg': HEADER + 'exec ./scripts/check-sensitive.sh message "$1"\n',
}
ADVICE = {
    'not-installed': '核对现有配置后按需安装。',
    'active': '当前工作树已加载项目配置。',
    'missing-reference': '配置文件未登记；先人工核实来源和原规则模式，不要覆盖。',
    'missing-file': '配置文件缺失；从可信备份核实原模式，禁止降级。',
    'missing-hookspath': '未加载钩子路径；核对工作树条件和配置内容，不要覆盖。',
    'broken-reference': '引用目标失效或不匹配；先人工核对来源，不要覆盖。',
    'legacy': '旧项目配置；先确认原规则模式，旧私有键不会被当前扫描器加载。',
    'legacy-key': '发现旧私有键；请人工核实私有规则，禁止降级。',
    'legacy-missing-file': '旧项目引用失效；从可信备份核实原模式，禁止降级。',
    'legacy-broken-reference': '旧项目同名引用指向其他位置；人工核实来源和原模式，不要覆盖。',
    'custom': '存在自定义钩子或配置；请人工核对，不要覆盖。',
    'overridden': '实际钩子目录被其他配置覆盖；核对配置优先级，不要覆盖。',
    'unverified': '无法确认配置归属或实际生效来源；请人工核对，不要覆盖。',
}


@dataclass(frozen=True)
class Configuration:
    owner: str
    state: str
    mode: str = 'unknown'


@dataclass(frozen=True)
class Diagnosis:
    config: Configuration
    components: dict[str, str]

    @property
    def healthy(self):
        if self.config.state != 'active':
            return False
        for component, status in self.components.items():
            expected = 'disabled' if component == 'private' and self.config.mode == 'public' else 'ok'
            if status != expected:
                return False
        return True


def git(*args):
    return os.fsdecode(subprocess.check_output(['git', *args], stderr=subprocess.DEVNULL)).removesuffix('\n')


def values(key):
    try:
        fields = git('config', '--null', '--show-origin', '--get-all', key).split('\0')[:-1]
    except subprocess.CalledProcessError as error:
        if error.returncode == 1:
            return []
        raise
    return list(zip(fields[::2], fields[1::2]))


def inspect_config():
    """Classify the effective setup from the worktree root, never authorize a write."""
    if Path(git('rev-parse', '--show-toplevel')) != ROOT:
        raise ValueError('wrong worktree')
    gitdir = Path(git('rev-parse', '--absolute-git-dir'))
    refs = values(f'includeIf.gitdir:{gitdir}.path')
    hooks = values('core.hooksPath')
    directory = Path(git('rev-parse', '--git-path', 'hooks'))
    current = gitdir / 'relaygauge-security.config'
    legacy = gitdir / 'modelcheck-security.config'
    old = bool(refs and refs[0][1] == str(legacy))
    previous = values('modelcheck.sensitivePatterns')
    present = values('relaygauge.sensitivePatterns')
    if previous and not old:
        return Configuration('unknown', 'legacy-key')
    if present and (old or not refs):
        return Configuration('unknown', 'unverified')
    if len(refs) > 1:
        return Configuration('unknown', 'unverified')
    settings = legacy if old else current
    if not refs or refs[0][1] != str(settings):
        if hooks:
            if directory.resolve() == ROOT / '.githooks':
                return Configuration('unknown', 'unverified')
            return Configuration('custom', 'custom')
        if refs:
            historical = Path(refs[0][1]).name == legacy.name
            return Configuration('unknown', 'legacy-broken-reference' if historical else 'broken-reference')
        if any(os.path.lexists(path) for path in (current, legacy)):
            return Configuration('unknown', 'missing-reference')
        if directory.is_dir() and any(not item.name.endswith('.sample') for item in directory.iterdir()):
            return Configuration('custom', 'custom')
        return Configuration('none', 'not-installed')
    if not settings.exists():
        return Configuration('unknown', 'legacy-missing-file' if old else 'missing-file')
    if not hooks:
        return Configuration('unknown', 'missing-hookspath')
    if directory.resolve() != ROOT / '.githooks':
        return Configuration('custom', 'overridden')
    local = Path(git('rev-parse', '--git-common-dir')) / 'config'
    origin = f'file:{settings}'
    info = settings.lstat()
    if (refs[0][0] != f'file:{local}' or settings.is_symlink() or not settings.is_file() or
            info.st_uid != os.getuid() or info.st_mode & 0o022 or info.st_nlink != 1 or
            os.path.lexists(current if old else legacy) or hooks != [(origin, '.githooks')]):
        return Configuration('unknown', 'unverified')
    private = previous if old else present
    if not matches_installer(settings, 'modelcheck' if old else 'relaygauge', private):
        return Configuration('unknown', 'unverified')
    mode = 'private' if private else 'public'
    return Configuration('legacy', 'legacy', mode) if old else Configuration('managed', 'active', mode)


def matches_installer(settings, project, private):
    expected = ['core.hookspath\n.githooks']
    if private:
        base = os.environ.get('XDG_CONFIG_HOME') or Path.home() / '.config'
        path = Path(base) / project / 'sensitive-patterns.json'
        if private != [(f'file:{settings}', str(path))]:
            return False
        expected.append(f'{project}.sensitivepatterns\n{path}')
    entries = git('config', '--no-includes', '--file', str(settings), '-z', '--list').split('\0')[:-1]
    return entries == expected


def script_status(path, expected):
    if path.is_symlink() or path.parent.is_symlink():
        return 'unsafe'
    if not path.is_file():
        return 'missing'
    if not os.access(path, os.X_OK):
        return 'not-executable'
    if path.stat().st_size != len(expected) or path.read_bytes() != expected.encode():
        return 'unexpected'
    return 'ok'


def tool_status(env=None):
    if not shutil.which('gitleaks', path=env.get('PATH') if env is not None else None):
        return 'missing'
    try:
        version = subprocess.check_output(['gitleaks', 'version'], env=env, stderr=subprocess.DEVNULL, timeout=10)
    except (OSError, subprocess.SubprocessError):
        return 'unavailable'
    return 'ok' if version.strip() == b'8.30.1' else 'wrong-version'


PUBLIC_PROBES = {
    'github-pat': 'ghp_' + 'abc123XYZ' * 4,
    'literal-api-token': 'sk-' + 'x' * 24,
    'authorization-header': 'Authorization: Bearer ' + 'x' * 24,
    'credential-url': 'mysql://fixture:' + 'x' * 24 + '@localhost/db',
    'private-key-header': '-----BEGIN ' + 'PRIVATE KEY-----',
    'local-user-directory': '/home/' + 'fixture' + '/data',
    'database-password': 'DB_PASSWORD=' + 'abc123XYZ' * 3,
    'deployment-identity': 'RELAYGAUGE_REMOTE_HOST=' + 'x' * 24,
}


def public_status(scanner, tool):
    for path in (scanner['CONFIG'], scanner['REVIEWED']):
        if path.is_symlink() or not path.is_file():
            return 'missing'
    try:
        reviewed = json.loads(scanner['REVIEWED'].read_bytes())
        for rules in reviewed.values():
            for hashes in rules.values():
                if not isinstance(hashes, list) or not all(re.fullmatch('[a-f0-9]{64}', item) for item in hashes):
                    return 'invalid'
        if tool != 'ok':
            return 'unchecked'
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            (folder / 'probe.txt').write_text('\n'.join(PUBLIC_PROBES.values()))
            findings = set(scanner['run_gitleaks'](folder, {'probe.txt': 'probe'}))
            if any(('probe', line, rule) not in findings for line, rule in enumerate(PUBLIC_PROBES, 1)):
                return 'invalid'
    except (OSError, ValueError, KeyError, IndexError, TypeError, AttributeError, subprocess.SubprocessError):
        return 'invalid'
    return 'ok'


def private_status(scanner):
    try:
        if scanner['private_rules']():
            return 'ok'
    except FileNotFoundError:
        return 'missing'
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError):
        return 'invalid'
    return 'legacy-inactive' if values('modelcheck.sensitivePatterns') else 'disabled'


def load_scanner():
    if (SCANNER.is_symlink() or not SCANNER.is_file() or
            hashlib.sha256(SCANNER.read_bytes()).hexdigest() != SCANNER_SHA256):
        return None
    return runpy.run_path(str(SCANNER))


def check_components(hook_startup):
    runtime = hook_startup and all(shutil.which(name) for name in ('dirname', 'python3'))
    yield 'runtime', 'ok' if runtime else 'missing'
    for hook, expected in HOOKS.items():
        path = Path(git('rev-parse', '--git-path', f'hooks/{hook}'))
        yield hook, script_status(path, expected)
    yield 'runner', script_status(ROOT / 'scripts/check-sensitive.sh', RUNNER)
    scanner = load_scanner()
    if not scanner:
        yield 'scanner', 'unexpected'
        return
    yield 'scanner', 'ok'
    tool = tool_status()
    yield 'gitleaks', tool
    yield 'public', public_status(scanner, tool)
    yield 'private', private_status(scanner)


def diagnose():
    """Run from the worktree root. Treat any exception as an incomplete diagnosis."""
    config = inspect_config()
    path = os.environ['PATH']
    home = os.environ.get('HOME')
    hook_startup = bool(home and path and shutil.which('/usr/bin/env') and shutil.which('bash'))
    try:
        if home:
            os.environ['PATH'] = path + os.pathsep + home + '/.local/bin'
        return Diagnosis(config, dict(check_components(hook_startup)))
    finally:
        os.environ['PATH'] = path


def main():
    os.chdir(ROOT)
    report = diagnose()
    config = report.config
    print(f'owner={config.owner} config={config.state} mode={config.mode}：{ADVICE[config.state]}')
    for component, status in report.components.items():
        print(f'{component}={status}')
    if not report.healthy:
        print('暂停提交；核对生效目录、执行权限、钩子内容、HOME、原始 PATH 中的 Bash、Python 3 和 Gitleaks 8.30.1，不要覆盖用户文件。')
        print('核对公共规则及例外清单；私有规则须在仓库外、本人所有、权限 0600、格式有效，禁止降级。')
    return int(not report.healthy)


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError):
        print('owner=unknown config=unreadable：诊断未完成；请核实工作树和 Git 配置，不要覆盖。')
        sys.exit(2)
