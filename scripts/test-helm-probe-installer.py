"""Offline size/digest and publication tests for the Helm release-fetch script."""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().parents[1] / "charts/uptime-phoenix/files/fetch-probe-release.sh"
FIXTURES = {"phoenix-probe-admin": b"helper", "uptime-phoenix-probe": b"runtime"}


class FetchReleaseTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        home = Path(tmp.name)
        self.dest = home / "artifacts"
        self.dest.mkdir()
        # Only the network transfer is substituted. Reject unexpected release
        # URLs; the production script still checks bytes and publishes filenames.
        curl = home / "curl"
        curl.write_text("#!/bin/sh\nset -eu\nfor url do :; done\ncase \"$url\" in\n" + "".join(
            f"https://github.com/fiztoz/uptime-phoenix/releases/download/v1.0.0/{name}_1.0.0_linux_amd64) "
            f"printf %s {data.decode()} > .download;;\n" for name, data in FIXTURES.items()
        ) + "*) exit 22;;\nesac\n")
        curl.chmod(0o700)
        self.env = {**os.environ, "PATH": str(home) + os.pathsep + os.environ["PATH"],
                    "VERSION": "1.0.0", "ARCH": "amd64"}
        for prefix, data in zip(("HELPER", "PROBE"), FIXTURES.values()):
            self.env[prefix + "_SHA256"] = hashlib.sha256(data).hexdigest()
            self.env[prefix + "_BYTES"] = str(len(data))

    def fetch(self, **overrides):
        p = subprocess.run(["sh", str(SCRIPT)], cwd=self.dest, env={**self.env, **overrides}, capture_output=True)
        self.assertFalse((self.dest / ".download").exists())
        return p.returncode

    def test_verified_pair(self):
        self.assertEqual(self.fetch(), 0)
        for name, expected in FIXTURES.items():
            self.assertEqual((self.dest / (name + "_1.0.0_linux_amd64")).read_bytes(), expected)
        self.assertEqual(json.loads((self.dest / "setup-profile.json").read_text()), {
            "version": "1.0.0", "architecture": "amd64",
            "helper": {"sha256": self.env["HELPER_SHA256"], "size": 6},
            "runtime": {"sha256": self.env["PROBE_SHA256"], "size": 7},
        })

    def test_wrong_length_blocks_publication(self):
        self.assertNotEqual(self.fetch(HELPER_BYTES="1"), 0)
        self.assertEqual(list(self.dest.iterdir()), [])

    def test_wrong_digest_blocks_publication(self):
        self.assertNotEqual(self.fetch(PROBE_SHA256="0" * 64), 0)
        self.assertFalse((self.dest / "uptime-phoenix-probe_1.0.0_linux_amd64").exists())
        self.assertFalse((self.dest / "setup-profile.json").exists())

    def test_failed_restart_removes_old_profile(self):
        self.assertEqual(self.fetch(), 0)
        self.assertNotEqual(self.fetch(PROBE_SHA256="0" * 64), 0)
        self.assertFalse((self.dest / "setup-profile.json").exists())


if __name__ == "__main__":
    unittest.main()
