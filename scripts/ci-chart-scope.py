#!/usr/bin/env python3
"""Classify the checked-out CI tree. Missing/unverifiable history always gets full CI."""
import json
import os
from pathlib import Path
import re
import subprocess

CHART = "charts/uptime-phoenix/"
SHA = re.compile("[0-9a-f]{40}")


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL)


def scope(event, payload):
    head = git("rev-parse", "HEAD").decode().strip()
    if event == "pull_request":
        pr = payload["pull_request"]
        base = pr["base"]["sha"]
        # CI builds the actual PR merge tree. Never trust a stale event base.
        if git("show", "-s", "--format=%P", head).decode().split() != [base, pr["head"]["sha"]]:
            return "full", "", False
    elif event == "push" and payload.get("ref") == "refs/heads/main" and payload.get("after") == head:
        base = payload["before"]
    else:
        return "full", "", False
    if not SHA.fullmatch(base) or base == "0" * 40:
        return "full", "", False
    git("merge-base", "--is-ancestor", base, head)
    paths = [os.fsdecode(v) for v in git("diff", "--no-renames", "--name-only", "-z", base, head, "--").split(b"\0") if v]
    smoke = any(p.startswith(CHART) or p in (".github/workflows/ci.yml", "scripts/ci-chart-scope.py",
                                             "scripts/ci-chart-smoke.sh") for p in paths)
    if not paths or not all(p.startswith(CHART) for p in paths):
        return "full", base, smoke
    # Vendor/dependency and appVersion changes aren't fast-lane candidates.
    if any(p == CHART + "Chart.lock" or p.startswith(CHART + "charts/") for p in paths):
        return "full", base, True
    def metadata(ref):
        return re.sub(rb"(?m)^version:[^\n]*$", b"version:", git("show", ref + ":" + CHART + "Chart.yaml"))
    return ("chart" if metadata(base) == metadata(head) else "full"), base, True


if __name__ == "__main__":
    try:
        lane, base, smoke = scope(os.environ.get("GITHUB_EVENT_NAME"), json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text()))
    except (OSError, ValueError, KeyError, TypeError, subprocess.CalledProcessError):
        lane, base, smoke = "full", "", False
    print("Selected CI lane:", lane)
    with open(os.environ["GITHUB_OUTPUT"], "a") as f:
        print(f"lane={lane}\nbase={base}\nsmoke={str(smoke).lower()}", file=f)
