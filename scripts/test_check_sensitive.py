"""Integration checks only use throwaway repositories and generated fixtures."""
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
INSTALL = './scripts/install-security-hooks.sh'
SCAN = './scripts/check-sensitive.sh'


class SensitiveTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.repo = self.home / 'repo'
        self.repo.mkdir()
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(('GIT_', 'GITLEAKS_'))}
        self.env.update(HOME=str(self.home), XDG_CONFIG_HOME=str(self.home / 'config'),
                        GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
                        PATH=os.environ['PATH'] + ':' + str(Path.home() / '.local/bin'))
        for name in ('.gitleaks.toml', '.gitignore', SCAN, INSTALL, 'scripts/check_sensitive.py',
                     'scripts/reviewed-lines.json', '.githooks/pre-commit', '.githooks/commit-msg'):
            (self.repo / name).parent.mkdir(exist_ok=True)
            shutil.copy2(ROOT / name, self.repo / name)
        self.cmd('git', 'init', '-q', '-b', 'main')
        self.cmd('git', 'config', 'user.name', 'Fixture')
        self.cmd('git', 'config', 'user.email', 'fixture@example.com')
        self.secret = secrets.token_hex(18)
        self.fixture = self.repo / 'note.md'
        self.private = self.home / 'config/modelcheck/sensitive-patterns.json'
        self.private.parent.mkdir(parents=True)
        self.private.write_text('["' + self.secret + '"]')
        self.private.chmod(0o600)

    def cmd(self, *args, status=0, env=None):
        result = subprocess.run(args, cwd=self.repo, env=env or self.env, stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, text=True, timeout=30)
        if getattr(self, 'secret', None) and self.secret in result.stdout:
            self.fail('sensitive fixture appeared in output')
        self.assertEqual(result.returncode, status, result.stdout)
        return result.stdout.strip()

    def commit(self, msg='fixture'):
        self.cmd('git', 'add', '.')
        self.cmd('git', 'commit', '-qm', msg)
        return self.cmd('git', 'rev-parse', 'HEAD')

    def test_public_rules_and_no_raw_findings(self):
        self.fixture.write_text('\n'.join([
            'sk-' + self.secret, 'Authorization: Bearer ' + self.secret,
            'mysql://fixture:' + self.secret + '@localhost/db',
            '-----BEGIN ' + 'PRIVATE KEY-----', '/home/' + self.secret + '/data',
            'DB_PASSWORD=' + self.secret, 'MODELCHECK_REMOTE_HOST=' + self.secret]))
        output = self.cmd(SCAN, 'working', status=1)
        for rule in ('literal-api-token', 'authorization-header', 'credential-url',
                     'private-key-header', 'database-password', 'local-user-directory', 'deployment-identity'):
            self.assertIn(rule, output)

    def test_public_examples_and_ignored_personal_records(self):
        self.fixture.write_text('https://api.example.com/v1\nMODELCHECK_MC_DOMAIN=mc.example\n'
                                'MODELCHECK_REMOTE_HOST=${TEST_HOST}\nhttp://127.0.0.1:8000')
        self.cmd(SCAN, 'working')
        self.cmd('git', 'check-ignore', '.trellis/workspace/person/journal-1.md')
        self.cmd('git', 'check-ignore', '.trellis/workspace/index.md', status=1)
        self.cmd('git', 'check-ignore', 'deploy/config.example.env', status=1)

    def test_hidden_snapshot_files_and_unsafe_artifacts(self):
        tree = self.home / 'candidate'
        tree.mkdir()
        f = tree / '.hidden'
        f.write_text('sk-' + self.secret)
        self.cmd(SCAN, 'snapshot', tree, status=1)
        f.unlink()
        f.symlink_to(self.private)
        self.cmd(SCAN, 'snapshot', tree, status=2)
        f.unlink()
        f = tree / '.git'
        f.mkdir()
        self.cmd(SCAN, 'snapshot', tree, status=2)
        f.rmdir()
        (tree / 'deploy.env').touch()
        self.cmd(SCAN, 'snapshot', tree, status=1)

    def test_initial_commit_and_changed_fixture_are_checked(self):
        f = self.repo / 'browser-extension/manifest.json'
        f.parent.mkdir()
        f.write_text('sk-' + self.secret)
        head = self.commit()
        self.cmd(SCAN, 'range', '0' * 40, head, status=1)
        self.cmd(SCAN, 'working', status=1)

    def test_new_personal_journals_cannot_enter_snapshot(self):
        tree = self.home / 'release'
        workspace = tree / '.trellis/workspace'
        workspace.mkdir(parents=True)
        (workspace / 'index.md').touch()
        self.cmd(SCAN, 'snapshot', tree)
        (workspace / 'owner').mkdir()
        (workspace / 'owner/index.md').touch()
        self.cmd(SCAN, 'snapshot', tree, status=2)

    def test_index_not_working_copy_and_hooks(self):
        self.cmd(INSTALL, '--private')
        self.fixture.write_text(self.secret)
        self.cmd('git', 'add', 'note.md')
        self.fixture.write_text('clean')
        self.cmd(SCAN, 'working')
        self.cmd(SCAN, 'staged', status=1)
        self.cmd('git', 'commit', '-qm', 'safe', status=1)
        self.cmd('git', 'add', 'note.md')
        self.fixture.write_text(self.secret)
        self.cmd(SCAN, 'staged')
        self.cmd('git', 'commit', '-qm', self.secret, status=1)
        self.cmd('git', 'commit', '-qm', 'safe')
        self.cmd('git', 'worktree', 'add', '-q', '--detach', self.home / 'linked')
        self.cmd('git', '-C', self.home / 'linked', 'config', '--get', 'core.hooksPath', status=1)
        self.cmd(INSTALL, '--uninstall')
        self.cmd('git', 'config', '--get', 'core.hooksPath', status=1)

    def test_private_filename_and_invalid_settings(self):
        self.cmd(INSTALL, '--private')
        (self.repo / self.secret).touch()
        self.cmd(SCAN, 'working', status=1)
        self.private.chmod(0o644)
        self.cmd(SCAN, 'staged', status=2)
        self.private.chmod(0o600)
        self.private.write_text('invalid')
        self.cmd(SCAN, 'staged', status=2)
        self.private.unlink()
        self.cmd(SCAN, 'staged', status=2)

    def test_install_failure_rolls_back_and_protects_hooks(self):
        self.private.unlink()
        self.cmd(INSTALL, '--private', status=2)
        self.cmd('git', 'config', '--get', 'core.hooksPath', status=1)
        hook = self.repo / '.git/hooks/pre-commit'
        hook.write_text('existing')
        self.cmd(INSTALL, status=2)
        self.assertEqual(hook.read_text(), 'existing')

    def test_missing_tool_fails_closed(self):
        env = dict(self.env, PATH=str(self.home / 'empty'))
        self.cmd(shutil.which('python3'), '-I', 'scripts/check_sensitive.py', 'staged', env=env, status=2)

    def test_range_includes_root_removed_files_and_messages(self):
        base = self.commit()
        self.cmd(SCAN, 'range', '0' * 40, base)
        self.fixture.write_text('sk-' + self.secret)
        self.commit()
        self.fixture.unlink()
        head = self.commit()
        self.cmd(SCAN, 'working')
        self.cmd(SCAN, 'range', base, head, status=1)
        self.fixture.touch()
        last = self.commit('sk-' + self.secret)
        self.cmd(SCAN, 'range', head, last, status=1)
        self.cmd(SCAN, 'range', 'missing', last, status=2)


if __name__ == '__main__':
    unittest.main(verbosity=2)
