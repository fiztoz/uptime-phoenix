#!/usr/bin/env python3
"""Bind a packaged chart's default SSH profile to its exact Linux amd64 assets."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import sys


BINARIES = {"helper": "phoenix-probe-admin", "probe": "uptime-phoenix-probe"}
MAX_SIZE = 128 << 20  # The Helm validator and downloader enforce the same limit.
BEGIN = "      # BEGIN packaged installer pins\n"
END = "      # END packaged installer pins\n"


def filename(binary, version):
    return f"{binary}_{version}_linux_amd64"


def manifest(version, directory):
    """Same minimal metadata contract as gh release view; never execute the files."""
    assets = []
    for binary in BINARIES.values():
        path = directory / filename(binary, version)
        size = path.stat().st_size
        if not path.is_file() or not 0 < size <= MAX_SIZE:
            raise ValueError(f"invalid installer binary: {path.name}")
        digest = hashlib.sha256()
        with path.open("rb") as stream:
            for chunk in iter(lambda: stream.read(1 << 20), b""):
                digest.update(chunk)
        assets.append({"name": path.name, "digest": "sha256:" + digest.hexdigest(), "size": size})
    return {"tagName": "v" + version, "isDraft": False, "assets": assets}


def stamp(version, values, release):
    if release.get("tagName") != "v" + version or release.get("isDraft") is not False:
        raise ValueError("installer artifacts must belong to the requested appVersion")
    lines = [f'      version: "{version}"', '      architecture: amd64']
    for key, binary in BINARIES.items():
        name = filename(binary, version)
        matches = [a for a in release["assets"] if a["name"] == name]
        if len(matches) != 1:
            raise ValueError(f"expected exactly one installer asset named {name}")
        digest, size = matches[0].get("digest"), matches[0].get("size")
        if not isinstance(digest, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", digest):
            raise ValueError(f"invalid SHA-256 for {name}")
        if type(size) is not int or not 0 < size <= MAX_SIZE:
            raise ValueError(f"invalid byte count for {name}")
        lines.extend([f'      {key}:', f'        sha256: "{digest[7:]}"', f'        bytes: {size}'])

    # Replace only this known block in the staging copy. Preserve user-facing
    # comments, ordering and types in the rest of Helm's values.yaml.
    text = values.read_text()
    if text.count(BEGIN) != 1 or text.count(END) != 1 or text.index(BEGIN) >= text.index(END):
        raise ValueError("missing or ambiguous installer pin block in values.yaml")
    prefix, _, tail = text.partition(BEGIN)
    values.write_text(prefix + BEGIN + "\n".join(lines) + "\n" + END + tail.partition(END)[2])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=["manifest", "stamp"])
    parser.add_argument("version")
    parser.add_argument("path", type=Path, help="binary directory (manifest), or staged values.yaml (stamp)")
    args = parser.parse_args()
    if len(args.version) > 64 or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?", args.version):
        parser.error("invalid installer appVersion")
    try:
        if args.command == "manifest":
            print(json.dumps(manifest(args.version, args.path), separators=(",", ":")))
        else:
            stamp(args.version, args.path, json.load(sys.stdin))
    except (OSError, ValueError, KeyError, TypeError) as err:
        sys.exit(f"could not prepare installer pins: {err}")


if __name__ == "__main__":
    main()
