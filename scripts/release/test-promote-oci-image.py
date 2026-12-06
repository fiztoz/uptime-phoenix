"""Exact OCI promotion tests, optionally including a disposable Distribution registry."""

import gzip
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import tarfile
import tempfile
import time
import unittest
from unittest.mock import patch
from urllib.request import urlopen


SCRIPT = Path(__file__).with_name("promote-oci-image.py")
SPEC = importlib.util.spec_from_file_location("promote_oci_image", SCRIPT)
promoter = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(promoter)


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def descriptor(media_type, data, **extra):
    return {"mediaType": media_type, "digest": "sha256:" + hashlib.sha256(data).hexdigest(),
            "size": len(data), **extra}


def fixture(path, corrupt=False, wrapped=True, marker="gated"):
    blobs = {}

    def blob(media_type, data, **extra):
        item = descriptor(media_type, data, **extra)
        blobs[item["digest"].split(":", 1)[1]] = data
        return item

    layer = blob("application/vnd.oci.image.layer.v1.tar+gzip", gzip.compress(bytes(1024), mtime=0))
    media = "application/vnd.oci.image.manifest.v1+json"
    children = []
    for arch in ("amd64", "arm64", "unknown"):
        platform = {"os": "unknown" if arch == "unknown" else "linux", "architecture": arch}
        config = blob("application/vnd.oci.image.config.v1+json", encoded({**platform, "fixture": marker}))
        layer_for_platform = layer if arch != "unknown" else blob(
            "application/vnd.in-toto+json", encoded({"predicate": marker}))
        image = {"schemaVersion": 2, "mediaType": media, "config": config, "layers": [layer_for_platform]}
        children.append(blob(media, encoded(image), platform=platform))
    root = encoded({"schemaVersion": 2,
                    "mediaType": "application/vnd.oci.image.index.v1+json",
                    "manifests": children})
    root_descriptor = blob("application/vnd.oci.image.index.v1+json", root,
                           annotations={"org.opencontainers.image.ref.name": "candidate"})
    layout_index = encoded({"schemaVersion": 2, "manifests": [root_descriptor]})
    if not wrapped:
        layout_index = root
        blobs.pop(root_descriptor["digest"].split(":", 1)[1])
    if corrupt:
        blobs[layer["digest"].split(":", 1)[1]] = b"changed-layer"
    with tarfile.open(path, "w") as archive:
        for name, data in (("oci-layout", encoded({"imageLayoutVersion": "1.0.0"})),
                           ("index.json", layout_index)):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
        for digest, data in blobs.items():
            info = tarfile.TarInfo("blobs/sha256/" + digest)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return root_descriptor["digest"]


class FakeRegistry:
    def __init__(self):
        self.tags = {}
        self.copies = []

    def resolve(self, tag):
        return self.tags.get(tag)

    def copy(self, layout, digest, tag):
        body = (layout / "blobs/sha256" / digest.split(":", 1)[1]).read_bytes()
        if "sha256:" + hashlib.sha256(body).hexdigest() != digest:
            raise AssertionError("manifest body does not match requested digest")
        self.tags[tag] = digest
        self.copies.append(tag)


class PromotionContract(unittest.TestCase):
    def test_exact_root_is_promoted_to_every_tag(self):
        for wrapped in (True, False):
            with self.subTest(wrapped=wrapped), tempfile.TemporaryDirectory() as temporary:
                archive_path = Path(temporary) / "image.oci.tar"
                expected = fixture(archive_path, wrapped=wrapped)
                registry = FakeRegistry()
                with promoter.OCIArchive(archive_path, expected) as archive:
                    promoter.promote(archive, registry, expected, ["1.2.3", "latest"])
                    promoter.promote(archive, registry, expected, ["1.2.3", "latest"])
                self.assertEqual(registry.copies, ["1.2.3", "latest"])
                self.assertEqual(registry.tags, {"1.2.3": expected, "latest": expected})

    def test_conflicting_version_is_never_overwritten(self):
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary) / "image.tar"
            expected = fixture(path)
            registry = FakeRegistry()
            registry.tags["1.2.3"] = "sha256:" + "0" * 64
            with promoter.OCIArchive(path, expected) as archive:
                with self.assertRaisesRegex(promoter.PromotionError, "already holds different bytes"):
                    promoter.promote(archive, registry, expected, ["1.2.3", "latest"])
            self.assertEqual(registry.copies, [])

    def test_auth_failure_is_not_absence(self):
        failed = subprocess.CompletedProcess([], 1, "", "Error: denied: unauthenticated")
        with patch.object(promoter.subprocess, "run", return_value=failed):
            with self.assertRaisesRegex(promoter.PromotionError, "cannot verify destination"):
                promoter.OrasRegistry("ghcr.io/example/test").resolve("1.2.3")

    @unittest.skipUnless(os.environ.get("PHOENIX_TEST_OCI_REGISTRY_BIN"),
                         "set a local Distribution registry binary to exercise the real transport")
    def test_oras_transport_against_disposable_registry(self):
        registry_bin = str(Path(os.environ["PHOENIX_TEST_OCI_REGISTRY_BIN"]).resolve(strict=True))
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            with socket.socket() as sock:
                sock.bind(("127.0.0.1", 0))
                addr = f"127.0.0.1:{sock.getsockname()[1]}"
            config = root / "registry.yaml"
            config.write_text(f"version: 0.1\nstorage:\n  filesystem:\n    rootdirectory: {root}/objects\nhttp:\n  addr: {addr}\n")
            with patch.dict(os.environ, {"DOCKER_CONFIG": str(root)}):
                registry = subprocess.Popen([registry_bin, "serve", str(config)],
                                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                try:
                    for _ in range(60):
                        try:
                            with urlopen(f"http://{addr}/v2/", timeout=1):
                                break
                        except OSError:
                            time.sleep(0.1)
                    else:
                        self.fail("the isolated registry did not start")
                    remote = promoter.OrasRegistry(f"{addr}/fixture/probe", plain_http=True)
                    for wrapped, tag in ((False, "1.2.3"), (True, "1.2.4")):
                        path = root / "image.tar"
                        expected = fixture(path, wrapped=wrapped, marker=tag)
                        with promoter.OCIArchive(path, expected) as archive:
                            self.assertIsNone(remote.resolve(tag))
                            promoter.promote(archive, remote, expected, [tag])
                            self.assertEqual(remote.resolve(tag), expected)
                            promoter.promote(archive, remote, expected, [tag])
                    self.assertIsNone(remote.resolve("latest"))
                finally:
                    registry.terminate()
                    registry.wait(timeout=10)

    def test_unapproved_root_digest_is_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            archive_path = Path(temporary) / "image.oci.tar"
            fixture(archive_path)
            with self.assertRaises(promoter.PromotionError):
                promoter.OCIArchive(archive_path, "sha256:" + "0" * 64)

    def test_corrupt_blob_is_rejected(self):
        with tempfile.TemporaryDirectory() as temporary:
            archive_path = Path(temporary) / "image.oci.tar"
            expected = fixture(archive_path, corrupt=True)
            with self.assertRaises(promoter.PromotionError):
                promoter.OCIArchive(archive_path, expected)

    def test_publish_jobs_only_promote_gated_archives(self):
        workflow = (SCRIPT.parents[2] / ".github/workflows/release.yml").read_text()
        for job in ("publish_aio", "publish_split", "publish_probe"):
            match = re.search(rf"(?ms)^  {job}:\n(.*?)(?=^  [a-z_]+:\n)", workflow)
            self.assertIsNotNone(match, job)
            body = match.group(1)
            self.assertNotIn("docker buildx build", body, job)
            self.assertIn("actions/download-artifact@", body, job)
            self.assertIn("promote-oci-image.py", body, job)
            self.assertIn("setup-oras.sh", body, job)
            self.assertNotIn("REGISTRY_PASSWORD:", body, job)
            self.assertIn(".oci.tar", body, job)
            self.assertIn(".digest", body, job)


if __name__ == "__main__":
    unittest.main()
