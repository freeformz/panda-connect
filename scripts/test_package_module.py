"""Exercise the real module build after npm --prefix ui ci."""

import hashlib
import json
import os
import re
import subprocess
import tarfile
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BINARY = "panda-connect_linux_arm64"
MANIFEST = (ROOT / "cmd/panda-connect-module/module.yaml").read_text()
VERSION = re.search(r"^version:\s*(\S+)$", MANIFEST, re.MULTILINE)[1]
UI = ["ui/index.js", "ui/page.js", "ui/camera-view.js", "ui/dispatch-view.js", "ui/job-plate.js", "ui/plates.js", "ui/reader.js", "ui/upload.js", "ui/camera.js", "ui/controls.js", "ui/dispatch.js", "ui/locales/en.json", "ui/locales/de.json"]


class PackageModuleTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.out = Path(tmp.name) / "module output"
        self.release = self.out / "panda-connect"
        self.archive = self.out / f"panda-connect-{VERSION}.tar.gz"

    def package(self, refuse=False):
        result = subprocess.run(
            [ROOT / "scripts/package-module.sh"], env=dict(os.environ, OUT_DIR=str(self.out)),
            capture_output=True, text=True,
        )
        if refuse:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("refusing", result.stderr)
        else:
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_reproducible_release(self):
        self.package()
        first = self.archive.read_bytes()
        self.package()
        self.assertEqual(self.archive.read_bytes(), first)
        payload = sorted(["module.yaml", BINARY, *UI])
        files = sorted(["checksums.txt", *payload])
        actual = sorted(str(p.relative_to(self.release)) for p in self.release.rglob("*") if p.is_file())
        self.assertEqual(actual, files)
        for name in UI:
            self.assertEqual((self.release / name).read_bytes(), (ROOT / "ui/dist" / name).read_bytes())
        # Stock beta.4 versions the entry URL only. Its relative imports need their own cache keys on upgrade.
        ui = self.release / "ui"
        for parent, child in [("index.js", "page.js"), ("index.js", "camera-view.js"),
                              ("page.js", "reader.js"), ("page.js", "upload.js"), ("page.js", "camera.js"),
                              ("page.js", "controls.js"), ("page.js", "dispatch.js"), ("page.js", "dispatch-view.js"),
                              ("dispatch-view.js", "dispatch.js"), ("dispatch.js", "controls.js"),
                              ("camera-view.js", "camera.js"),
                              ("index.js", "plates.js"), ("index.js", "job-plate.js"), ("plates.js", "dispatch.js")]:
            version = hashlib.sha256((ui / child).read_bytes()).hexdigest()
            self.assertIn(f"from './{child}?v={version}'", (ui / parent).read_text())
        english, german = (json.loads((ui / "locales" / f"{lang}.json").read_bytes()) for lang in ("en", "de"))
        self.assertEqual(english.keys(), german.keys())
        checksums = "".join(
            f"{hashlib.sha256((self.release / name).read_bytes()).hexdigest()}  {name}\n" for name in payload
        )
        self.assertEqual((self.release / "checksums.txt").read_text(), checksums)
        with tarfile.open(self.archive) as tar:
            self.assertEqual(tar.getnames(), files)
            for item in tar:
                self.assertTrue(item.isfile())
                self.assertEqual((item.uid, item.gid, item.mtime), (0, 0, 0))
                self.assertEqual(item.mode, 0o755 if item.name == BINARY else 0o644)
                self.assertEqual(tar.extractfile(item).read(), (self.release / item.name).read_bytes())

    def test_preserve_unrelated_entries(self):
        locales = self.release / "ui/locales"
        locales.mkdir(parents=True)
        unrelated = locales / ".keep"
        unrelated.write_text("keep")
        self.package(refuse=True)
        self.assertEqual(unrelated.read_text(), "keep")
        unrelated.unlink()
        for path in (locales / "en.json", locales, self.release / "ui", self.release, self.archive):
            if path.is_dir():
                path.rmdir()
            path.symlink_to(self.out / "missing")
            self.package(refuse=True)
            self.assertTrue(path.is_symlink())
            path.unlink()
        self.assertEqual(list(self.out.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
