#!/usr/bin/env python3
"""Offline tests for scripts/release. Run: python3 -I scripts/release_test.py

All external commands (git, docker, gh, hooks) are intercepted; nothing is
pushed, tagged or published.
"""

from __future__ import annotations

import argparse
import importlib.machinery
import importlib.util
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True  # keep scripts/ free of __pycache__

SCRIPT = Path(__file__).resolve().parent / "release"


def load_release():
    loader = importlib.machinery.SourceFileLoader("release_engine", str(SCRIPT))
    spec = importlib.util.spec_from_loader("release_engine", loader)
    module = importlib.util.module_from_spec(spec)
    loader.exec_module(module)
    return module


CONFIG = {
    "schema": 1,
    "repo": "example",
    "provider": "github",
    "github_repo": "owner/example",
    "branch": "main",
    "tag_prefix": "v",
    "version_hook": "scripts/release-version.sh",
    "prepare_hook": "scripts/release-prepare.sh",
    "build_hook": "scripts/release-build.sh",
    "docker": {"enabled": True, "image": "owner/example", "platforms": ["linux/amd64"], "latest": True},
}


class MainDockerTest(unittest.TestCase):
    def run_main(self, *, build_only: bool) -> list[list[str]]:
        rel = load_release()
        calls: list[list[str]] = []

        def fake_run(cmd, cwd=None, env=None, capture=False, check=True):
            argv = cmd if isinstance(cmd, list) else ["sh", "-c", cmd]
            calls.append(list(argv))
            stdout = ""
            if argv[:2] == ["git", "rev-parse"]:
                stdout = "0123456789abcdef0123456789abcdef01234567"
            elif argv[:2] == ["git", "show"]:
                stdout = "1700000000"
            elif argv[:3] == ["docker", "buildx", "imagetools"]:
                stdout = '{"Digest": "sha256:feed"}'
            elif argv[:1] == ["bash"] and len(argv) >= 5:
                # build hook: write one artifact into OUTDIR
                Path(argv[4], "app.tar.gz").write_bytes(b"artifact")
            return subprocess.CompletedProcess(argv, 0, stdout, "")

        args = argparse.Namespace(
            version="1.2.3", check=False, dry_run=False, build_only=build_only,
            skip_tests=True, skip_docker=False, bump=False, resume=False,
            allow_dirty=False, no_commit=False,
        )
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(rel, "ROOT", Path(tmp)), \
                 mock.patch.object(rel, "parse_args", return_value=args), \
                 mock.patch.object(rel, "load_config", return_value=CONFIG), \
                 mock.patch.object(rel, "preflight"), \
                 mock.patch.object(rel, "run_prepare"), \
                 mock.patch.object(rel, "commit_release_changes", return_value="0" * 40), \
                 mock.patch.object(rel, "run", side_effect=fake_run), \
                 mock.patch.object(rel.shutil, "which", return_value="/usr/bin/fake"), \
                 mock.patch.object(rel, "release_tag") as release_tag, \
                 mock.patch.object(rel, "publish_github") as publish_github:
                rel.main()
        if build_only:
            release_tag.assert_not_called()
            publish_github.assert_not_called()
        return calls

    @staticmethod
    def docker_calls(calls: list[list[str]]) -> list[list[str]]:
        return [c for c in calls if c[:1] == ["docker"]]

    def test_build_only_does_not_touch_docker(self):
        calls = self.run_main(build_only=True)
        self.assertEqual(self.docker_calls(calls), [], "build-only must not build or push images")
        self.assertFalse(any("--push" in c for c in calls))

    def test_full_release_still_pushes_image(self):
        calls = self.run_main(build_only=False)
        builds = [c for c in calls if c[:3] == ["docker", "buildx", "build"]]
        self.assertEqual(len(builds), 1)
        self.assertIn("--push", builds[0])
        self.assertIn("owner/example:latest", builds[0])


if __name__ == "__main__":
    unittest.main()
