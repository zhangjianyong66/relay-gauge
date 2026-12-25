"""Exercise repair and real commits only in disposable Git repositories."""
from pathlib import Path
import os
import re
import shutil
import subprocess
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_security_hooks import HookFixture, ROOT

REPAIR = 'scripts/repair_security_hooks.py'


class RepairTests(HookFixture):
    def setUp(self):
        super().setUp()
        shutil.copy2(ROOT / REPAIR, self.repo / REPAIR)
        self.shared = self.metadata / 'config'
        self.legacy = self.metadata / 'modelcheck-security.config'
        self.git('config', '--file', self.legacy, 'core.hooksPath', '.githooks')
        self.git('config', self.key, str(self.legacy))

    def repair(self, *args, status=0, fault=None):
        command = [sys.executable, '-I', REPAIR]
        if fault:
            boundary = ('import sys, runpy, os\nfrom pathlib import Path\n'
                        'sys.argv = sys.argv[1:]\n' + fault + '\nsys.addaudithook(inject)\n'
                        'runpy.run_path(sys.argv[0], run_name="__main__")')
            command = [sys.executable, '-I', '-c', boundary, REPAIR]
        result = subprocess.run([*command, *args], cwd=self.repo, env=self.env,
                                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
        if str(self.home) in result.stdout or 'marker.invalid' in result.stdout:
            self.fail('repair exposed a private value')
        self.assertEqual(result.returncode, status, result.stdout)
        return result.stdout

    def preview(self, mode='public'):
        output = self.repair('preview')
        self.assertIn('mode=' + mode, output)
        match = re.search(r'plan=([0-9a-f]{64})\b', output)
        self.assertIsNotNone(match, output)
        return match[1]

    def refused(self, reason):
        before = self.snapshot()
        output = self.repair('preview', status=1)
        self.assertIn(reason, output)
        self.assertNotIn('plan=', output)
        self.repair('apply', '0' * 64, status=1)
        self.assertTrue(before == self.snapshot())

    def test_lost_mode_and_untrusted_references_never_default_to_public(self):
        self.legacy.unlink()
        self.refused('legacy-missing-file')
        self.git('config', self.key, str(self.home / self.legacy.name))
        self.refused('legacy-broken-reference')
        self.git('config', self.key, str(self.settings))
        self.refused('missing-file')
        self.git('config', 'core.hooksPath', 'marker.invalid')
        self.refused('missing-file')

    def private(self):
        rules = []
        for project in ('modelcheck', 'relaygauge'):
            path = self.home / '.config' / project / 'sensitive-patterns.json'
            path.parent.mkdir(parents=True)
            path.write_text('["marker.invalid"]')
            path.chmod(0o600)
            rules.append(path)
        self.git('config', '--file', self.legacy, 'modelcheck.sensitivePatterns', str(rules[0]))
        return rules

    def test_private_migration_preserves_rules_and_both_hooks_enforce_real_commits(self):
        self.private()
        self.preflight('config=legacy', 'mode=private')
        self.repair('apply', self.preview('private'))
        self.diagnose('mode=private', 'private=ok', status=0)
        self.preflight('mode=private', 'private=ok', status=0)
        sample = self.repo / 'example.txt'
        for violation, rule in [('MARKER.invalid', 'private-1'), ('sk-' + 'x' * 24, 'literal-api-token')]:
            for content, message in [(violation, 'safe'), ('safe', violation)]:
                sample.write_text(content)
                self.git('add', sample)
                result = subprocess.run(['git', 'commit', '-m', message], cwd=self.repo, env=self.env,
                                        text=True, capture_output=True, timeout=30)
                self.assertNotEqual(result.returncode, 0)
                self.assertTrue(f'[{rule}]' in result.stderr)
        self.git('commit', '-qm', 'safe')

    def test_private_migration_requires_both_safe_identical_rule_files(self):
        old, new = self.private()
        new.write_text('["Marker.invalid"]')
        self.refused('私有规则')
        new.write_text('[ "marker.invalid" ]\n')
        self.preview('private')
        new.write_text('["different"]')
        self.refused('私有规则')
        new.write_bytes(old.read_bytes())
        old.chmod(0o644)
        self.refused('私有规则')
        old.chmod(0o600)
        new.unlink()
        self.refused('私有规则')

    def test_custom_settings_and_ambiguous_installer_records_are_preserved(self):
        original = self.legacy.read_bytes()
        self.legacy.write_bytes(original + b'# marker.invalid\n')
        self.refused('归属')
        self.legacy.write_bytes(original)
        self.git('config', 'core.hooksPath', 'marker.invalid')
        self.refused('unverified')
        self.git('config', '--unset', 'core.hooksPath')
        self.settings.symlink_to(self.home / 'marker.invalid')
        self.refused('unverified')
        self.settings.unlink()
        self.shared.chmod(0o666)
        self.refused('归属')

    def test_git_environment_overrides_cannot_redirect_repair(self):
        self.env.update(GIT_DIR=str(self.metadata), GIT_WORK_TREE=str(self.repo))
        self.refused('环境')

    def test_preview_expiry_is_refused_without_writing(self):
        plan = self.preview()
        (self.repo / '.githooks/pre-commit').chmod(0o644)
        before = self.snapshot()
        self.repair('apply', plan, status=1)
        self.assertTrue(before == self.snapshot())

    def test_valid_rule_edits_and_config_replacement_expire_preview(self):
        rules = self.private()
        for paths in (rules, [self.repo / '.gitleaks.toml'], [self.shared]):
            plan = self.preview('private')
            for path in paths:
                path.write_bytes(path.read_bytes() + b'\n')
            before = self.snapshot()
            self.assertIn('过期', self.repair('apply', plan, status=1))
            self.assertTrue(before == self.snapshot())

    def fail_after_switch(self, action=':'):
        self.env['REAL_TOOL'] = shutil.which('gitleaks', path=self.env['PATH'])
        self.env['PATH'] = str(self.home) + os.pathsep + self.env['PATH']
        tool = self.home / 'gitleaks'
        tool.write_text('#!/bin/sh\nif test -f .git/relaygauge-security.config; then\n'
                        f'{action}\nexit 1\nfi\nexec "$REAL_TOOL" "$@"\n')
        tool.chmod(0o700)

    def test_failed_post_repair_diagnosis_restores_everything(self):
        self.fail_after_switch()
        self.shared.chmod(0o644)
        plan = self.preview()
        original = self.shared.read_bytes(), self.legacy.read_bytes()
        result = self.repair('apply', plan, status=2)
        self.assertIn('已回滚', result)
        self.assertTrue(original == (self.shared.read_bytes(), self.legacy.read_bytes()))
        self.assertEqual(self.shared.stat().st_mode & 0o777, 0o644)
        self.assertFalse(self.settings.exists())
        self.diagnose('config=legacy')

    def test_busy_git_locks_cannot_be_removed_or_steal_a_write(self):
        plan = self.preview()
        for path in (self.shared, self.legacy, self.settings):
            lock = Path(str(path) + '.lock')
            lock.write_text('marker.invalid')
            before = self.snapshot()
            self.assertIn('锁', self.repair('apply', plan, status=1))
            self.assertTrue(before == self.snapshot())
            lock.unlink()

    def test_unlock_failure_after_commit_reports_retained_migration_without_success(self):
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'os.remove' and Path(args[0]).name == 'config.lock':
        raise OSError('marker.invalid')
''')
        self.assertNotIn('config=active', result)
        self.assertIn('残留锁：共享配置', result)
        self.assertIn('保留迁移结果，未回滚', result)
        self.assertTrue((self.metadata / 'config.lock').is_file())
        self.assertFalse(self.legacy.exists())
        self.assertTrue(self.settings.exists())
        self.diagnose('config=active', status=0)

    def test_unlock_failure_does_not_hide_rollback(self):
        self.fail_after_switch()
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'os.remove' and Path(args[0]).name.endswith('security.config.lock'):
        raise OSError('marker.invalid')
''')
        self.assertIn('已回滚原配置', result)
        self.assertIn('残留锁：新配置', result)
        self.assertIn('残留锁：旧配置', result)
        self.assertFalse((self.metadata / 'config.lock').exists())
        self.assertTrue(self.legacy.exists())
        self.assertFalse(self.settings.exists())

    def test_lost_lock_during_backup_preserves_foreign_lock_and_never_switches(self):
        before = self.snapshot()
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'open' and '.relaygauge-hooks-' in str(args[0]) and str(args[0]).endswith('/config'):
        lock = Path('.git/config.lock')
        lock.unlink()
        lock.write_text('marker.invalid')
''')
        self.assertIn('锁', result)
        self.assertTrue((self.metadata / 'config.lock').read_text() == 'marker.invalid')
        self.assertFalse(self.settings.exists())
        after = self.snapshot()
        self.assertTrue(all(after.get(path) == value for path, value in before.items()))

    def test_rechecks_preview_inside_locks_and_before_switch(self):
        for trigger in ('config.lock', 'backup'):
            with self.subTest(trigger=trigger):
                plan = self.preview()
                before = self.snapshot()
                self.env['TRIGGER'] = trigger
                self.repair('apply', plan, status=1, fault='''
def inject(event, args):
    if event != 'open' or not isinstance(args[0], str):
        return
    trigger = os.getenv('TRIGGER')
    if (trigger == 'config.lock' and args[0].endswith('/config.lock') and args[2] & os.O_CREAT or
            trigger == 'backup' and '.relaygauge-hooks-' in args[0] and args[0].endswith('/config')):
        with open('.gitleaks.toml', 'a') as rules:
            rules.write('\\n')
''')
                after = self.snapshot()
                self.assertFalse(self.settings.exists())
                for path in (self.shared, self.legacy):
                    self.assertTrue(after[path] == before[path])

    def test_backup_failure_must_not_touch_original_files(self):
        plan = self.preview()
        before = self.snapshot()
        result = self.repair('apply', plan, status=2, fault='''
def inject(event, args):
    if event == 'open' and '.relaygauge-hooks-' in str(args[0]) and str(args[0]).endswith('/config'):
        raise OSError('marker.invalid')
''')
        self.assertIn('备份', result)
        self.assertTrue(before == self.snapshot())

    def test_changed_backup_cannot_authorize_switch(self):
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'open' and '.relaygauge-hooks-' in str(args[0]) and str(args[0]).endswith('.config'):
        Path(args[0]).with_name('config').chmod(0o644)
''')
        self.assertIn('备份', result)
        self.assertFalse(self.settings.exists())
        self.diagnose('config=legacy')

    def test_no_backup_inside_any_repository_or_untrusted_home(self):
        other = self.home / 'other'
        self.git('init', '-q', other)
        self.env['HOME'] = str(other)
        self.refused('备份')
        self.env['HOME'] = str(self.repo)
        self.refused('备份')
        self.env['HOME'] = str(self.home)
        self.home.chmod(0o777)
        self.refused('备份')

    def test_target_created_during_backup_is_never_deleted(self):
        before = self.snapshot()
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'open' and '.relaygauge-hooks-' in str(args[0]) and str(args[0]).endswith('/config'):
        Path('.git/relaygauge-security.config').write_text('marker.invalid')
''')
        self.assertIn('未修改', result)
        self.assertTrue(self.settings.read_text() == 'marker.invalid')
        after = self.snapshot()
        self.assertTrue(all(after.get(path) == value for path, value in before.items()))

    def test_failure_cleaning_temporary_file_after_publish_cannot_leave_new_settings(self):
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'os.remove' and Path('.git/relaygauge-security.config').is_file() and Path(args[0]).name.startswith('tmp'):
        raise OSError('marker.invalid')
''')
        self.assertFalse(self.settings.exists())
        self.assertIn('临时', result)
        self.diagnose('config=legacy')

    def test_switch_failure_rolls_back_only_new_settings(self):
        before = self.snapshot()
        result = self.repair('apply', self.preview(), status=2, fault='''
def inject(event, args):
    if event == 'os.rename' and str(args[1]).endswith('/config'):
        raise OSError('marker.invalid')
''')
        self.assertIn('已回滚', result)
        self.assertFalse(self.settings.exists())
        after = self.snapshot()
        self.assertTrue(all(after.get(path) == value for path, value in before.items()))

    def test_concurrent_change_after_switch_is_not_reverted(self):
        self.fail_after_switch('echo "# marker.invalid" >> .git/config')
        result = self.repair('apply', self.preview(), status=2)
        self.assertIn('未恢复', result)
        self.assertIn('条件引用', result)
        self.assertTrue(b'marker.invalid' in self.shared.read_bytes())
        self.assertTrue(self.settings.is_file())

    def test_concurrent_recreation_of_old_file_is_not_overwritten_or_reported_healthy(self):
        self.fail_after_switch('echo "# marker.invalid" > .git/modelcheck-security.config; exec "$REAL_TOOL" "$@"')
        result = self.repair('apply', self.preview(), status=2)
        self.assertIn('未恢复：旧配置', result)
        self.assertTrue(b'marker.invalid' in self.legacy.read_bytes())
        self.assertTrue(self.settings.is_file())

    def test_rollback_leaves_third_party_target_intact_but_restores_reference(self):
        self.fail_after_switch('echo "# marker.invalid" > .git/relaygauge-security.config')
        original = self.shared.read_bytes()
        result = self.repair('apply', self.preview(), status=2)
        self.assertIn('未恢复：新配置', result)
        self.assertTrue(self.shared.read_bytes() == original)
        self.assertTrue(b'marker.invalid' in self.settings.read_bytes())

    def linked(self):
        self.git('add', '.')
        self.git('commit', '-qm', 'fixture')
        linked = self.home / 'linked'
        self.git('worktree', 'add', '-q', '--detach', linked)
        gitdir = Path((linked / '.git').read_text().removeprefix('gitdir: ').strip())
        return linked, f'includeIf.gitdir:{gitdir}.path'

    def other_config(self):
        linked, _ = self.linked()
        self.git('config', 'extensions.worktreeConfig', 'true')
        gitdir = Path((linked / '.git').read_text().removeprefix('gitdir: ').strip())
        self.env['OTHER_CONFIG'] = str(gitdir / 'config.worktree')

    def test_other_tree_can_acquire_a_legacy_reference_during_backup(self):
        self.other_config()
        original = self.shared.read_bytes(), self.legacy.read_bytes()
        result = self.repair('apply', self.preview(), status=1, fault='''
def inject(event, args):
    if event == 'open' and '.relaygauge-hooks-' in str(args[0]) and str(args[0]).endswith('/config'):
        legacy = Path('.git/modelcheck-security.config').resolve()
        Path(os.environ['OTHER_CONFIG']).write_text(f'[include]\\npath = {legacy}\\n')
''')
        self.assertIn('其他工作树', result)
        self.assertTrue(original == (self.shared.read_bytes(), self.legacy.read_bytes()))
        self.assertFalse(self.settings.exists())

    def test_postcheck_restores_legacy_reference_needed_by_other_worktree(self):
        self.other_config()
        self.fail_after_switch('git config --file "$OTHER_CONFIG" include.path "$PWD/.git/modelcheck-security.config"; '
                               'exec "$REAL_TOOL" "$@"')
        original = self.shared.read_bytes(), self.legacy.read_bytes()
        result = self.repair('apply', self.preview(), status=2)
        self.assertIn('已回滚', result)
        self.assertTrue(original == (self.shared.read_bytes(), self.legacy.read_bytes()))
        self.assertFalse(self.settings.exists())
        self.assertTrue(Path(self.env['OTHER_CONFIG']).is_file())

    def test_postcheck_keeps_new_file_if_another_tree_now_needs_it(self):
        self.other_config()
        self.fail_after_switch('git config --file "$OTHER_CONFIG" include.path "$PWD/.git/relaygauge-security.config"')
        original = self.shared.read_bytes(), self.legacy.read_bytes()
        result = self.repair('apply', self.preview(), status=2)
        self.assertIn('未恢复：新配置', result)
        self.assertTrue(original == (self.shared.read_bytes(), self.legacy.read_bytes()))
        self.assertTrue(self.settings.is_file())

    def test_other_worktree_including_old_or_future_settings_blocks_repair(self):
        _, key = self.linked()
        for path in (self.legacy, self.settings):
            self.git('config', key, str(path))
            self.refused('其他工作树')

    def test_linked_migration_preserves_primary_and_global_config(self):
        linked, key = self.linked()
        global_config = self.home / 'global'
        self.env['GIT_CONFIG_GLOBAL'] = str(global_config)
        self.git('config', '--global', 'user.name', 'marker.invalid')
        before = global_config.read_bytes(), self.legacy.read_bytes()
        primary = self.repo
        self.repo = linked
        metadata = Path((linked / '.git').read_text().removeprefix('gitdir: ').strip())
        legacy = metadata / self.legacy.name
        self.git('config', '--file', legacy, 'core.hooksPath', '.githooks')
        self.git('config', key, str(legacy))
        self.diagnose('config=legacy')
        self.repair('apply', self.preview())
        self.diagnose('config=active', status=0)
        self.repo = primary
        self.assertTrue(before == (global_config.read_bytes(), self.legacy.read_bytes()))
        self.diagnose('config=legacy')

    def test_preview_is_read_only_and_requires_separate_confirmation(self):
        before = self.snapshot()
        self.preview()
        self.repair('apply', status=2)
        self.assertTrue(before == self.snapshot())

    def test_migrate_only_local_reference_with_private_backup_and_no_repeat_writes(self):
        original = self.shared.read_bytes(), self.legacy.read_bytes()
        plan = self.preview()
        self.assertIn('active', self.repair('apply', plan))
        self.diagnose('mode=public', 'config=active', status=0)
        self.assertFalse(self.legacy.exists())
        backup, = self.home.glob('.relaygauge-hooks-*')
        self.assertEqual(backup.stat().st_mode & 0o777, 0o700)
        for path, content in zip((self.shared, self.legacy), original):
            saved = backup / path.name
            self.assertEqual(saved.stat().st_mode & 0o777, 0o600)
            self.assertTrue(saved.read_bytes() == content)
        before = self.snapshot()
        self.assertIn('无需', self.repair('apply', plan))
        self.assertIn('无需', self.repair('preview'))
        self.assertTrue(before == self.snapshot())


if __name__ == '__main__':
    unittest.main(verbosity=2)
