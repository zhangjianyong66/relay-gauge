#!/usr/bin/env python3
"""Regression tests for SessionStart context truncation."""

import importlib.util
import json
from pathlib import Path
import tempfile
import unittest


HOOK_PATH = Path(__file__).with_name("session-start.py")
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


if __name__ == "__main__":
    unittest.main(verbosity=2)
