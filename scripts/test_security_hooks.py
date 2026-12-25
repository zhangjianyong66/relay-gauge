"""Exercise the hook doctor only in disposable Git repositories."""
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
DOCTOR = 'scripts/security_hooks.py'
PREFLIGHT = 'scripts/commit_preflight.py'


class HookFixture(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.home = Path(temporary.name).resolve()
        self.repo = self.home / 'test repo'
        self.repo.mkdir()
        self.env = dict(HOME=str(self.home), GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=os.devnull,
                        PATH=os.environ['PATH'] + os.pathsep + str(Path.home() / '.local/bin'))
        for name in ('.gitleaks.toml', '.githooks/pre-commit', '.githooks/commit-msg',
                     'scripts/install-security-hooks.sh', 'scripts/check-sensitive.sh',
                     'scripts/check_sensitive.py', 'scripts/reviewed-lines.json', DOCTOR, PREFLIGHT):
            (self.repo / name).parent.mkdir(exist_ok=True)
            shutil.copy2(ROOT / name, self.repo / name)
        self.git('init', '-q', '-b', 'main')
        self.git('config', 'user.name', 'Fixture')
        self.git('config', 'user.email', 'fixture@example.com')
        self.metadata = self.repo / '.git'
        self.key = f'includeIf.gitdir:{self.metadata}.path'
        self.settings = self.metadata / 'relaygauge-security.config'

    def snapshot(self):
        return {path: (path.stat().st_mtime_ns, path.stat().st_mode, path.read_bytes())
                for path in self.home.rglob('*') if path.is_file()}

    def install(self, *args):
        self.assertIsNotNone(shutil.which('gitleaks', path=self.env['PATH']))
        subprocess.run(['./scripts/install-security-hooks.sh', *args], cwd=self.repo, env=self.env,
                       check=True, capture_output=True, timeout=30)

    def git(self, *args):
        subprocess.run(['git', *args], cwd=self.repo, env=self.env, check=True, capture_output=True,
                       umask=0o077)

    def diagnose(self, *expected, status=1):
        self.check_command(DOCTOR, expected, status)

    def preflight(self, *expected, status=1, command=PREFLIGHT):
        before = self.snapshot()
        self.check_command(command, (*expected, '预检通过' if not status else '暂停提交'), status)
        self.assertTrue(before == self.snapshot(), 'preflight changed files')

    def check_command(self, command, expected, status):
        result = subprocess.run([sys.executable, '-I', command], cwd=self.repo, env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
        if str(self.home) in result.stdout or 'marker.invalid' in result.stdout:
            self.fail('diagnostic exposed a private value')
        self.assertEqual(result.returncode, status, result.stdout)
        for value in expected:
            self.assertIn(value, result.stdout)


class HookTests(HookFixture):
    def test_preflight_requires_the_original_hook_startup_environment(self):
        self.install()
        tools = self.home / 'tools'
        tools.mkdir()
        local = self.home / '.local/bin'
        local.mkdir(parents=True)
        for name in ('git', 'dirname', 'python3', 'gitleaks'):
            (tools / name).symlink_to(shutil.which(name, path=self.env['PATH']))
        (local / 'bash').symlink_to(shutil.which('bash'))
        self.env['PATH'] = str(tools)
        for missing in ('bash', 'HOME'):
            with self.subTest(missing=missing):
                if missing == 'HOME':
                    (tools / 'bash').symlink_to(shutil.which('bash'))
                    del self.env['HOME']
                hook = subprocess.run(['.githooks/pre-commit'], cwd=self.repo, env=self.env,
                                      capture_output=True, timeout=30)
                self.assertNotEqual(hook.returncode, 0)
                self.preflight('runtime=missing')

    def test_preflight_rechecks_both_hooks_without_running_them(self):
        self.install()
        self.preflight('pre-commit=ok', 'commit-msg=ok', status=0)
        (self.repo / '.githooks/pre-commit').chmod(0o644)
        message = self.repo / '.githooks/commit-msg'
        message.write_text('#!/bin/sh\ntouch ran\n')
        self.preflight('pre-commit=not-executable', 'commit-msg=unexpected', 'docs/deployment.md')
        message.unlink()
        self.preflight('commit-msg=missing')

    def test_checkout_without_installation(self):
        self.diagnose('owner=none', 'config=not-installed', '安装')

    def test_preflight_reports_incomplete_diagnosis_without_raw_errors(self):
        self.metadata.rename(self.home / 'marker.invalid')
        self.preflight('诊断未完成', 'docs/deployment.md', status=2)
        (self.repo / DOCTOR).unlink()
        self.preflight('诊断未完成', 'docs/deployment.md', status=2)

    def test_preflight_refuses_redirected_git_metadata(self):
        self.install()
        other = self.home / 'marker.invalid'
        other.mkdir()
        shutil.copytree(self.repo / 'scripts', other / 'scripts')
        shutil.copytree(self.repo / '.githooks', other / '.githooks')
        shutil.copy2(self.repo / '.gitleaks.toml', other)
        self.repo = other
        self.env.update(GIT_DIR=str(self.metadata), GIT_WORK_TREE=str(other))
        self.preflight('工作树', status=2)

    def test_no_healthy_result_without_hook_interpreters(self):
        self.install()
        tools = self.home / 'tools'
        tools.mkdir()
        for tool in ('git', 'gitleaks'):
            (tools / tool).symlink_to(shutil.which(tool, path=self.env['PATH']))
        self.env['PATH'] = str(tools)
        self.diagnose('runtime=missing')

    def test_shared_or_writable_settings_are_not_owned(self):
        self.install()
        self.settings.chmod(0o666)
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.chmod(0o600)
        os.link(self.settings, self.home / 'other')
        self.diagnose('owner=unknown', 'config=unverified')

    def test_matching_condition_does_not_make_a_foreign_target_managed(self):
        external = self.home / 'marker.invalid/modelcheck-security.config'
        self.git('config', self.key, str(external))
        self.diagnose('owner=unknown', 'config=legacy-broken-reference', 'mode=unknown')
        external.parent.mkdir()
        self.git('config', '--file', external, 'core.hooksPath', 'custom')
        self.diagnose('owner=custom', 'config=custom')
        self.git('config', '--file', external, 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=unverified')

    def test_private_installation_fails_closed_and_is_read_only(self):
        private = self.home / '.config/relaygauge/sensitive-patterns.json'
        private.parent.mkdir(parents=True)
        private.write_text('["marker.invalid"]')
        private.chmod(0o600)
        self.install('--private')

        before = self.snapshot()
        self.diagnose('mode=private', 'private=ok', status=0)
        self.assertTrue(before == self.snapshot(), 'doctor changed files')
        self.preflight('mode=private', 'private=ok', status=0)
        private.chmod(0o644)
        self.diagnose('private=invalid')
        self.preflight('mode=private', 'private=invalid', '禁止降级')
        private.chmod(0o600)
        private.write_text('marker.invalid')
        self.diagnose('private=invalid')
        self.preflight('mode=private', 'private=invalid', '禁止降级')
        private.unlink()
        before = self.snapshot()
        self.diagnose('private=missing', '禁止降级')
        self.assertTrue(before == self.snapshot(), 'doctor changed files')
        self.preflight('mode=private', 'private=missing', '禁止降级')

    def test_token_probe_alone_cannot_certify_partial_public_rules(self):
        self.install()
        rules = self.repo / '.gitleaks.toml'
        original = rules.read_text()
        for incomplete in (original.rsplit('[[rules]]', 1)[0], original.replace('useDefault = true', 'useDefault = false')):
            with self.subTest(defaults='useDefault = true' in incomplete):
                rules.write_text(incomplete)
                self.diagnose('public=invalid')

    def test_public_rules_must_detect_a_synthetic_violation(self):
        self.install()
        self.diagnose('gitleaks=ok', 'public=ok', status=0)
        rules = self.repo / '.gitleaks.toml'
        original = rules.read_bytes()
        rules.write_text('[extend]\nuseDefault = true\n')
        self.diagnose('public=invalid')
        rules.write_text('[marker.invalid')
        self.diagnose('public=invalid')
        self.preflight('public=invalid')
        rules.unlink()
        self.diagnose('public=missing')
        self.preflight('public=missing')
        rules.write_bytes(original)
        (self.repo / 'scripts/reviewed-lines.json').write_text('{"a": []}')
        self.diagnose('public=invalid')

    def test_missing_or_wrong_tool_is_not_installed_or_replaced(self):
        self.install()
        tools = self.home / 'bin'
        tools.mkdir()
        for tool in ('git', 'bash', 'python3', 'dirname'):
            (tools / tool).symlink_to(shutil.which(tool))
        self.env['PATH'] = str(tools)
        self.diagnose('gitleaks=missing', '8.30.1')
        self.preflight('gitleaks=missing', '8.30.1')
        tool = tools / 'gitleaks'
        stub = '#!/bin/sh\necho marker.invalid\n'
        tool.write_text(stub)
        tool.chmod(0o755)
        self.diagnose('gitleaks=wrong-version')
        self.preflight('gitleaks=wrong-version')
        self.assertEqual(tool.read_text(), stub)

    def test_broken_or_replaced_scanner_is_not_executed(self):
        self.install()
        wrapper = self.repo / 'scripts/check-sensitive.sh'
        wrapper.chmod(0o644)
        self.diagnose('runner=not-executable')
        wrapper.chmod(0o755)
        scanner = self.repo / 'scripts/check_sensitive.py'
        scanner.write_text('open("ran", "w").close()\n')
        self.diagnose('scanner=unexpected')
        self.assertFalse((self.repo / 'ran').exists())

    def test_each_effective_hook_must_run_the_correct_scan(self):
        self.install()
        pre = self.repo / '.githooks/pre-commit'
        message = self.repo / '.githooks/commit-msg'
        self.diagnose('pre-commit=ok', 'commit-msg=ok', status=0)
        pre.chmod(0o644)
        original = message.read_bytes()
        message.unlink()
        self.diagnose('pre-commit=not-executable', 'commit-msg=missing')
        pre.chmod(0o755)
        message.write_bytes(b'#!/bin/sh\ntouch ran\nexit 0\n' + original)
        message.chmod(0o755)
        self.diagnose('commit-msg=unexpected')
        self.assertFalse((self.repo / 'ran').exists())
        message.write_bytes(original)
        pre.write_bytes(original)
        self.diagnose('pre-commit=unexpected', 'commit-msg=ok')
        pre.unlink()
        pre.symlink_to(message)
        self.diagnose('pre-commit=unsafe')

    def test_old_private_key_is_not_a_public_installation(self):
        self.install()
        self.git('config', 'modelcheck.sensitivePatterns', str(self.home / 'marker.invalid'))
        self.diagnose('owner=unknown', 'config=legacy-key', 'mode=unknown')
        self.settings.write_text('[marker.invalid\n')
        self.diagnose('owner=unknown', 'config=unreadable', status=2)

    def test_reject_ambiguous_ownership_even_with_correct_effective_path(self):
        self.install()
        original = self.settings.read_bytes()
        self.git('config', '--file', self.settings, 'user.name', 'marker.invalid')
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.write_bytes(original)
        moved = self.home / 'marker.invalid'
        self.settings.rename(moved)
        self.settings.symlink_to(moved)
        self.diagnose('owner=unknown', 'config=unverified')
        self.settings.unlink()
        moved.rename(self.settings)
        self.git('config', '--unset', self.key)
        self.env['GIT_CONFIG_GLOBAL'] = str(self.home / 'global')
        self.git('config', '--global', self.key, str(self.settings))
        self.diagnose('owner=unknown', 'config=unverified')

    def test_custom_default_hooks_and_effective_override_are_preserved(self):
        custom = self.metadata / 'hooks/pre-commit'
        custom.write_text('#!/bin/sh\ntouch ran\n')
        custom.chmod(0o755)
        self.diagnose('owner=custom', 'config=custom', '不要覆盖')
        custom.unlink()
        self.git('config', 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=unverified')
        self.git('config', '--unset', 'core.hooksPath')
        self.install()
        self.env.update(GIT_CONFIG_COUNT='1', GIT_CONFIG_KEY_0='core.hooksPath',
                        GIT_CONFIG_VALUE_0=str(self.home / 'marker.invalid'))
        self.diagnose('owner=custom', 'config=overridden')
        self.preflight('config=overridden')
        self.assertFalse((self.repo / 'ran').exists())

    def test_pre_rename_installation_and_lost_legacy_mode(self):
        legacy = self.metadata / 'modelcheck-security.config'
        self.git('config', '--file', legacy, 'core.hooksPath', '.githooks')
        self.git('config', self.key, str(legacy))
        self.diagnose('owner=legacy', 'config=legacy', 'mode=public')
        self.git('config', '--file', legacy, 'modelcheck.sensitivePatterns',
                 str(self.home / '.config/modelcheck/sensitive-patterns.json'))
        self.diagnose('owner=legacy', 'mode=private', '旧')
        legacy.unlink()
        self.diagnose('owner=unknown', 'config=legacy-missing-file', 'mode=unknown')

    def test_missing_registration_and_dangling_reference_are_not_fresh_checkouts(self):
        self.git('config', '--file', self.settings, 'core.hooksPath', '.githooks')
        self.diagnose('owner=unknown', 'config=missing-reference')
        self.git('config', self.key, str(self.settings))
        self.settings.write_text('')
        self.diagnose('owner=unknown', 'config=missing-hookspath')
        self.settings.unlink()
        self.diagnose('owner=unknown', 'config=missing-file', 'mode=unknown')
        self.preflight('config=missing-file')
        self.git('config', self.key, str(self.home / 'marker.invalid/relaygauge-security.config'))
        self.diagnose('owner=unknown', 'config=broken-reference')

    def test_actual_installation_is_worktree_specific(self):
        self.git('add', '.')
        self.git('commit', '-qm', 'fixture')
        self.git('worktree', 'add', '-q', '--detach', self.home / 'linked')
        primary = self.repo
        self.install()
        self.diagnose('owner=managed', 'config=active', 'mode=public', status=0)
        self.repo = self.home / 'linked'
        self.diagnose('owner=none', 'config=not-installed')
        self.preflight('config=not-installed')
        self.preflight('工作树', status=2, command=primary / PREFLIGHT)
        self.install()
        self.diagnose('owner=managed', 'config=active', status=0)
        self.preflight('mode=public', status=0)
        self.repo = Path(shutil.copytree(self.repo, self.home / 'copied'))
        self.preflight('工作树', status=2)
        self.repo = primary
        self.diagnose('owner=managed', 'config=active', status=0)


if __name__ == '__main__':
    unittest.main(verbosity=2)
