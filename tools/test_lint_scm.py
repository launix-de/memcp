# Copyright (C) 2026 Carl-Philip Hänsch
# SPDX-License-Identifier: GPL-3.0-or-later
"""Check file selection through the same command line used by contributors."""

from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class SchemeLintPathTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.path = self.root / "one file.scm"
        self.original = "(begin\n  true\n)\n"
        self.path.write_text(self.original, encoding="utf-8")

    def lint(self, target, *options):
        return subprocess.run(
            [sys.executable, str(Path(__file__).with_name("lint_scm.py")), "--path", str(target), *options],
            capture_output=True, text=True, timeout=5,
        )

    def test_explicit_check_and_rewrite_touch_only_selected_file(self):
        other = self.root / "other.scm"
        other.write_text(self.original, encoding="utf-8")
        check = self.lint(self.path, "--check")
        self.assertEqual(check.returncode, 1, check)
        self.assertIn(str(self.path), check.stdout)
        self.assertEqual(self.path.read_text(encoding="utf-8"), self.original)
        self.assertEqual(self.lint(self.path).returncode, 0)
        self.assertEqual(self.path.read_text(encoding="utf-8"), "(begin\n\ttrue\n)\n")
        self.assertEqual(self.lint(self.path, "--check").returncode, 0)
        self.assertEqual(other.read_text(encoding="utf-8"), self.original)
        self.assertEqual(self.lint(self.root, "--check").returncode, 1)

    def test_clean_indentation_does_not_hide_unclosed_form(self):
        self.path.write_text("(begin\n", encoding="utf-8")
        check = self.lint(self.path, "--check")
        self.assertEqual(check.returncode, 1, check)
        self.assertIn("unmatched parentheses", check.stdout)

    def test_unrelated_file_cannot_be_reformatted(self):
        other = self.root / "notes.txt"
        other.write_text(self.original, encoding="utf-8")
        self.assertEqual(self.lint(other).returncode, 2)
        self.assertEqual(other.read_text(encoding="utf-8"), self.original)


if __name__ == "__main__":
    unittest.main()
