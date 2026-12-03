#!/usr/bin/env python3
"""Choose the image version for a tag without mutating source chart metadata."""
from pathlib import Path
import re
import sys

semver = r"[0-9]+[.][0-9]+[.][0-9]+(?:-[0-9A-Za-z-]+(?:[.][0-9A-Za-z-]+)*)?"
args = sys.argv[1:]
require_chart = len(args) == 2 and args[1] == "--require-chart-version"
if len(args) != 1 and not require_chart:
    sys.exit("usage: chart-app-version.py VERSION [--require-chart-version]")
version = args[0]
if not re.fullmatch(semver, version):
    sys.exit("invalid release version")
chart = Path("charts/uptime-phoenix/Chart.yaml").read_text()


def field(key):
    # Only the two top-level scalar fields count, never a dependency version.
    matches = re.findall(r"^" + key + r""":[ \t]*(["']?)(""" + semver + r""")\1[ \t]*$""", chart, re.M)
    if len(matches) != 1:
        sys.exit("invalid chart metadata: " + key)
    return matches[0][1]


declared, app = field("version"), field("appVersion")
# A matching declared chart version may keep an older existing app image.
# Other release tags retain normal all-artifact version stamping.
if require_chart and declared != version:
    sys.exit("chart tag must match Chart.yaml version")
print(app if declared == version else version)
