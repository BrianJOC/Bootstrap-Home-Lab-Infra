"""Check Stage 7 recovery and image readiness with a synthetic MAAS CLI."""
import importlib.util
import json
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import yaml

ROLE = Path(__file__).resolve().parents[2] / "ansible/roles/maas_install"
SPEC = importlib.util.spec_from_file_location("images", ROLE / "files/maas-image-ready.py")
images = importlib.util.module_from_spec(SPEC)
NOBLE = {"id": 16, "name": "ubuntu/noble", "architecture": "amd64/ga-24.04"}
SECOND = dict(NOBLE, id=17)
COMPLETE = {"complete": True}
PENDING = {"complete": False}


class ImageTests(unittest.TestCase):
    def setUp(self):
        SPEC.loader.exec_module(images)
        self.resources = [NOBLE]
        self.details = {16: dict(NOBLE, sets={"old": COMPLETE})}
        self.status = False
        self.imports = 0
        self.inspected = []
        fake = patch.object(images.subprocess, "run", side_effect=self.cli)
        self.run_cli = fake.start()
        self.addCleanup(fake.stop)

    def cli(self, args, **kwargs):
        self.assertEqual(args[:2], ["maas", "admin"])
        self.assertTrue(kwargs["check"])
        self.assertGreater(kwargs["timeout"], 0)
        if args[2:] == ["boot-resources", "read"]:
            value = self.resources
        elif args[2:4] == ["boot-resource", "read"]:
            self.inspected.append(int(args[4]))
            value = self.details[int(args[4])]
        elif args[2:] == ["boot-resources", "is-importing"]:
            value = self.status
        elif args[2:] == ["boot-resources", "import"]:
            self.imports += 1
            self.status = True
            value = None
        else:
            self.fail(args)
        if isinstance(value, Exception):
            raise value
        return subprocess.CompletedProcess(args, 0, stdout=json.dumps(value))

    def test_active_blocks_ready_even_with_complete_image(self):
        self.status = True
        self.assertEqual(images.reconcile("admin"), "pending")
        self.assertEqual(self.imports, 0)

    def test_interrupted_and_repeated_import(self):
        self.details[16]["sets"]["new"] = PENDING
        self.assertEqual(images.reconcile("admin"), "requested")
        self.assertEqual(images.reconcile("admin"), "pending")
        self.assertEqual(self.imports, 1)
        self.status = False
        self.assertEqual(images.reconcile("admin"), "requested")
        self.details[16]["sets"]["new"] = COMPLETE
        self.status = False
        for _ in range(2):
            self.assertEqual(images.reconcile("admin"), "ready")
        self.assertEqual(self.imports, 2)

    def test_all_matching_images(self):
        self.resources.append(SECOND)
        self.details[17] = dict(SECOND, sets={})
        self.assertEqual(images.reconcile("admin"), "requested")
        self.assertEqual(self.inspected, [16, 17])
        self.status = False
        self.details[17]["sets"] = {"new": COMPLETE}
        self.assertEqual(images.reconcile("admin"), "ready")
        self.assertEqual(self.imports, 1)

    def test_duplicate_ids_stop_after_list_read(self):
        jammy = dict(NOBLE, name="ubuntu/jammy")
        arm = dict(SECOND, architecture="arm64/ga-24.04")
        for rows in (
            [NOBLE, NOBLE],
            [NOBLE, jammy],
            [jammy, NOBLE],
            [jammy, jammy],
            [jammy, dict(jammy, architecture="arm64/ga-24.04")],
            [NOBLE, arm, arm],
        ):
            with self.subTest(rows=rows):
                self.resources = rows
                self.status = False
                self.run_cli.reset_mock()
                with self.assertRaises(ValueError):
                    images.reconcile("admin")
                self.assertEqual(
                    [call.args[0] for call in self.run_cli.call_args_list],
                    [["maas", "admin", "boot-resources", "read"]],
                )

    def test_absent_or_unrelated(self):
        for resources in ([], [dict(NOBLE, name="ubuntu/jammy")],
                          [dict(NOBLE, architecture="amd64/hwe-24.04")],
                          [dict(NOBLE, architecture="arm64/ga-24.04")]):
            self.resources = resources
            self.status = False
            self.assertEqual(images.reconcile("admin"), "requested")
        self.assertEqual(self.inspected, [])
        self.assertEqual(self.imports, 4)

    def test_unknown_or_unavailable_import_stops(self):
        for self.status in (None, 0, "false", {}, subprocess.CalledProcessError(1, "maas")):
            for self.resources in ([], [NOBLE]):
                with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                    images.reconcile("admin")
        self.assertEqual(self.imports, 0)

    def test_invalid_second_identity_stops_before_import(self):
        for row in (
            {"id": 17, "name": "ubuntu/noble"},
            {"id": 17, "architecture": "amd64/ga-24.04"},
            {"name": "ubuntu/jammy", "architecture": "arm64/generic"},
            dict(SECOND, name="ubuntu/jammy", id=0),
            dict(SECOND, name="ubuntu/jammy", id=True),
            dict(SECOND, name=" "),
            dict(SECOND, architecture=""),
            dict(SECOND, architecture="amd64/ga-24.04 "),
            dict(SECOND, architecture=None),
        ):
            with self.subTest(row=row):
                self.resources = [NOBLE, row]
                with self.assertRaises(ValueError):
                    images.reconcile("admin")
                self.assertEqual(self.imports, 0)

    def test_invalid_image_response_stops(self):
        for bad in ({"id": 17}, {"sets": []}, {"sets": {"new": {"complete": 1}}}):
            self.details[16] = dict(NOBLE, sets={"old": COMPLETE}) | bad
            with self.assertRaises(ValueError):
                images.reconcile("admin")
        self.assertEqual(self.imports, 0)


class WiringTests(unittest.TestCase):
    def test_role_uses_helper_and_records_only_new_imports(self):
        tasks = yaml.safe_load((ROLE / "tasks/images.yml").read_text())
        task = next(t for t in tasks if "ansible.builtin.script" in t)
        self.assertIn("maas-image-ready.py", str(task["ansible.builtin.script"]))
        self.assertEqual(task["changed_when"], f"{task['register']}.stdout | trim == 'requested'")


if __name__ == "__main__":
    unittest.main()
