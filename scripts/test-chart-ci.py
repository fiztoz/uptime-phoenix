"""Exercise CI classification against real commit ranges; no cluster or network."""
import importlib.util
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


spec = importlib.util.spec_from_file_location("chartscope", Path(__file__).with_name("ci-chart-scope.py"))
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


if __name__ == "__main__":
    unittest.main()
