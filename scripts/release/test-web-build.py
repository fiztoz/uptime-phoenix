"""A failed or incomplete web build must stop the image and release builds."""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
INDEX = '<script type="module">import("/_app/immutable/entry/start.js");</script>'


class WebBuild(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.web = Path(folder.name) / "web"
        self.write("package.json", '{"type": "module"}')
        self.write("project.inlang/settings.json", '{"languageTags": ["en", "th"]}')
        self.write("messages/en.json", '{"hello": "Hello", "bye": "Goodbye", "old": "Unused", "count": "{n} checks"}')
        self.write("messages/th.json", '{"hello": "สวัสดี", "bye": "ลาก่อน", "old": "ไม่ใช้", "count": "{n} ครั้ง"}')

    def write(self, name, text):
        path = self.web / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)

    def built(self, *texts):
        """A complete build leaves out a text that no page shows."""
        self.write("dist/index.html", INDEX)
        self.write("dist/_app/immutable/entry/start.js", "")
        self.write("dist/_app/immutable/chunks/a.js", ";".join(
            "`%s`" % text for text in texts or ("Hello", "Goodbye", "สวัสดี", r"\u0e25\u0e32\u0e01\u0e48\u0e2d\u0e19")))

    def check(self):
        return subprocess.run(["node", str(ROOT / "web/scripts/check-build.mjs")],
                              cwd=self.web, text=True, capture_output=True, check=False)

    def refused(self, reason):
        result = self.check()
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn(reason, result.stderr)

    def test_complete_build(self):
        self.built()
        result = self.check()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_messages_not_compiled(self):
        self.built("no texts")  # A plugin of the compiler did not load.
        self.refused('only 0 of 3 texts for "en" are in the scripts')
        self.refused('only 0 of 3 texts for "th" are in the scripts')

    def test_one_language_not_compiled(self):
        self.built("Hello", "Goodbye", "สวัสดี")
        self.refused('only 1 of 3 texts for "th" are in the scripts')

    def test_page_without_its_scripts(self):
        self.built()
        shutil.rmtree(self.web / "dist/_app")
        self.refused("dist/_app/immutable/entry/start.js is missing")
        self.write("dist/index.html", "<title>phoenix</title>")
        self.refused("dist/index.html loads no scripts")
        (self.web / "dist/index.html").unlink()
        self.refused("dist/index.html is missing")

    def test_every_web_build_is_checked(self):
        scripts = json.loads((ROOT / "web/package.json").read_text())["scripts"]
        self.assertEqual(scripts["build"], "vite build && node scripts/check-build.mjs")

    def test_image_build_stops_with_the_web_build(self):
        bin_dir = self.web.parent / "bin"
        bin_dir.mkdir()
        cases = {
            "fails": ("exit 1", False),
            "writes nothing": ("exit 0", False),
            "works": ("mkdir -p dist && touch dist/index.html", True),
        }
        for name in ("Dockerfile", "Dockerfile.split"):
            stage = (ROOT / name).read_text().split(" AS web-from-source\n")[1].split("\nFROM ")[0]
            command = re.search(r"^RUN (.*npm run build.*)$", stage, re.M)[1]
            for case, (npm, want) in cases.items():
                with self.subTest(file=name, npm=case):
                    self.built()  # An older build in the context.
                    (bin_dir / "npm").write_text("#!/bin/sh\n%s\n" % npm)
                    (bin_dir / "npm").chmod(0o755)
                    result = subprocess.run(["sh", "-c", command], cwd=self.web, check=False, capture_output=True,
                                            env={**os.environ, "PATH": "%s:%s" % (bin_dir, os.environ["PATH"])})
                    self.assertEqual(result.returncode == 0, want)


if __name__ == "__main__":
    unittest.main()
