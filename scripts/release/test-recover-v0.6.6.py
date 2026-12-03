"""Exercise the actual v0.6.6 recovery guard with synthetic artifacts and no network."""
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import zipfile

SOURCE = Path(__file__).with_name("recover-v0.6.6.sh")


class RecoveryGuard(unittest.TestCase):
    def test_bound_artifact_and_chart(self):
        for case in ("ok", "moved-tag", "wrong-ci", "expired", "existing-release", "bad-zip", "bad-chart"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as directory:
                temp = Path(directory)
                bindings = temp / "bin"
                bindings.mkdir()
                archive = temp / "fixture.zip"
                chart = b"original chart bytes"
                chart_name = "uptime-phoenix-0.6.6.tgz"
                with zipfile.ZipFile(archive, "w") as output:
                    output.writestr("charts/" + chart_name, chart)
                    output.writestr("INVENTORY.md", "fixture inventory")
                archive_digest = hashlib.sha256(archive.read_bytes()).hexdigest()
                chart_digest = hashlib.sha256(chart).hexdigest()
                script = temp / "guard.sh"
                script.write_text(SOURCE.read_text()
                                  .replace("dcea5381294a068c77ae4f733fdcc15f52e81f32a2291872386c235526bfdfcd", archive_digest)
                                  .replace("8acc720b65df1766f6bb86948a0688bf7cfe54f54a0d092d000a89f315df21eb", chart_digest))
                fixture = bindings / "fixture"
                fixture.write_text(f"#!{sys.executable}\n" + '''import json, os, sys
from pathlib import Path
name = Path(sys.argv[0]).name
args = sys.argv[1:]
case = os.environ["FIXTURE_CASE"]
sha = os.environ["GITHUB_SHA"]
orig = "75afbbba45dbfe449626a58f5fd9d97c45fe93dd"
if name == "git":
    assert args == ["rev-parse", "HEAD"]
    print(sha)
    sys.exit(0)
if name == "helm":
    assert args[0] == "pull" and "--destination" in args
    Path(os.environ["FIXTURE_ROOT"], "oci-read").touch()
    Path(args[-1], "uptime-phoenix-0.6.6.tgz").write_bytes(b"wrong chart" if case == "bad-chart" else b"original chart bytes")
    sys.exit(0)
assert name == "gh" and args[0] == "api"
route = args[-1].removeprefix("repos/fiztoz/uptime-phoenix/")
if route == "git/ref/tags/v0.6.6":
    value = {"object": {"type": "commit", "sha": sha if case == "moved-tag" else orig}}
elif route == "actions/runs/47157418849/attempts/1":
    value = {"event": "push", "head_branch": "v0.6.6", "head_sha": orig, "conclusion": "failure"}
elif route.startswith("compare/"):
    value = {"merge_base_commit": {"sha": sha}}
elif route.startswith("actions/workflows/ci.yml/runs?"):
    value = {"workflow_runs": [{"id": 6, "run_number": 9, "run_attempt": 1, "event": "push", "head_branch": "main",
                                "head_sha": orig if case == "wrong-ci" else sha, "conclusion": "success"}]}
elif "/jobs?" in route:
    labels = (["ci_gate", "dry-run", "dry-run / binaries", "dry-run / images", "dry-run / chart", "publish / chart"]
              if "47157418849" in route else
              ["ci-scope", "backend", "frontend", "e2e", "helm", "docker", "mariadb-contract", "actionlint"] +
              [f"repository-race-{i}" for i in range(6)])
    value = {"jobs": [{"name": n, "conclusion": "success"} for n in labels]}
elif route == "actions/artifacts/15752272748":
    value = {"name": "release-0.6.6", "expired": case == "expired", "digest": "sha256:" + os.environ["ZIP_DIGEST"],
             "workflow_run": {"id": 47157418849, "head_sha": orig}}
elif route == "releases/tags/v0.6.6":
    if case != "existing-release":
        print("gh: Not Found (HTTP 404)", file=sys.stderr)
        sys.exit(1)
    value = {"tag_name": "v0.6.6"}
elif route == "actions/artifacts/15752272748/zip":
    Path(os.environ["FIXTURE_ROOT"], "downloaded").touch()
    sys.stdout.buffer.write(b"invalid" if case == "bad-zip" else Path(os.environ["FIXTURE_ROOT"], "fixture.zip").read_bytes())
    sys.exit(0)
else:
    raise AssertionError(route)
print(json.dumps(value))
''')
                fixture.chmod(0o700)
                for binary in ("git", "gh", "helm"):
                    (bindings / binary).symlink_to(fixture.name)
                env = {**os.environ, "PATH": str(bindings) + os.pathsep + os.environ["PATH"],
                       "GITHUB_SHA": "9" * 40, "GITHUB_REPOSITORY": "fiztoz/uptime-phoenix",
                       "GITHUB_REF": "refs/tags/vrecover-0.6.6", "RUNNER_TEMP": directory,
                       "FIXTURE_CASE": case, "FIXTURE_ROOT": directory, "ZIP_DIGEST": archive_digest}
                result = subprocess.run(["bash", str(script)], cwd=directory, env=env,
                                        capture_output=True, text=True, timeout=15)
                self.assertEqual(result.returncode == 0, case == "ok", result.stderr)
                self.assertEqual((temp / "downloaded").exists(), case in ("ok", "bad-zip", "bad-chart"))
                self.assertEqual((temp / "oci-read").exists(), case in ("ok", "bad-chart"))
                if case == "ok":
                    self.assertEqual((temp / "dist/release-0.6.6/charts" / chart_name).read_bytes(), chart)


if __name__ == "__main__":
    unittest.main()
