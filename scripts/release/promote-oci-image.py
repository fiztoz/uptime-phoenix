#!/usr/bin/env python3
"""Validate and promote one gated OCI archive without rebuilding it."""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import tarfile
import tempfile
from urllib.error import HTTPError
from urllib.parse import parse_qsl, quote, urlencode, urljoin, urlparse, urlunparse
from urllib.request import Request, urlopen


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
        destination = Path(self.temporary.name)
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
                        target = destination / blob_match.group(1)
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
                root_path = destination / "layout-index-root"
                root_path.write_bytes(index_bytes)
                self.blobs[expected_digest] = root_path
                self.root = {"digest": expected_digest, "size": len(index_bytes),
                             "mediaType": index["mediaType"]}
            else:
                raise PromotionError("gated digest is not the unique OCI layout root")
            checked_descriptor(self.root, self.blobs)
        except Exception:
            self.close()
            raise

    def close(self) -> None:
        self.temporary.cleanup()

    def __enter__(self) -> "OCIArchive":
        return self

    def __exit__(self, *_args) -> None:
        self.close()


class Registry:
    """Minimal OCI Distribution client using release-job credentials."""

    def __init__(self, image: str, username: str, password: str):
        if "/" not in image or "://" in image:
            raise PromotionError("image must include registry host and repository")
        self.host, self.repository = image.split("/", 1)
        if not self.host or not self.repository or self.repository.endswith("/"):
            raise PromotionError("invalid destination image")
        self.base = f"https://{self.host}"
        self.basic = base64.b64encode(f"{username}:{password}".encode()).decode("ascii")
        self.bearer: str | None = None

    def _open(self, method: str, url: str, data: bytes | None, headers: dict[str, str]):
        request_headers = dict(headers)
        request_headers["Authorization"] = (f"Bearer {self.bearer}" if self.bearer
                                             else f"Basic {self.basic}")
        return urlopen(Request(url, data=data, headers=request_headers, method=method), timeout=120)

    def _authenticate(self, challenge: str) -> None:
        if not challenge.lower().startswith("bearer "):
            raise PromotionError("registry did not offer bearer authentication")
        values = dict(re.findall(r'(\w+)="([^"]*)"', challenge[7:]))
        realm = values.get("realm")
        if not realm or urlparse(realm).scheme != "https":
            raise PromotionError("registry returned an unsafe authentication realm")
        query = dict(parse_qsl(urlparse(realm).query))
        query["service"] = values.get("service", self.host)
        query["scope"] = values.get("scope", f"repository:{self.repository}:pull,push")
        parsed = urlparse(realm)
        token_url = urlunparse(parsed._replace(query=urlencode(query)))
        request = Request(token_url, headers={"Authorization": f"Basic {self.basic}"})
        try:
            with urlopen(request, timeout=30) as response:
                payload = strict_json(response.read(JSON_LIMIT + 1))
        except (HTTPError, OSError) as exc:
            raise PromotionError("registry authentication failed") from exc
        token = payload.get("token") or payload.get("access_token")
        if not isinstance(token, str) or not token:
            raise PromotionError("registry authentication returned no token")
        self.bearer = token

    def request(self, method: str, path_or_url: str, data: bytes | None = None,
                headers: dict[str, str] | None = None, allowed: set[int] | None = None):
        url = path_or_url if "://" in path_or_url else urljoin(self.base, path_or_url)
        if urlparse(url).scheme != "https" or urlparse(url).netloc != self.host:
            raise PromotionError("registry upload redirected outside the trusted host")
        try:
            response = self._open(method, url, data, headers or {})
        except HTTPError as exc:
            if exc.code != 401:
                if allowed and exc.code in allowed:
                    return exc
                raise PromotionError(f"registry {method} failed with HTTP {exc.code}") from exc
            self._authenticate(exc.headers.get("WWW-Authenticate", ""))
            try:
                response = self._open(method, url, data, headers or {})
            except HTTPError as retry:
                if allowed and retry.code in allowed:
                    return retry
                raise PromotionError(f"registry {method} failed with HTTP {retry.code}") from retry
        if allowed and response.status not in allowed:
            response.close()
            raise PromotionError(f"registry {method} returned HTTP {response.status}")
        return response

    def ensure_blob(self, digest: str, path: Path) -> None:
        blob_path = f"/v2/{self.repository}/blobs/{quote(digest, safe=':')}"
        response = self.request("HEAD", blob_path, allowed={200, 404})
        status = response.code
        response.close()
        if status == 200:
            return
        start = self.request("POST", f"/v2/{self.repository}/blobs/uploads/",
                             data=b"", allowed={202})
        location = start.headers.get("Location", "")
        start.close()
        if not location:
            raise PromotionError("registry omitted blob upload location")
        upload_url = urljoin(self.base, location)
        data = path.read_bytes()
        patch = self.request("PATCH", upload_url, data=data,
                             headers={"Content-Type": "application/octet-stream"}, allowed={202})
        location = patch.headers.get("Location", location)
        patch.close()
        parsed = urlparse(urljoin(self.base, location))
        query = parse_qsl(parsed.query, keep_blank_values=True)
        query.append(("digest", digest))
        finish_url = urlunparse(parsed._replace(query=urlencode(query)))
        finish = self.request("PUT", finish_url, data=b"", allowed={201})
        actual = finish.headers.get("Docker-Content-Digest", digest)
        finish.close()
        if actual != digest:
            raise PromotionError("registry changed uploaded blob digest")

    def put_manifest(self, reference: str, body: bytes, media_type: str, digest: str) -> None:
        path = f"/v2/{self.repository}/manifests/{quote(reference, safe=':')}"
        response = self.request("PUT", path, data=body, headers={"Content-Type": media_type},
                                allowed={201})
        actual = response.headers.get("Docker-Content-Digest", digest)
        response.close()
        if actual != digest:
            raise PromotionError("registry changed promoted manifest digest")


def push_descriptor(descriptor: dict, archive: OCIArchive, registry: Registry,
                    pushed: set[str]) -> None:
    digest, media_type, path = checked_descriptor(descriptor, archive.blobs)
    if digest in pushed:
        return
    # Mark before following subject/index edges so a hostile cyclic graph cannot
    # recurse forever. Any later failure aborts the one-shot promotion process.
    pushed.add(digest)
    if media_type in INDEX_TYPES:
        value = strict_json(path.read_bytes())
        children = value.get("manifests")
        if not isinstance(children, list):
            raise PromotionError("OCI index has no manifests")
        for child in children:
            push_descriptor(child, archive, registry, pushed)
    elif media_type in MANIFEST_TYPES:
        value = strict_json(path.read_bytes())
        subject = value.get("subject")
        if subject is not None:
            push_descriptor(subject, archive, registry, pushed)
        config = value.get("config")
        layers = value.get("layers")
        if not isinstance(layers, list):
            raise PromotionError("OCI manifest has no layers")
        for blob in [config, *layers]:
            blob_digest, _blob_type, blob_path = checked_descriptor(blob, archive.blobs)
            registry.ensure_blob(blob_digest, blob_path)
        registry.put_manifest(digest, path.read_bytes(), media_type, digest)
    else:
        raise PromotionError(f"unsupported OCI graph media type {media_type}")


def promote(archive: OCIArchive, registry: Registry, expected_digest: str,
            tags: list[str]) -> None:
    pushed: set[str] = set()
    push_descriptor(archive.root, archive, registry, pushed)
    digest, media_type, path = checked_descriptor(archive.root, archive.blobs)
    if digest != expected_digest:
        raise PromotionError("archive root changed during promotion")
    body = path.read_bytes()
    for tag in tags:
        registry.put_manifest(tag, body, media_type, expected_digest)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive", required=True, type=Path)
    parser.add_argument("--digest-file", required=True, type=Path)
    parser.add_argument("--image", required=True)
    parser.add_argument("--tag", action="append", required=True)
    args = parser.parse_args()
    username = os.environ.get("REGISTRY_USERNAME", "")
    password = os.environ.get("REGISTRY_PASSWORD", "")
    if not username or not password:
        raise PromotionError("REGISTRY_USERNAME and REGISTRY_PASSWORD are required")
    expected = args.digest_file.read_text(encoding="ascii").strip()
    if not DIGEST.fullmatch(expected):
        raise PromotionError("invalid gated digest file")
    if any(not TAG.fullmatch(tag) for tag in args.tag) or len(set(args.tag)) != len(args.tag):
        raise PromotionError("invalid or duplicate destination tag")
    with OCIArchive(args.archive, expected) as archive:
        promote(archive, Registry(args.image, username, password), expected, args.tag)
    print(f"Promoted {args.image}@{expected} to {', '.join(args.tag)}")
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, PromotionError) as exc:
        raise SystemExit(f"ERROR: {exc}") from None
