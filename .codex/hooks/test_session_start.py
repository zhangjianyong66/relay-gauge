#!/usr/bin/env python3
"""Regression tests for SessionStart injection and context truncation."""

import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


HOOK_PATH = Path(__file__).resolve().with_name("session-start.py")
SPEC = importlib.util.spec_from_file_location("session_start_hook", HOOK_PATH)
assert SPEC is not None and SPEC.loader is not None
session_start = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(session_start)


class ContextTruncationTests(unittest.TestCase):
    def test_keeps_guidance_and_ready_tail_and_marks_truncation(self):
        source = (
            "<current-state>\n" + "synthetic state line\n" * 500
            + "</current-state>\n\n"
            + "<guidelines>\nKeep privacy rules intact.\n</guidelines>\n\n"
            + "<ready>Context loaded.</ready>"
        )

        result, truncated = session_start._truncate_context(source, max_chars=400)

        self.assertTrue(truncated)
        self.assertLessEqual(len(result), 400)
        self.assertIn("[mini-trellis context truncated;", result)
        self.assertIn("<guidelines>\nKeep privacy rules intact.\n</guidelines>", result)
        self.assertTrue(result.endswith("<ready>Context loaded.</ready>"))

    def test_short_context_is_returned_unchanged(self):
        source = "<guidelines>Keep privacy rules intact.</guidelines>"

        result, truncated = session_start._truncate_context(source, max_chars=400)

        self.assertFalse(truncated)
        self.assertEqual(result, source)

    def test_runtime_status_records_truncation_without_context_text(self):
        with tempfile.TemporaryDirectory() as directory:
            trellis_dir = Path(directory) / ".trellis"
            trellis_dir.mkdir()

            session_start._write_runtime_status(
                trellis_dir,
                "codex",
                "truncated",
                output_chars=400,
                content_hash="synthetic-hash",
                source="startup",
                truncated=True,
            )

            status = json.loads((trellis_dir / ".runtime/hooks/codex.json").read_text(encoding="utf-8"))

        self.assertEqual(status["last_status"], "truncated")
        self.assertEqual(status["last_output_chars"], 400)
        self.assertTrue(status["last_truncated"])
        self.assertNotIn("additionalContext", status)
        self.assertNotIn("context_text", status)


class SessionStartEntryTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.trellis = self.root / ".trellis"
        common = HOOK_PATH.parents[2] / ".trellis/scripts/common"
        shutil.copytree(common, self.trellis / "scripts/common", ignore=shutil.ignore_patterns("__pycache__"))
        self.agents = self.root / "AGENTS.md"
        self.agents.write_text(
            "<!-- TRELLIS:START -->\n# mini-trellis\n"
            "Use `mini-trellis mem recall` and `$mini-trellis-remember`.\n"
            "<!-- TRELLIS:END -->\nPrivate synthetic instruction.\n", encoding="utf-8",
        )
        journal = self.trellis / "workspace/synthetic/journal-1.md"
        journal.parent.mkdir(parents=True)
        journal.write_text("Private synthetic note.\n", encoding="utf-8")
        (self.root / "README.md").write_text("# Example", encoding="utf-8")
        (self.trellis / "index.md").write_text("- README.md — 合成导航\n", encoding="utf-8")

    def invoke(self, source, session_id="synthetic-session", host="CODEX"):
        # Do not inherit real project/session IDs, shell bridges or Git settings.
        result = subprocess.run(
            [sys.executable, "-B", "-X", "utf8", str(HOOK_PATH)], cwd=self.root,
            env={"PATH": os.defpath, "HOME": str(self.root), "GIT_CONFIG_NOSYSTEM": "1",
                 "GIT_CEILING_DIRECTORIES": str(self.root.parent), "TRELLIS_DEVELOPER": "synthetic",
                 f"{host}_PROJECT_DIR": str(self.root)},
            input=json.dumps({"hook_event_name": "SessionStart", "source": source, "session_id": session_id}),
            capture_output=True, encoding="utf-8", check=True, timeout=15,
        )
        self.assertEqual(result.stderr, "")
        return json.loads(result.stdout)

    def codex_context(self, source, **kwargs):
        result = self.invoke(source, **kwargs)
        self.assertEqual(set(result), {"hookSpecificOutput"})
        output = result["hookSpecificOutput"]
        self.assertEqual(output["hookEventName"], "SessionStart")
        text = output["additionalContext"]
        self.assertLessEqual(len(text), 2500)
        self.assertNotIn("Private synthetic", text)
        return text

    def status(self):
        return json.loads((self.trellis / ".runtime/hooks/codex.json").read_text(encoding="utf-8"))

    def test_codex_uses_project_guidance_and_dedupes_only_unchanged_startup(self):
        text = self.codex_context("startup")
        for expected in ("Developer: synthetic", "Git: branch", "journal-1.md", "合成导航", "AGENTS.md"):
            self.assertIn(expected, text)
        for repeated in ("mini-trellis mem recall", "$mini-trellis-remember", "Journal entries are optional"):
            self.assertNotIn(repeated, text)
        self.assertEqual(self.status()["last_status"], "ok")
        self.assertEqual(self.invoke("startup"), {})
        self.assertEqual(self.status()["last_status"], "deduped")
        self.assertEqual(self.status()["last_output_chars"], 0)
        for source in ("resume", "clear"):
            self.assertEqual(self.codex_context(source), text)

    def test_missing_or_unrelated_instructions_keep_fallback_and_other_hosts(self):
        claude = self.invoke("startup", host="CLAUDE")
        self.assertEqual(claude["additional_context"], claude["hookSpecificOutput"]["additionalContext"])
        self.assertIn("/mini-trellis:remember", claude["additional_context"])
        self.assertIn("mini-trellis mem recall", claude["additional_context"])
        self.codex_context("startup")
        self.agents.write_text("# Unrelated rules", encoding="utf-8")
        fallback = self.codex_context("startup")
        self.assertIn("mini-trellis mem recall", fallback)
        self.assertIn("$mini-trellis-remember", fallback)
        self.agents.unlink()
        self.assertEqual(self.codex_context("resume"), fallback)

    def test_compact_without_identity_still_recovers_from_history(self):
        text = self.codex_context("compact", session_id=None)
        self.assertNotIn("mem context", text)
        self.assertIn("--source history", text)
        self.assertIn("mini-trellis mem read <ref>", text)
        self.assertIn("$mini-trellis-remember", text)

    def test_codex_truncates_before_host_without_losing_compact_recovery(self):
        config = json.loads((HOOK_PATH.parents[1] / "hooks.json").read_text(encoding="utf-8"))
        limit = config["hooks"]["SessionStart"][0]["hooks"][0]["additionalContextLimit"]
        self.assertEqual(limit, 2500)
        # A long migration warning plus catalog exceeds Codex's limit, not the shared one.
        legacy = self.trellis / "spec/backend/index.md"
        legacy.parent.mkdir(parents=True)
        legacy.touch()
        packages = "".join(f"  package{i:03}:\n    path: pkg{i}\n" for i in range(110))
        (self.trellis / "config.yaml").write_text("packages:\n" + packages, encoding="utf-8")
        (self.trellis / "index.md").write_text("- README.md — " + "导航" * 550, encoding="utf-8")
        text = self.codex_context("compact")
        self.assertIn("[mini-trellis context truncated;", text)
        self.assertIn("<migration-warning>", text)
        self.assertIn("AGENTS.md", text)
        self.assertIn("mini-trellis mem context synthetic-session --platform codex", text)
        self.assertIn("--source history", text)
        self.assertIn("mini-trellis mem read <ref>", text)
        self.assertIn("$mini-trellis-remember", text)
        self.assertTrue(text.endswith("</ready>"))
        status = self.status()
        self.assertEqual(status["last_status"], "truncated")
        self.assertTrue(status["last_truncated"])
        self.assertEqual(status["last_source"], "compact")
        self.assertEqual(status["last_output_chars"], len(text))
        self.assertEqual(status["last_content_hash"], hashlib.sha256(text.encode()).hexdigest()[:24])
        self.assertNotIn("synthetic-session", json.dumps(status))
        self.assertEqual(self.codex_context("compact"), text)
        other = self.invoke("compact", host="ZCODE")["hookSpecificOutput"]["additionalContext"]
        self.assertGreater(len(other), limit)
        self.assertLessEqual(len(other), 4000)
        self.assertIn("Zcode conversation history is not read", other)


if __name__ == "__main__":
    unittest.main(verbosity=2)
