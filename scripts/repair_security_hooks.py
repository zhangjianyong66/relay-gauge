"""Preview or explicitly migrate an installer-owned ModelCheck hook configuration."""
from contextlib import contextmanager, ExitStack
from dataclasses import dataclass
import hashlib
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from security_hooks import ADVICE, HOOKS, ROOT, SCANNER, diagnose, git, inspect_config, load_scanner


class Refused(Exception):
    pass


@dataclass(frozen=True)
class Plan:
    config: Path
    legacy: Path
    current: Path
    mode: str
    config_before: bytes
    legacy_settings: bytes
    config_after: bytes
    current_settings: bytes
    components: str
    worktrees: str
    digest: str


def private_paths():
    base = Path(os.environ.get('XDG_CONFIG_HOME') or Path.home() / '.config')
    paths = [base / project / 'sensitive-patterns.json' for project in ('modelcheck', 'relaygauge')]
    try:
        read = load_scanner()['read_private_settings']
        if read(paths[0]) == read(paths[1]):
            return paths
    except (ValueError, OSError, TypeError):
        pass
    raise Refused('新旧私有规则不一致或不可用，禁止降级。')


def owned(path):
    info = path.lstat()
    return (info.st_uid == os.getuid() and not info.st_mode & 0o7022 and
            (stat.S_ISDIR(info.st_mode) or stat.S_ISREG(info.st_mode) and info.st_nlink == 1))


def installer_settings(project, private):
    settings = b'[core]\n\thooksPath = .githooks\n'
    if private:
        settings += os.fsencode(f'[{project}]\n\tsensitivePatterns = {private}\n')
    return settings


def backup_home():
    home = Path.home()
    if (not home.is_absolute() or home != home.resolve() or not owned(home) or
            any(os.path.lexists(parent / '.git') or (parent / 'HEAD').is_file() and (parent / 'objects').is_dir()
                for parent in (home, *home.parents))):
        raise Refused('备份位置必须是仓库外可信的个人主目录。')
    return home


def worktree_configs():
    trees = git('worktree', 'list', '--porcelain', '-z')
    home = backup_home()
    for field in trees.split('\0'):
        if not field.startswith('worktree '):
            continue
        root = Path(field.removeprefix('worktree ')).resolve(strict=True)
        if home.is_relative_to(root):
            raise Refused('备份位置必须在所有工作树之外。')
        records = git('-C', str(root), 'config', '--show-origin', '-z', '--list')
        fields = records.split('\0')[:-1]
        yield root, zip(fields[::2], fields[1::2])


def include_target(root, origin, entry):
    key, _, value = entry.partition('\n')
    if not re.fullmatch(r'include(if\..*)?\.path', key, re.DOTALL):
        return None
    if not origin.startswith('file:'):
        raise Refused('存在无法核实的条件引用。')
    return ((root / origin[5:]).parent / Path(value).expanduser()).resolve()


def worktree_state(config, expected, forbidden):
    state = []
    for root, records in worktree_configs():
        state.append(root)
        managed = 0
        for origin, entry in records:
            if root == ROOT and origin == f'file:{expected}':
                continue
            target = include_target(root, origin, entry)
            if target not in (expected, forbidden):
                state.append((origin, entry))
                continue
            if ((root / origin[5:]).resolve() != config or
                    entry != f'includeif.gitdir:{expected.parent}.path\n{expected}'):
                raise Refused('存在其他工作树或自定义引用，不能安全迁移。')
            managed += 1
        if managed != 1:
            raise Refused('工作树条件引用缺失或重复。')
    return hashlib.sha256(repr(state).encode()).hexdigest()


def verify_worktrees(plan, switched=False):
    expected, forbidden = (plan.current, plan.legacy) if switched else (plan.legacy, plan.current)
    try:
        if worktree_state(plan.config, expected, forbidden) != plan.worktrees:
            raise Refused('工作树状态已变化，停止修复。')
    except Refused as error:
        if not switched:
            raise
        print(error)
        raise OSError from error


def fingerprint(*paths):
    digest = hashlib.sha256()
    for path in paths:
        info = path.lstat()
        digest.update(repr((path, info.st_dev, info.st_ino, info.st_mode, info.st_uid,
                            info.st_nlink, info.st_ctime_ns, info.st_mtime_ns)).encode())
        digest.update(hashlib.sha256(path.read_bytes()).digest())
    return digest.hexdigest()


def components(mode):
    private = private_paths() if mode == 'private' else []
    hooks = [ROOT / '.githooks' / name for name in HOOKS]
    return fingerprint(*hooks, ROOT / 'scripts/check-sensitive.sh', SCANNER, ROOT / '.gitleaks.toml',
                       ROOT / 'scripts/reviewed-lines.json', *private)


def preview():
    if any(name in os.environ for name in ('GIT_DIR', 'GIT_COMMON_DIR', 'GIT_WORK_TREE', 'GIT_CONFIG',
                                           'GIT_CONFIG_PARAMETERS', 'GIT_CONFIG_COUNT')):
        raise Refused('Git 环境存在临时覆盖，无法确认当前工作树的生效配置。')
    report = diagnose()
    if report.healthy:
        return None
    if report.config.state == 'active':
        raise Refused('已有项目配置但组件异常，请先诊断；不覆盖。')
    if report.config.state != 'legacy' or report.config.owner != 'legacy':
        state = report.config.state
        raise Refused(f'config={state}：{ADVICE[state]}')
    mode = report.config.mode
    expected = dict.fromkeys(('runtime', *HOOKS, 'runner', 'scanner', 'gitleaks', 'public'), 'ok')
    expected['private'] = 'legacy-inactive' if mode == 'private' else 'disabled'
    if mode not in ('public', 'private') or report.components != expected:
        raise Refused('模式、钩子、工具或规则异常，请先诊断。')
    old, new = private_paths() if mode == 'private' else (None, None)
    gitdir = Path(git('rev-parse', '--absolute-git-dir'))
    config = Path(git('rev-parse', '--git-common-dir')).resolve() / 'config'
    legacy = gitdir / 'modelcheck-security.config'
    current = gitdir / 'relaygauge-security.config'
    original = config.read_bytes()
    block = os.fsencode(f'[includeIf "gitdir:{gitdir}"]\n\tpath = {legacy}\n')
    if (not all(owned(path) for path in (gitdir, config.parent, config, legacy)) or
            gitdir.resolve() != gitdir or re.search(r'[\n\r*?\[\]\\]', str(gitdir)) or
            original.count(block) != 1 or legacy.read_bytes() != installer_settings('modelcheck', old)):
        raise Refused('无法确认安装记录归属，不覆盖自定义配置。')
    updated = original.replace(block, block.replace(os.fsencode(legacy), os.fsencode(current)))
    state = worktree_state(config, legacy, current)
    checked = components(mode)
    digest = hashlib.sha256(repr((ROOT, Path.home(), gitdir, fingerprint(config, legacy), checked, state)).encode())
    return Plan(config, legacy, current, mode, original, installer_settings('modelcheck', old), updated,
                installer_settings('relaygauge', new),
                checked, state, digest.hexdigest())


def write_new(path, data):
    with path.open('xb') as stream:
        stream.write(data)
        stream.flush()
        os.fsync(stream.fileno())
        return os.fstat(stream.fileno())


@contextmanager
def git_lock(path, label):
    lock = Path(str(path) + '.lock')
    try:
        stream = lock.open('xb')
    except FileExistsError:
        raise Refused('Git 配置锁已存在，停止修复。') from None
    with stream:
        info = os.fstat(stream.fileno())
        try:
            yield lock, info
        finally:
            try:
                if not unchanged(lock, info, b''):
                    raise OSError
                lock.unlink()
            except FileNotFoundError:
                print(f'{label}锁已丢失，请人工核对。')
                raise
            except OSError:
                print(f'解锁失败，可能有残留锁：{label}。停止提交，核实锁归属后再处理。')
                raise


def verify_locks(locks):
    try:
        for lock, info in locks:
            if not unchanged(lock, info, b''):
                raise OSError
    except OSError:
        print('配置锁已变化，停止写入，请人工核对。')
        raise


def unchanged(path, info, data, links=1):
    now = path.lstat()
    return (os.path.samestat(now, info) and now.st_mode == info.st_mode and now.st_nlink == links and
            now.st_mtime_ns == info.st_mtime_ns and path.read_bytes() == data)


def publish(path, data, permissions, replace=None):
    stream = tempfile.NamedTemporaryFile(dir=path.parent, delete=False)
    temporary = Path(stream.name)
    info = os.fstat(stream.fileno())
    linked = False
    try:
        with stream:
            stream.write(data)
            stream.flush()
            os.fchmod(stream.fileno(), permissions)
            os.fsync(stream.fileno())
            info = os.fstat(stream.fileno())
        if not unchanged(temporary, info, data):
            raise OSError
        if replace:
            if not unchanged(path, *replace):
                raise OSError
            temporary.replace(path)
        else:
            os.link(temporary, path)
            linked = True
        return info
    finally:
        if os.path.lexists(temporary) and os.path.samestat(temporary.lstat(), info):
            try:
                temporary.unlink()
            except OSError:
                print('临时文件未清理，请人工核对。')
                if linked and unchanged(path, info, data, links=2):
                    path.unlink()
                raise


def apply(plan):
    committed = False
    try:
        with ExitStack() as stack:
            targets = ((plan.config, '共享配置'), (plan.legacy, '旧配置'), (plan.current, '新配置'))
            locks = [stack.enter_context(git_lock(path, label)) for path, label in targets]
            if preview() != plan:
                raise Refused('预览已过期，请重新核对。')
            migrate(plan, locks)
            committed = True
    except OSError:
        if committed:
            print('复诊后解锁异常，保留迁移结果，未回滚；请核对现场和备份。')
        raise
    print('config=active：已迁移并通过复诊。')


def save_backup(plan):
    try:
        backup = Path(tempfile.mkdtemp(prefix='.relaygauge-hooks-', dir=backup_home()))
        files = [(backup / plan.config.name, plan.config_before), (backup / plan.legacy.name, plan.legacy_settings)]
        saved = [(path, write_new(path, data), data) for path, data in files]
        if (not owned(backup) or stat.S_IMODE(backup.lstat().st_mode) != 0o700 or
                any(stat.S_IMODE(info.st_mode) != 0o600 or not unchanged(path, info, data)
                    for path, info, data in saved)):
            raise OSError
    except OSError:
        print('备份失败，未修改配置；请检查并妥善保管可能不完整的备份。')
        raise


def rollback(plan, locks, original, legacy, created, switched, removed):
    remaining = ['旧配置', '条件引用', '新配置']
    try:
        verify_locks(locks)
        if removed:
            publish(plan.legacy, legacy[1], stat.S_IMODE(legacy[0].st_mode))
        elif not unchanged(plan.legacy, *legacy):
            raise OSError
        remaining.pop(0)
        verify_locks(locks)
        if switched:
            publish(plan.config, plan.config_before, stat.S_IMODE(original.st_mode), (switched, plan.config_after))
        elif not unchanged(plan.config, original, plan.config_before):
            raise OSError
        remaining.pop(0)
        if any(include_target(root, origin, entry) == plan.current
               for root, records in worktree_configs() for origin, entry in records):
            raise OSError
        verify_locks(locks)
        if not unchanged(plan.current, created, plan.current_settings):
            raise OSError
        plan.current.unlink()
    except (OSError, Refused, RuntimeError, ValueError, subprocess.SubprocessError):
        print('回滚未完成，未恢复：' + '、'.join(remaining) + '。保留现场，请根据备份人工核对。')
    else:
        print('修复或复诊失败，已回滚原配置。')


def migrate(plan, locks):
    original = plan.config.lstat()
    legacy = plan.legacy.lstat(), plan.legacy_settings
    save_backup(plan)
    verify_worktrees(plan)
    verify_locks(locks)
    if (components(plan.mode) != plan.components or not unchanged(plan.config, original, plan.config_before) or
            not unchanged(plan.legacy, *legacy)):
        raise Refused('预览已过期，未修改原配置。')
    try:
        created = publish(plan.current, plan.current_settings, 0o600)
    except OSError:
        print('新配置创建失败，未修改原配置，不删除已有文件。')
        raise
    switched = None
    removed = False
    try:
        verify_worktrees(plan)
        verify_locks(locks)
        switched = publish(plan.config, plan.config_after, stat.S_IMODE(original.st_mode), (original, plan.config_before))
        verify_worktrees(plan, switched=True)
        verify_locks(locks)
        if not unchanged(plan.legacy, *legacy):
            raise OSError
        plan.legacy.unlink()
        removed = True
        report = diagnose()
        verify_worktrees(plan, switched=True)
        verify_locks(locks)
        if (not report.healthy or report.config.mode != plan.mode or inspect_config() != report.config or
                components(plan.mode) != plan.components or
                not unchanged(plan.config, switched, plan.config_after) or
                not unchanged(plan.current, created, plan.current_settings)):
            raise ValueError
    except BaseException:
        rollback(plan, locks, original, legacy, created, switched, removed)
        raise


def main(args):
    os.chdir(ROOT)
    os.umask(0o077)
    if args != ['preview'] and not (len(args) == 2 and args[0] == 'apply' and re.fullmatch('[0-9a-f]{64}', args[1])):
        print('用法：repair_security_hooks.py preview | apply <预览摘要>')
        return 2
    plan = preview()
    if not plan:
        print('config=active：无需修复。')
    elif args == ['preview']:
        print(f'mode={plan.mode}：仅迁移当前工作树的旧钩子配置及其条件引用，保留备份。')
        print(f'plan={plan.digest}')
    elif args[1] == plan.digest:
        apply(plan)
    else:
        print('预览已过期，请重新核对。')
        return 1
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main(sys.argv[1:]))
    except Refused as error:
        print(error)
        sys.exit(1)
    except (OSError, ValueError, RuntimeError, KeyError, subprocess.SubprocessError):
        print('检查或修复未完成，请人工核对 Git 配置和文件权限。')
        sys.exit(2)
