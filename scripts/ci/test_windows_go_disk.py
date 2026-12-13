import base64
import tempfile
import unittest
from pathlib import Path

from windows_go_disk import IMAGE_SCRIPT, WORKFLOW, find_disk

REPO = "superfly/flyctl"
EXACT = "windows-go-disk-v2-x64-" + "a" * 64
PREVIOUS = "windows-go-disk-v2-x64-" + "b" * 64


class DiskTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / "go.mod").write_text("go 1.27.3\nrequire example.org/lib v1.1.0\n")
        (self.root / IMAGE_SCRIPT).parent.mkdir(parents=True)
        (self.root / IMAGE_SCRIPT).write_bytes(b"image script\r\n")
        self.run_info = dict(id=42, path=WORKFLOW, event="push", conclusion="success",
                             head_branch="master", head_repository={"full_name": REPO}, head_sha="abc")
        self.mod = "go 1.27.3\nrequire example.org/lib v1.0.0\n"
        self.exact = []
        self.previous = [{"name": PREVIOUS, "expired": False}]

    def api(self, path):
        if path == f"actions/artifacts?name={EXACT}&per_page=50":
            return {"artifacts": self.exact}
        if path == "actions/runs/41":
            return self.run_info | {"id": 41, "event": "pull_request"}
        if path == "actions/runs/42":
            return self.run_info
        if path.startswith("actions/workflows/windows-go-image.yml/runs?"):
            return {"workflow_runs": [self.run_info]}
        if path == "actions/runs/42/artifacts?per_page=100":
            return {"artifacts": self.previous}
        files = {"contents/go.mod?ref=abc": self.mod, f"contents/{IMAGE_SCRIPT}?ref=abc": "image script\n"}
        return {"content": base64.b64encode(files[path].encode()).decode()}

    def select(self):
        return find_disk(REPO, EXACT, self.api, self.root)

    def test_exact_first(self):
        self.exact = [dict(name=EXACT, expired=False, workflow_run=self.run_info)]
        self.assertEqual(self.select(), (42, EXACT))
        self.exact[0]["expired"] = True
        self.assertEqual(self.select(), (42, PREVIOUS))

    def test_only_trusted_master_images(self):
        self.run_info["event"] = "schedule"
        self.assertEqual(self.select(), (42, PREVIOUS))
        trusted = self.run_info
        for change in (dict(event="pull_request"), dict(event="workflow_dispatch"),
                       dict(head_branch="feature"), dict(path="other.yml"),
                       dict(conclusion="failure"), dict(head_repository={"full_name": "fork/flyctl"})):
            with self.subTest(change=change):
                self.run_info = trusted | change
                self.exact = [dict(name=EXACT, expired=False, workflow_run=self.run_info)]
                self.assertIsNone(self.select())

    def test_untrusted_exact_does_not_hide_compatible_disk(self):
        self.exact = [dict(name=EXACT, expired=False, workflow_run={"id": 41, "head_branch": "master"})]
        self.assertEqual(self.select(), (42, PREVIOUS))

    def test_incompatible_producer(self):
        self.mod = "go 1.28.0"
        self.assertIsNone(self.select())

    def test_incompatible_inputs(self):
        for mod in ("go 1.27.2", "go 1.27", "go 1.27.3\ntoolchain go1.28.0"):
            (self.root / "go.mod").write_text(mod)
            self.assertIsNone(self.select())
        (self.root / "go.mod").write_text(self.mod)
        (self.root / IMAGE_SCRIPT).write_text("new image script")
        self.assertIsNone(self.select())

    def test_no_usable_disk(self):
        self.previous = [dict(name=PREVIOUS, expired=True), dict(name="other", expired=False)]
        self.assertIsNone(self.select())


if __name__ == "__main__":
    unittest.main()
