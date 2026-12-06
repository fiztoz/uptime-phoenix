#!/usr/bin/env python3
"""Offline release packaging contracts; use real Helm, never fetch or run binaries."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
CHART = Path("charts/uptime-phoenix")
PACK = "scripts/release/prepare-chart-package.sh"
PINS = "scripts/release/installer-pins.py"
APP, CHART_PATCH = "9.0.0", "9.0.1"
FILES = {"phoenix-probe-admin": b"sample helper", "uptime-phoenix-probe": b"sample runtime"}


class InstallerPinTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        shutil.copytree(ROOT / CHART, self.root / CHART)
        scripts = self.root / "scripts/release"
        scripts.mkdir(parents=True)
        for script in (PINS, PACK, "scripts/release/dry-run.sh", "scripts/release/chart-app-version.py"):
            shutil.copy(ROOT / script, scripts)
        chart_yaml = self.root / CHART / "Chart.yaml"
        text = re.sub(r"^version: .*", f"version: {CHART_PATCH}", chart_yaml.read_text(), flags=re.M)
        chart_yaml.write_text(re.sub(r"^appVersion: .*", f'appVersion: "{APP}"', text, flags=re.M))
        self.env = {**os.environ, "PATH": str(self.root) + os.pathsep + os.environ["PATH"],
                    "OUT_DIR": str(self.root / "out"), "USE_PUBLISHED_INSTALLER": "0", "INSTALLER_ASSETS": ""}
        for name, data in FILES.items():
            (self.root / f"{name}_{APP}_linux_amd64").write_bytes(data)
        self.built = self.cmd("python3", PINS, "manifest", APP, ".").stdout.strip()
        # Only this exact version may be read, never latest, and never any mutation.
        gh = self.root / "gh"
        gh.write_text('#!/bin/sh\nset -eu\ntest "$1/$2/$3/$4/$5" = "release/view/v9.0.0/--repo/fiztoz/uptime-phoenix"\nexec cat published.json\n')
        gh.chmod(0o700)

    def cmd(self, *args, check=True):
        return subprocess.run(args, cwd=self.root, env=self.env, text=True, capture_output=True,
                              check=check, timeout=30)

    def pack(self, tag, version, **env):
        self.env.update(TAG_NAME=tag, VERSION=version, **env)
        return self.cmd("bash", PACK, check=False)

    def assert_profile(self, version, digests, sizes):
        archive = self.root / "out/charts" / f"uptime-phoenix-{version}.tgz"
        metadata = self.cmd("helm", "show", "chart", str(archive)).stdout
        self.assertIn(f"appVersion: {APP}\n", metadata)
        self.assertIn(f"version: {version}\n", metadata)
        render = self.cmd("helm", "template", "fixture", str(archive), "-f", str(CHART / "values-probe-ssh-public-amd64.yaml"),
                          "--show-only", "templates/deployment.yaml").stdout
        for name, value in zip(("VERSION", "ARCH", "HELPER_SHA256", "PROBE_SHA256", "HELPER_BYTES", "PROBE_BYTES"),
                               (APP, "amd64", *digests, *sizes)):
            self.assertRegex(render, rf'\bname: {name}\n\s+value: "{re.escape(str(value))}"')

    def test_app_packages_same_run_binary_bytes(self):
        src = self.root / CHART / "values.yaml"
        before = src.read_bytes()
        result = self.pack("v" + APP, APP, INSTALLER_ASSETS=self.built)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(src.read_bytes(), before)
        self.assert_profile(APP, [hashlib.sha256(data).hexdigest() for data in FILES.values()],
                            [len(data) for data in FILES.values()])

    def test_existing_app_assets_not_unpublished_rebuilds(self):
        published = json.loads(self.built)
        for asset, digest in zip(published["assets"], ["a" * 64, "b" * 64]):
            asset.update(size=42, digest="sha256:" + digest)
        (self.root / "published.json").write_text(json.dumps(published))
        for tag, version in [("vchart-" + CHART_PATCH, CHART_PATCH), ("v" + APP, APP)]:
            with self.subTest(tag=tag):
                result = self.pack(tag, version, USE_PUBLISHED_INSTALLER="1", INSTALLER_ASSETS=self.built)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assert_profile(version, ["a" * 64, "b" * 64], [42, 42])

    def test_invalid_metadata_never_packages(self):
        for failure in ("tag", "draft", "missing", "duplicate", "architecture", "digest", "size"):
            with self.subTest(failure=failure):
                manifest = json.loads(self.built)
                assets = manifest["assets"]
                if failure == "tag": manifest["tagName"] = "v0.6.4"
                if failure == "draft": manifest["isDraft"] = True
                if failure == "missing": assets.pop()
                if failure == "duplicate": assets.append(assets[0])
                if failure == "architecture": assets[0]["name"] = assets[0]["name"].replace("amd64", "arm64")
                if failure == "digest": assets[0]["digest"] = None
                if failure == "size": assets[0]["size"] = 128 * 1024 * 1024 + 1
                result = self.pack("v" + APP, APP, INSTALLER_ASSETS=json.dumps(manifest))
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(list((self.root / "out/charts").glob("*.tgz")))


if __name__ == "__main__":
    unittest.main()
