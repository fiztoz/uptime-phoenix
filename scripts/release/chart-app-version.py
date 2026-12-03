#!/usr/bin/env python3
"""Choose the image version for a tag without mutating source chart metadata."""
from pathlib import Path
import re
import sys

semver = r"[0-9]+[.][0-9]+[.][0-9]+(?:-[0-9A-Za-z-]+(?:[.][0-9A-Za-z-]+)*)?"
version, = sys.argv[1:]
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
print(app if declared == version else version)
