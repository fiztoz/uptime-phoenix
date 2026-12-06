"""Exercise CI classification and smoke command wiring without a cluster or network."""
import importlib.util
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


SCRIPTS = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("chartscope", SCRIPTS / "ci-chart-scope.py")
classifier = importlib.util.module_from_spec(spec)
spec.loader.exec_module(classifier)


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL).decode().strip()


class ScopeTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(tmp.name)
        git("init", "-q", "-b", "main")
        git("config", "user.name", "CI fixture")
        git("config", "user.email", "fixture@example.invalid")
        self.chart = Path("charts/uptime-phoenix")
        self.chart.mkdir(parents=True)
        self.metadata = self.chart / "Chart.yaml"
        self.metadata.write_text("version: 1.0.0\nappVersion: 1.0.0\n")
        self.base = self.commit()

    def commit(self):
        git("add", "--all")
        git("commit", "-qm", "fixture")
        return git("rev-parse", "HEAD")

    def push(self):
        return classifier.scope("push", {"ref": "refs/heads/main", "after": git("rev-parse", "HEAD"), "before": self.base})

    def test_chart_change_and_real_pr_merge(self):
        git("checkout", "-qb", "topic")
        self.metadata.write_text("version: 1.0.1\nappVersion: 1.0.0\n")
        head = self.commit()
        git("checkout", "-q", "main")
        git("merge", "-q", "--no-ff", "--no-edit", head)
        self.assertEqual(self.push(), ("chart", self.base, True))
        payload = {"pull_request": {"base": {"sha": self.base}, "head": {"sha": head}}}
        self.assertEqual(classifier.scope("pull_request", payload), ("chart", self.base, True))
        payload["pull_request"]["head"]["sha"] = self.base
        self.assertEqual(classifier.scope("pull_request", payload)[0], "full")

    def test_mixed_push_cannot_hide_an_earlier_code_change(self):
        Path("main.go").write_text("package main\n")
        self.commit()
        (self.chart / "values.yaml").write_text("demo: true\n")
        self.commit()
        self.assertEqual(self.push(), ("full", self.base, True))

    def test_version_or_dependency_change_requires_full(self):
        self.metadata.write_text("version: 1.0.1\nappVersion: 1.0.1\n")
        self.commit()
        self.assertEqual(self.push()[0], "full")
        self.metadata.write_text("version: 1.0.1\nappVersion: 1.0.0\n")
        (self.chart / "Chart.lock").touch()
        self.commit()
        self.assertEqual(self.push()[0], "full")

    def test_manual_dispatch_is_full(self):
        self.assertEqual(classifier.scope("workflow_dispatch", {}), ("full", "", False))

    def test_smoke_does_not_pull_unpublished_candidate_version(self):
        self.metadata.write_text("version: 9.9.9\nappVersion: 9.9.9\n")
        here = Path.cwd()
        tools = here / "bin"
        tools.mkdir()
        tool = tools / "fixture"
        tool.write_text('''#!/bin/sh
set -eu
case "${0##*/}:$1" in
  kind:create) printf 'kind-%s\\n' "$4" > "$SMOKE_CONTEXT" ;;
  kubectl:config) test "$KUBECONFIG" != /not-for-ci; cat "$SMOKE_CONTEXT" ;;
  helm:package)
    grep -Fx 'appVersion: 9.9.9' "$2/Chart.yaml" >/dev/null
    touch "$4/candidate.tgz" ;;
  helm:install|helm:upgrade)
    phase=$1
    fixture=false
    while [ "$#" -gt 0 ]; do
      if [ "$1" = '--set-string' ] && [ "$2" = 'image.tag=0.6.4' ]; then fixture=true; fi
      shift
    done
    "$fixture"  # An unpublished image pull would make Helm wait and fail.
    printf '%s\\n' "$phase" >> "$SMOKE_CALLS" ;;
  helm:history) printf '[{"revision":2,"status":"deployed"}]\\n' ;;
  openssl:rand) touch "$3" ;;
  jq:*) cat >/dev/null ;;
esac
''')
        tool.chmod(0o700)
        for name in ("kind", "kubectl", "helm", "openssl", "jq"):
            (tools / name).symlink_to(tool.name)
        calls = here / "calls"
        result = subprocess.run(["bash", str(SCRIPTS / "ci-chart-smoke.sh"), self.base],
                                env={**os.environ, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}",
                                     "KUBECONFIG": "/not-for-ci", "SMOKE_CONTEXT": str(here / "context"),
                                     "SMOKE_CALLS": str(calls)},
                                text=True, capture_output=True, timeout=20)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls.read_text().splitlines(), ["install", "upgrade"])
        self.assertIn("appVersion: 9.9.9", self.metadata.read_text())


if __name__ == "__main__":
    unittest.main()
