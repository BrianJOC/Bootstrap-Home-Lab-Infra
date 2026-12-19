"""Offline checks for the reviewed allocation -> Proxmox media boundary."""
import importlib.util
from pathlib import Path
import tempfile
import tomllib
import unittest

spec = importlib.util.spec_from_file_location("media", Path(__file__).with_name("build-proxmox.py"))
media = importlib.util.module_from_spec(spec)
spec.loader.exec_module(media)

SAMPLE = """version: pve/1
system_id: abc123
fqdn: pve01.lab.test
mac: "52:54:00:aa:19:02"
disk_serial: DEMO-001
address: 192.0.2.72/24
gateway: 192.0.2.1
technitium: 192.0.2.10
email: operator@lab.test
"""


class MediaTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = Path(tmp.name) / "profile.yaml"
        self.path.write_text(SAMPLE)
        self.profile = media.profile(self.path)
        self.machine = {
            "system_id": "abc123", "hostname": "pve01", "architecture": "amd64/generic",
            "commissioning_status_name": "Passed", "status_name": "Allocated",
            "boot_interface": {"mac_address": "52:54:00:aa:19:02",
                               "links": [{"mode": "static", "ip_address": "192.0.2.72",
                                          "subnet": {"cidr": "192.0.2.0/24"}}]},
            "blockdevice_set": [{"type": "physical", "serial": "DEMO-001"}],
        }

    def test_answer(self):
        media.check(self.profile, self.machine)
        answer = tomllib.loads(media.answer(self.profile, "ssh-ed25519 fixture", "$6$test$" + "a"*86))
        self.assertEqual(answer["network"]["dns"], "192.0.2.10")
        self.assertEqual(answer["network"]["filter"], {"ID_NET_NAME_MAC": "*525400aa1902"})
        self.assertEqual(answer["disk-setup"]["filter"], {"ID_SERIAL_SHORT": "DEMO-001"})
        self.assertEqual(answer["global"]["reboot-mode"], "power-off")
        self.assertNotIn("root-password", answer["global"])

    def test_unreviewed_identity(self):
        for key, value in [("system_id", "wrong"), ("mac", "00:00:00:00:00:00"),
                           ("disk_serial", "*"), ("disk_serial", "DEMO-002"),
                           ("address", "192.0.2.71/24"), ("gateway", "192.0.3.1"),
                           ("technitium", "127.0.0.1"), ("fqdn", "other.lab.test")]:
            with self.subTest(field=key), self.assertRaises(ValueError):
                media.check(self.profile | {key: value}, self.machine)

    def test_ineligible(self):
        for key, value in [("status_name", "Ready"), ("status_name", "Deployed"),
                           ("architecture", "arm64/generic"), ("commissioning_status_name", "Pending"),
                           ("blockdevice_set", self.machine["blockdevice_set"]*2)]:
            with self.subTest(field=key), self.assertRaises(ValueError):
                media.check(self.profile, self.machine | {key: value})

    def test_strict_profile(self):
        for body in (SAMPLE + "mac: x\n", SAMPLE + "root-password: test\n",
                     SAMPLE.replace("pve/1", "pve/2"), SAMPLE + "---\nextra: document\n"):
            self.path.write_text(body)
            with self.assertRaises((ValueError, media.yaml.YAMLError)):
                media.profile(self.path)

    def test_no_plaintext(self):
        with self.assertRaises(ValueError):
            media.answer(self.profile, "ssh-ed25519 fixture", "plaintext")

    def test_bad_digest_and_existing_destination(self):
        output = self.path.with_suffix(".iso")
        with self.assertRaisesRegex(ValueError, "digest"):
            media.build(self.path, output, "", False)
        self.assertFalse(output.exists())
        output.write_text("preserved")
        with self.assertRaises(ValueError):
            media.build(self.path, output, "", False)
        self.assertEqual(output.read_text(), "preserved")


if __name__ == "__main__":
    unittest.main()
