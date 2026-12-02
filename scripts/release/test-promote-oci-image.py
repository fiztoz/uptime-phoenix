"""Source-level regression tests for exact OCI archive promotion."""

import hashlib
import importlib.util
import io
import json
from pathlib import Path
import re
import tarfile
import tempfile
import unittest


SCRIPT = Path(__file__).with_name("promote-oci-image.py")
SPEC = importlib.util.spec_from_file_location("promote_oci_image", SCRIPT)
promoter = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(promoter)


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


def descriptor(media_type, data, **extra):
    return {"mediaType": media_type, "digest": "sha256:" + hashlib.sha256(data).hexdigest(),
            "size": len(data), **extra}


def fixture(path, corrupt=False, wrapped=True):
    config = encoded({"architecture": "amd64", "os": "linux"})
    layer = b"gated-layer"
    config_descriptor = descriptor("application/vnd.oci.image.config.v1+json", config)
    layer_descriptor = descriptor("application/vnd.oci.image.layer.v1.tar+gzip", layer)
    manifest = encoded({"schemaVersion": 2,
                        "mediaType": "application/vnd.oci.image.manifest.v1+json",
                        "config": config_descriptor, "layers": [layer_descriptor]})
    manifest_descriptor = descriptor("application/vnd.oci.image.manifest.v1+json", manifest,
                                     platform={"os": "linux", "architecture": "amd64"})
    root = encoded({"schemaVersion": 2,
                    "mediaType": "application/vnd.oci.image.index.v1+json",
                    "manifests": [manifest_descriptor]})
    root_descriptor = descriptor("application/vnd.oci.image.index.v1+json", root,
                                 annotations={"org.opencontainers.image.ref.name": "candidate"})
    blobs = {item["digest"].split(":", 1)[1]: data for item, data in (
        (config_descriptor, config), (layer_descriptor, layer),
        (manifest_descriptor, manifest), (root_descriptor, root))}
    layout_index = encoded({"schemaVersion": 2, "manifests": [root_descriptor]})
    if not wrapped:
        layout_index = root
        blobs.pop(root_descriptor["digest"].split(":", 1)[1])
    if corrupt:
        blobs[layer_descriptor["digest"].split(":", 1)[1]] = b"changed-layer"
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
        self.blobs = []
        self.manifests = []

    def ensure_blob(self, digest, path):
        self.blobs.append((digest, hashlib.sha256(path.read_bytes()).hexdigest()))

    def put_manifest(self, reference, body, media_type, digest):
        if "sha256:" + hashlib.sha256(body).hexdigest() != digest:
            raise AssertionError("manifest body does not match requested digest")
        self.manifests.append((reference, media_type, digest))


class PromotionContract(unittest.TestCase):
    def test_exact_root_is_promoted_to_every_tag(self):
        for wrapped in (True, False):
            with self.subTest(wrapped=wrapped), tempfile.TemporaryDirectory() as temporary:
                archive_path = Path(temporary) / "image.oci.tar"
                expected = fixture(archive_path, wrapped=wrapped)
                registry = FakeRegistry()
                with promoter.OCIArchive(archive_path, expected) as archive:
                    promoter.promote(archive, registry, expected, ["1.2.3", "latest"])
                self.assertEqual([item[0] for item in registry.manifests[-2:]],
                                 ["1.2.3", "latest"])
                self.assertTrue(all(item[2] == expected for item in registry.manifests[-2:]))
                self.assertEqual(len(registry.blobs), 2)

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
            self.assertIn(".oci.tar", body, job)
            self.assertIn(".digest", body, job)


if __name__ == "__main__":
    unittest.main()
