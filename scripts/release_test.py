#!/usr/bin/env python3
"""Offline tests for scripts/release. Run: python3 -I scripts/release_test.py

All external commands (git, docker, gh, hooks) are intercepted; nothing is
pushed, tagged or published.
"""

from __future__ import annotations

import argparse
import importlib.machinery
import importlib.util
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True  # keep scripts/ free of __pycache__

SCRIPT = Path(__file__).resolve().parent / "release"
VERSION_SCRIPT = Path(__file__).resolve().parent / "release-version.sh"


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
    def run_main(self, *, build_only: bool) -> tuple[list[list[str]], list[str]]:
        rel = load_release()
        calls: list[list[str]] = []
        events: list[str] = []

        def fake_run(cmd, cwd=None, env=None, capture=False, check=True):
            argv = cmd if isinstance(cmd, list) else ["sh", "-c", cmd]
            calls.append(list(argv))
            stdout = ""
            if argv[:2] == ["git", "rev-parse"]:
                stdout = "0123456789abcdef0123456789abcdef01234567"
            elif argv[:2] == ["git", "show"]:
                stdout = "1700000000"
            elif argv[:2] == ["git", "describe"]:
                stdout = "v1.2.2"
            elif argv[:3] == ["docker", "buildx", "build"]:
                events.append("docker_buildx_build")
            elif argv[:3] == ["docker", "buildx", "imagetools"]:
                stdout = '{"Digest": "sha256:feed"}'
            elif argv[:1] == ["bash"] and len(argv) >= 5:
                # build hook: write one artifact into OUTDIR
                Path(argv[4], "app.tar.gz").write_bytes(b"artifact")
            return subprocess.CompletedProcess(argv, 0, stdout, "")

        def fake_release_tag(cfg, tag):
            events.append("release_tag")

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
                 mock.patch.object(rel, "release_tag", side_effect=fake_release_tag) as release_tag, \
                 mock.patch.object(rel, "publish_github") as publish_github:
                rel.main()
                notes = (Path(tmp) / "dist" / "release" / "1.2.3" / "RELEASE_NOTES.md").read_text(encoding="utf-8")
                self.assertIn("Changes since v1.2.2:", notes)
        if build_only:
            release_tag.assert_not_called()
            publish_github.assert_not_called()
        return calls, events

    @staticmethod
    def docker_calls(calls: list[list[str]]) -> list[list[str]]:
        return [c for c in calls if c[:1] == ["docker"]]

    def test_build_only_does_not_touch_docker(self):
        calls, _ = self.run_main(build_only=True)
        self.assertEqual(self.docker_calls(calls), [], "build-only must not build or push images")
        self.assertFalse(any("--push" in c for c in calls))

    def test_full_release_pushes_tag_before_docker_image(self):
        calls, events = self.run_main(build_only=False)
        builds = [c for c in calls if c[:3] == ["docker", "buildx", "build"]]
        self.assertEqual(len(builds), 1)
        self.assertIn("--push", builds[0])
        self.assertIn("owner/example:latest", builds[0])
        self.assertEqual(events, ["release_tag", "docker_buildx_build"])


class PreflightTest(unittest.TestCase):
    def make_args(self, **overrides) -> argparse.Namespace:
        base = dict(
            version="1.2.3", check=False, dry_run=False, build_only=False,
            skip_tests=False, skip_docker=False, bump=True, resume=False,
            allow_dirty=False, no_commit=False,
        )
        base.update(overrides)
        return argparse.Namespace(**base)

    def test_preflight_fails_before_bumping_when_docker_buildx_fails(self):
        rel = load_release()
        version_set_mock = mock.MagicMock()

        def fake_run(cmd, cwd=None, env=None, capture=False, check=True):
            argv = cmd if isinstance(cmd, list) else ["sh", "-c", cmd]
            if argv[:3] == ["docker", "buildx", "version"]:
                return subprocess.CompletedProcess(argv, 1, "", "buildx missing")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with mock.patch.object(rel, "need_tools"), \
             mock.patch.object(rel, "assert_hooks"), \
             mock.patch.object(rel.shutil, "which", return_value="/usr/bin/fake"), \
             mock.patch.object(rel, "run", side_effect=fake_run), \
             mock.patch.object(rel, "version_set", version_set_mock):
            with self.assertRaises(SystemExit):
                rel.preflight(CONFIG, self.make_args(), "1.2.3", "v1.2.3")
        version_set_mock.assert_not_called()

    def test_preflight_fails_before_bumping_when_gh_not_authenticated(self):
        rel = load_release()
        version_set_mock = mock.MagicMock()

        def fake_run(cmd, cwd=None, env=None, capture=False, check=True):
            argv = cmd if isinstance(cmd, list) else ["sh", "-c", cmd]
            if argv[:3] == ["gh", "auth", "status"]:
                return subprocess.CompletedProcess(argv, 1, "", "not logged in")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with mock.patch.object(rel, "need_tools"), \
             mock.patch.object(rel, "assert_hooks"), \
             mock.patch.object(rel.shutil, "which", return_value="/usr/bin/fake"), \
             mock.patch.object(rel, "run", side_effect=fake_run), \
             mock.patch.object(rel, "version_set", version_set_mock):
            with self.assertRaises(SystemExit):
                rel.preflight(CONFIG, self.make_args(skip_docker=True), "1.2.3", "v1.2.3")
        version_set_mock.assert_not_called()

    def test_preflight_skips_docker_and_gh_auth_in_build_only(self):
        rel = load_release()
        seen: list[list[str]] = []

        def fake_run(cmd, cwd=None, env=None, capture=False, check=True):
            argv = cmd if isinstance(cmd, list) else ["sh", "-c", cmd]
            seen.append(list(argv))
            return subprocess.CompletedProcess(argv, 0, "", "")

        with mock.patch.object(rel, "need_tools"), \
             mock.patch.object(rel, "assert_hooks"), \
             mock.patch.object(rel, "dirty_paths", return_value=[]), \
             mock.patch.object(rel, "version_get", return_value="1.2.3"), \
             mock.patch.object(rel, "run", side_effect=fake_run):
            rel.preflight(CONFIG, self.make_args(build_only=True), "1.2.3", "v1.2.3")
        self.assertEqual(seen, [])


class ReleaseVersionScriptTest(unittest.TestCase):
    def test_set_preserves_file_permissions(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            scripts_dir = root / "scripts"
            scripts_dir.mkdir(parents=True)
            hook = scripts_dir / "release-version.sh"
            hook.write_text(VERSION_SCRIPT.read_text(encoding="utf-8"), encoding="utf-8")
            hook.chmod(0o755)

            root_pkg = root / "package.json"
            web_dir = root / "apps" / "web"
            web_dir.mkdir(parents=True)
            web_pkg = web_dir / "package.json"
            web_lock = web_dir / "package-lock.json"

            root_pkg.write_text('{"name":"root","version":"1.0.0"}\n', encoding="utf-8")
            web_pkg.write_text('{"name":"web","version":"1.0.0"}\n', encoding="utf-8")
            web_lock.write_text('{"name":"web","version":"1.0.0","packages":{"":{"version":"1.0.0"}}}\n', encoding="utf-8")
            for path in (root_pkg, web_pkg, web_lock):
                os.chmod(path, 0o644)

            subprocess.run(["bash", str(hook), "set", "1.2.3"], check=True)
            got = subprocess.run(["bash", str(hook), "get"], check=True, capture_output=True, text=True).stdout.strip()
            self.assertEqual(got, "1.2.3")
            for path in (root_pkg, web_pkg, web_lock):
                mode = stat.S_IMODE(path.stat().st_mode)
                self.assertEqual(mode, 0o644, f"{path.name} mode changed to {oct(mode)}")


if __name__ == "__main__":
    unittest.main()
