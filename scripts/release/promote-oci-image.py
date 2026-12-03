#!/usr/bin/env python3
"""Validate and promote one gated OCI archive without rebuilding it."""

from __future__ import annotations

import argparse
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import subprocess
import tarfile
import tempfile


DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
TAG = re.compile(r"[A-Za-z0-9_][A-Za-z0-9._-]{0,127}")
INDEX_TYPES = {
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
}
MANIFEST_TYPES = {
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
}
JSON_LIMIT = 8 * 1024 * 1024
BLOB_LIMIT = 2 * 1024 * 1024 * 1024
TOTAL_LIMIT = 8 * 1024 * 1024 * 1024


class PromotionError(RuntimeError):
    """A gated archive or registry operation violated the promotion contract."""


def strict_json(data: bytes) -> dict:
    def pairs(items):
        result = {}
        for key, value in items:
            if key in result:
                raise PromotionError("duplicate JSON member")
            result[key] = value
        return result

    try:
        value = json.loads(data.decode("utf-8"), object_pairs_hook=pairs,
                           parse_constant=lambda value: (_ for _ in ()).throw(
                               PromotionError(f"invalid JSON constant {value}")))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PromotionError("invalid OCI JSON") from exc
    if not isinstance(value, dict):
        raise PromotionError("OCI JSON root must be an object")
    return value


def checked_descriptor(descriptor: object, blobs: dict[str, Path]) -> tuple[str, str, Path]:
    if not isinstance(descriptor, dict):
        raise PromotionError("invalid OCI descriptor")
    digest = descriptor.get("digest")
    media_type = descriptor.get("mediaType")
    size = descriptor.get("size")
    if not isinstance(digest, str) or not DIGEST.fullmatch(digest):
        raise PromotionError("invalid OCI descriptor digest")
    if not isinstance(media_type, str) or not media_type:
        raise PromotionError("invalid OCI descriptor media type")
    path = blobs.get(digest)
    if path is None or not isinstance(size, int) or size != path.stat().st_size:
        raise PromotionError(f"missing or mis-sized OCI blob {digest}")
    return digest, media_type, path


class OCIArchive:
    """Validated, extracted OCI image layout with a selected gated root."""

    def __init__(self, archive: Path, expected_digest: str):
        self.temporary = tempfile.TemporaryDirectory(prefix="phoenix-oci-promote-")
        self.layout = Path(self.temporary.name)
        blob_dir = self.layout / "blobs" / "sha256"
        blob_dir.mkdir(parents=True)
        self.blobs: dict[str, Path] = {}
        metadata: dict[str, bytes] = {}
        seen: set[str] = set()
        total = 0
        try:
            source = tarfile.open(archive, mode="r:*")
        except (OSError, tarfile.TarError) as exc:
            self.close()
            raise PromotionError("invalid OCI archive") from exc
        try:
            with source:
                for member in source:
                    name = member.name.rstrip("/") if member.isdir() else member.name
                    parts = PurePosixPath(name).parts
                    if (not name or name.startswith("/") or "\\" in name or "\0" in name
                            or any(part in ("", ".", "..") for part in parts)):
                        raise PromotionError("unsafe OCI archive member")
                    if member.isdir():
                        continue
                    if not member.isfile() or name in seen:
                        raise PromotionError("unsupported or duplicate OCI archive member")
                    seen.add(name)
                    blob_match = re.fullmatch(r"blobs/sha256/([0-9a-f]{64})", name)
                    if name not in ("oci-layout", "index.json") and blob_match is None:
                        raise PromotionError("unexpected OCI archive member")
                    limit = BLOB_LIMIT if blob_match else JSON_LIMIT
                    if member.size <= 0 or member.size > limit:
                        raise PromotionError("OCI archive member size limit exceeded")
                    total += member.size
                    if total > TOTAL_LIMIT:
                        raise PromotionError("OCI archive total size limit exceeded")
                    stream = source.extractfile(member)
                    if stream is None:
                        raise PromotionError("OCI archive member unavailable")
                    if blob_match:
                        target = blob_dir / blob_match.group(1)
                        hasher = hashlib.sha256()
                        with stream, target.open("wb") as output:
                            while chunk := stream.read(1024 * 1024):
                                hasher.update(chunk)
                                output.write(chunk)
                        if hasher.hexdigest() != blob_match.group(1):
                            raise PromotionError("OCI blob digest mismatch")
                        self.blobs["sha256:" + blob_match.group(1)] = target
                    else:
                        with stream:
                            metadata[name] = stream.read(limit + 1)
            if set(metadata) != {"oci-layout", "index.json"}:
                raise PromotionError("OCI layout metadata missing")
            if strict_json(metadata["oci-layout"]) != {"imageLayoutVersion": "1.0.0"}:
                raise PromotionError("unsupported OCI layout")
            index_bytes = metadata["index.json"]
            index = strict_json(index_bytes)
            manifests = index.get("manifests")
            if not isinstance(manifests, list):
                raise PromotionError("OCI layout has no manifests")
            roots = [item for item in manifests
                     if isinstance(item, dict) and item.get("digest") == expected_digest]
            if len(roots) == 1:
                self.root = roots[0]
            elif (not roots and "sha256:" + hashlib.sha256(index_bytes).hexdigest() == expected_digest
                  and index.get("mediaType") in INDEX_TYPES):
                # BuildKit may make index.json itself the exported multi-platform
                # root instead of wrapping it in another layout descriptor.
                root_path = blob_dir / expected_digest.removeprefix("sha256:")
                root_path.write_bytes(index_bytes)
                self.blobs[expected_digest] = root_path
                self.root = {"digest": expected_digest, "size": len(index_bytes),
                             "mediaType": index["mediaType"]}
            else:
                raise PromotionError("gated digest is not the unique OCI layout root")
            checked_descriptor(self.root, self.blobs)
            # Synthesize only the layout selector. Every copied object,
            # including a flattened BuildKit root, stays byte-for-byte identical.
            (self.layout / "oci-layout").write_bytes(metadata["oci-layout"])
            (self.layout / "index.json").write_text(
                json.dumps({"schemaVersion": 2, "manifests": [self.root]}), encoding="utf-8")
        except Exception:
            self.close()
            raise

    def close(self) -> None:
        self.temporary.cleanup()

    def __enter__(self) -> "OCIArchive":
        return self

    def __exit__(self, *_args) -> None:
        self.close()


def validate_graph(descriptor: dict, archive: OCIArchive, visited: set[str]) -> None:
    """Check descriptor sizes and references before making any registry calls."""
    digest, media_type, path = checked_descriptor(descriptor, archive.blobs)
    if digest in visited:
        return
    visited.add(digest)
    if media_type in INDEX_TYPES:
        children = strict_json(path.read_bytes()).get("manifests")
        if not isinstance(children, list):
            raise PromotionError("OCI index has no manifests")
        for child in children:
            validate_graph(child, archive, visited)
    elif media_type in MANIFEST_TYPES:
        value = strict_json(path.read_bytes())
        if value.get("subject") is not None:
            validate_graph(value["subject"], archive, visited)
        layers = value.get("layers")
        if not isinstance(layers, list):
            raise PromotionError("OCI manifest has no layers")
        for blob in [value.get("config"), *layers]:
            checked_descriptor(blob, archive.blobs)
    else:
        raise PromotionError(f"unsupported OCI graph media type {media_type}")


class OrasRegistry:
    """Use ORAS for Distribution transport, with the runner's registry login."""

    def __init__(self, image: str, *, plain_http: bool = False):
        if plain_http and not image.startswith("127.0.0.1:"):
            raise PromotionError("plain HTTP is limited to the loopback test registry")
        self.image = image
        self.plain_http = plain_http

    def resolve(self, tag: str) -> str | None:
        reference = f"{self.image}:{tag}"
        transport = ["--plain-http"] if self.plain_http else []
        result = subprocess.run(["oras", "manifest", "fetch", "--descriptor", *transport, reference],
                                capture_output=True, text=True, timeout=120, check=False)
        if result.returncode:
            # Fail closed on auth, transport or unexpected registry errors.
            absent = {
                f"Error: {reference}: not found",
                f'Error response from registry: failed to find "{reference}": {reference}: not found',
            }
            if result.stderr.strip() in absent:
                return None
            raise PromotionError(f"cannot verify destination manifest for {reference}")
        digest = strict_json(result.stdout.encode()).get("digest")
        if not isinstance(digest, str) or not DIGEST.fullmatch(digest):
            raise PromotionError(f"registry returned invalid digest for {reference}")
        return digest

    def copy(self, layout: Path, source_digest: str, tag: str) -> None:
        reference = f"{self.image}:{tag}"
        transport = ["--to-plain-http"] if self.plain_http else []
        result = subprocess.run(["oras", "copy", "--from-oci-layout", "--no-tty", *transport,
                                 f"{layout}@{source_digest}", reference],
                                stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                                timeout=1200, check=False)
        if result.returncode:
            # Do not print remote response text or authentication details.
            raise PromotionError(f"ORAS copy failed for {reference}")


def promote(archive: OCIArchive, registry: OrasRegistry, expected_digest: str,
            tags: list[str]) -> None:
    validate_graph(archive.root, archive, set())
    if archive.root["digest"] != expected_digest:
        raise PromotionError("archive root changed during promotion")

    # Check versioned tags before writing anything. An exact match is resumable;
    # a different digest is never overwritten. The only mutable alias explicitly
    # selected by ordinary releases is latest (never selected by recovery).
    current = {tag: registry.resolve(tag) for tag in tags}
    for tag in tags:
        if tag != "latest" and current[tag] not in (None, expected_digest):
            raise PromotionError(f"versioned destination tag already holds different bytes: {tag}")
    for tag in tags:
        if current[tag] != expected_digest:
            registry.copy(archive.layout, expected_digest, tag)
        if registry.resolve(tag) != expected_digest:
            raise PromotionError(f"destination digest differs from the gated archive: {tag}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--digest-file", required=True, type=Path)
    parser.add_argument("--image", required=True)
    parser.add_argument("--tag", action="append", required=True)
    args = parser.parse_args()
    if not re.fullmatch(r"ghcr\.io/[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._-]*", args.image):
        raise PromotionError("destination must be an untagged GHCR image repository")
    expected = args.digest_file.read_text(encoding="ascii").strip()
    if not DIGEST.fullmatch(expected):
        raise PromotionError("invalid gated digest file")
    if any(not TAG.fullmatch(tag) for tag in args.tag) or len(set(args.tag)) != len(args.tag):
        raise PromotionError("invalid or duplicate destination tag")
    with OCIArchive(args.archive, expected) as archive:
        promote(archive, OrasRegistry(args.image), expected, args.tag)
    print(f"Promoted {args.image}@{expected} to {', '.join(args.tag)}")
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, PromotionError) as exc:
        raise SystemExit(f"ERROR: {exc}") from None
