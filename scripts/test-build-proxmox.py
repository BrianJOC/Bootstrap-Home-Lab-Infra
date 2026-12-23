"""Offline checks for the reviewed allocation -> Proxmox media boundary."""
import base64
from contextlib import contextmanager
import hashlib
import importlib.util
import io
import ipaddress
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path
import tempfile
import tomllib
import unittest
from unittest.mock import patch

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
        self.network = {"lab_subnet": "192.0.2.0/24", "lab_gateway": "192.0.2.1",
                        "dns_server": "192.0.2.10", "maas_dhcp_enabled": False}
        self.machine = {
            "system_id": "abc123", "hostname": "pve01", "architecture": "amd64/generic",
            "commissioning_status_name": "Passed", "status_name": "Allocated",
            "boot_interface": {"id": 42, "type": "physical", "mac_address": "52:54:00:aa:19:02",
                               "links": [{"mode": "static", "ip_address": "192.0.2.72",
                                          "subnet": {"cidr": "192.0.2.0/24"}}]},
            "interface_set": [{"id": 42, "type": "physical", "mac_address": "52:54:00:aa:19:02"}],
            "blockdevice_set": [{"type": "physical", "serial": "DEMO-001"}],
        }

        self.inventory = self.path.with_name("machine.json")
        self.variables = self.path.with_name("bootstrap-maas.tfvars.json")
        self.key = self.path.with_suffix(".pub")
        self.source = self.path.with_name("source.iso")
        self.output = self.path.with_name("out.iso")
        self.inventory.write_text(json.dumps(self.machine))
        self.variables.write_text(json.dumps(self.network))
        wire = b"\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20" + bytes(range(32))
        self.key.write_text("ssh-ed25519 " + base64.b64encode(wire).decode() + " fixture\n")
        self.source.write_bytes(b"synthetic ISO")

    def invoke(self, *options, network=True, password_hash="$6$test$" + "a"*86):
        args = [spec.origin, self.path, self.inventory, self.key, self.source, self.output]
        if network:
            args.extend(["--network", self.variables])
        args.extend(options)
        old = os.umask(0o022)
        try:
            with patch.object(sys, "argv", list(map(str, args))), \
                    patch.object(sys, "stdin", io.StringIO(password_hash + "\n")), \
                    patch.object(sys, "stdout", io.StringIO()):
                media.main()
        finally:
            os.umask(old)

    def test_requires_independent_network(self):
        with patch.object(media, "build") as build, patch.object(sys, "stderr", io.StringIO()):
            with self.assertRaises(SystemExit):
                self.invoke(network=False)
            with self.assertRaisesRegex(ValueError, "independent"):
                self.invoke("--network", self.variables)
            with self.assertRaisesRegex(ValueError, "independent"):
                self.invoke("--network", self.inventory, network=False)
            build.assert_not_called()

    def test_ambiguous_boot_link(self):
        links = self.machine["boot_interface"]["links"]
        for ip in ("192.0.2.72", "192.0.2.73"):
            links[1:] = [links[0] | {"ip_address": ip}]
            with self.subTest(ip=ip), self.assertRaises(ValueError):
                media.check(self.profile, self.machine, self.network)

    def test_consistent_boot_links_allow_build(self):
        boot = self.machine["boot_interface"]
        primary, = self.machine["interface_set"]
        static, = boot["links"]
        subnet = {"cidr": "2001:db8::/64"}
        v6 = {"mode": "static", "ip_address": "2001:db8::1", "subnet": subnet}
        other = primary | {"id": 43, "mac_address": "52:54:00:aa:19:03", "links": [{"mode": "dhcp"}]}
        for row in (primary, boot, primary | {"links": [v6, static]}):
            for mode in ("auto", "dhcp"):
                nic = boot | {"links": [static, {"mode": mode, "subnet": subnet}]}
                machine = self.machine | {"boot_interface": nic, "interface_set": [other, row]}
                self.inventory.write_text(json.dumps(machine))
                with self.subTest(row=row, mode=mode), patch.object(media, "build") as build:
                    self.invoke()
                    build.assert_called_once()
                    self.assertEqual(tomllib.loads(build.call_args.args[2])["network"]["cidr"], "192.0.2.72/24")

    def test_conflicting_or_malformed_boot_links_stop_before_build(self):
        boot = self.machine["boot_interface"]
        static, = boot["links"]
        cases = [None, {}, [], [static, static], [static | {"ip_address": "192.0.2.73"}],
                 [static | {"subnet": {"cidr": "192.0.2.0/25"}}]]
        extra = [None, {}, "static", {"mode": "static"}, {"mode": "unknown"},
                 static | {"ip_address": "sensitive-marker"}, static | {"ip_address": 42},
                 static | {"subnet": None}, static | {"subnet": {"cidr": None}},
                 static | {"ip_address": "2001:db8::1"}]
        for mode in ("auto", "dhcp"):
            extra.extend([{"mode": mode}, {"mode": mode, "subnet": static["subnet"]},
                          static | {"mode": mode, "subnet": {"cidr": "2001:db8::/64"}}])
        for links in cases + [[static, link] for link in extra]:
            changed = boot | {"links": links}
            for nic, row in ((boot, changed), (changed, boot)):
                machine = self.machine | {"boot_interface": nic, "interface_set": [row]}
                self.inventory.write_text(json.dumps(machine))
                with self.subTest(boot_changed=nic is changed, links=links), patch.object(media, "build") as build:
                    with self.assertRaises(media.ReviewError) as error:
                        self.invoke()
                    self.assertNotIn("sensitive-marker", str(error.exception))
                    build.assert_not_called()
                    self.assertFalse(self.output.exists())

    def test_invalid_installer_email_stops_before_build(self):
        for email in ("bad\x01@lab.test", "bad@lab.\x7f", "bad😀@lab.test", "a b@lab.test", "a@b@lab.test"):
            self.path.write_text(media.yaml.safe_dump(self.profile | {"email": email}))
            with self.subTest(email=email), patch.object(media, "build") as build:
                with self.assertRaisesRegex(media.ReviewError, "invalid contact address"):
                    self.invoke()
                build.assert_not_called()
                self.assertFalse(self.output.exists())

    def test_physical_boot_allows_inherited_virtual_macs(self):
        boot = self.machine["boot_interface"] | {"mac_address": "52-54-00-AA-19-02"}
        primary, = self.machine["interface_set"]
        rows = [primary | {"mac_address": "5254.00aa.1902", "system_id": "abc123"},
                primary | {"id": 43, "mac_address": "52:54:00:aa:19:03"}]
        rows.extend(primary | {"id": i, "type": kind}
                    for i, kind in enumerate(("vlan", "bridge", "bond"), 44))
        for order in (rows, rows[::-1]):
            self.inventory.write_text(json.dumps(self.machine | {"boot_interface": boot, "interface_set": order}))
            with self.subTest(order=order), patch.object(media, "build") as build:
                self.invoke()
                build.assert_called_once()
                answer = tomllib.loads(build.call_args.args[2])
                self.assertEqual(answer["network"]["filter"], {"ID_NET_NAME_MAC": "*525400aa1902"})

    def test_invalid_boot_ownership_stops_before_build(self):
        boot = self.machine["boot_interface"]
        primary, = self.machine["interface_set"]
        second = primary | {"id": 43}
        other = primary | {"mac_address": "52:54:00:aa:19:03"}
        virtual = second | {"type": "bridge"}
        cases = [{"boot_interface": None}, {"boot_interface": boot | {"type": "vlan"}},
                 {"boot_interface": boot | {"system_id": "other"}},
                 {"boot_interface": boot | {"mac_address": "52:54-00:aa:19:02"}}]
        cases.extend({"boot_interface": boot | {"id": value}, "interface_set": [primary | {"id": value}]}
                     for value in (None, True, 0, -1, "42", 42.0, 2**63))
        cases.extend({"boot_interface": {k: v for k, v in boot.items() if k != field}}
                     for field in primary)
        cases.extend({"interface_set": rows} for rows in
                     (None, {}, [], [second], [virtual], [virtual, other], [primary | {"type": "bridge"}],
                      [primary | {"system_id": "other"}]))
        invalid = [None, {}, primary, other, primary | {"type": "vlan"}, second,
                   second | {"mac_address": "52-54-00-AA-19-02"},
                   second | {"mac_address": "5254.00aa.1902"},
                   second | {"type": "unknown"}, virtual | {"system_id": "other"},
                   virtual | {"mac_address": "sensitive-marker"}, virtual | {"mac_address": None}]
        invalid.extend(virtual | {"id": value} for value in (None, False, 0, -1, "43", 43.0))
        invalid.extend({k: v for k, v in virtual.items() if k != field} for field in primary)
        for row in invalid:
            cases.extend([{"interface_set": [row, primary]}, {"interface_set": [primary, row]}])
        for change in cases:
            self.inventory.write_text(json.dumps(self.machine | change))
            with self.subTest(change=change), patch.object(media, "build") as build:
                with self.assertRaises(media.ReviewError) as error:
                    self.invoke()
                self.assertNotIn("sensitive-marker", str(error.exception))
                build.assert_not_called()
                self.assertFalse(self.output.exists())

    def write_matching_network(self, address, gateway, dns):
        ip = ipaddress.IPv4Interface(address)
        self.path.write_text(media.yaml.safe_dump(self.profile | {
            "address": address, "gateway": gateway, "technitium": dns}))
        self.variables.write_text(json.dumps(self.network | {
            "lab_subnet": str(ip.network), "lab_gateway": gateway, "dns_server": dns}))
        link, = self.machine["boot_interface"]["links"]
        link.update(ip_address=str(ip.ip), subnet={"cidr": str(ip.network)})
        self.inventory.write_text(json.dumps(self.machine))

    def test_unusable_matching_network_stops_before_build(self):
        cases = [
            ("192.0.2.72/24", "192.0.2.72", "192.0.2.10"),
            ("192.0.2.72/24", "192.0.2.1", "192.0.2.72"),
            ("192.0.2.72/24", "192.0.2.1", "192.0.2.1"),
            ("169.254.1.72/15", "169.255.1.1", "10.0.0.10"),
            ("169.255.1.72/15", "169.254.1.1", "10.0.0.10"),
        ]
        for dns in ("0.0.0.0", "0.1.2.3", "127.0.0.2", "169.254.1.10", "224.0.0.1",
                    "240.0.0.1", "255.255.255.255", "192.0.2.0", "192.0.2.255"):
            cases.append(("192.0.2.72/24", "192.0.2.1", dns))
        for address, gateway, dns in cases:
            self.write_matching_network(address, gateway, dns)
            with self.subTest(address=address, gateway=gateway, dns=dns), patch.object(media, "build") as build:
                with self.assertRaisesRegex(media.ReviewError, "invalid management IP, gateway or resolver"):
                    self.invoke()
                build.assert_not_called()
                self.assertFalse(self.output.exists())

    def test_matching_private_network_allows_off_subnet_technitium(self):
        self.write_matching_network("10.0.0.72/24", "10.0.0.1", "172.16.1.10")
        with patch.object(media, "build") as build:
            self.invoke()
            build.assert_called_once()
            network = tomllib.loads(build.call_args.args[2])["network"]
            self.assertEqual(network["cidr"], "10.0.0.72/24")
            self.assertEqual(network["gateway"], "10.0.0.1")
            self.assertEqual(network["dns"], "172.16.1.10")

    def test_network_mismatch_stops_before_build(self):
        with patch.object(media, "build") as build:
            for field, wrong in (("lab_gateway", "192.0.2.2"), ("dns_server", "192.0.2.11"),
                                 ("lab_subnet", "192.0.2.0/25")):
                values = self.network.copy()
                del values[field]
                for document in (values, values | {field: wrong}):
                    self.variables.write_text(json.dumps(document))
                    with self.subTest(field=field), self.assertRaises(ValueError):
                        self.invoke()
            build.assert_not_called()
            self.assertFalse(self.output.exists())

    def test_rejects_ambiguous_json(self):
        for path, field in ((self.variables, "lab_gateway"), (self.inventory, "ip_address")):
            original = path.read_text()
            key = json.dumps(field) + ":"
            path.write_text(original.replace(key, key + ' "wrong", ' + key))
            with self.subTest(field=field), patch.object(media, "build") as build:
                with self.assertRaisesRegex(ValueError, "duplicate"):
                    self.invoke()
                build.assert_not_called()
            path.write_text(original)

    def test_wrong_allocation_stops_before_build(self):
        nic = self.machine["boot_interface"]
        link = nic["links"][0]
        wrong_links = [link | {"ip_address": "192.0.2.73"}, link | {"mode": "auto"},
                       link | {"subnet": {"cidr": "192.0.2.0/25"}}]
        cases = [{"boot_interface": nic | {"links": [bad]}} for bad in wrong_links]
        cases += [{"system_id": "different"}, {"hostname": "pve02"}, {"status_name": "Ready"},
                  {"boot_interface": nic | {"mac_address": "52:54:00:aa:19:03"}, "interface_set": [nic]},
                  {"blockdevice_set": [{"type": "virtual", "serial": "DEMO-001"}]}]
        with patch.object(media, "build") as build:
            for change in cases:
                self.inventory.write_text(json.dumps(self.machine | change))
                with self.subTest(field=list(change)), self.assertRaises(ValueError):
                    self.invoke()
            build.assert_not_called()
            self.assertFalse(self.output.exists())

    def test_incomplete_or_ambiguous_disks_stop_before_build(self):
        target, = self.machine["blockdevice_set"]
        invalid = [None, {"serial": target["serial"]}, target | {"type": None},
                   {"type": "sensitive-marker", "serial": "OTHER"}, {"type": "physical"},
                   target, target | {"type": "virtual"}, {"type": "virtual", "serial": " DEMO-001 "},
                   {"type": "virtual", "serial": 42}]
        invalid.extend(target | {"serial": value} for value in (None, "", "  ", 123, "DEMO-001 "))
        other = target | {"serial": "OTHER"}
        for rows in [[extra] for extra in invalid] + [[other, other]]:
            for devices in ([*rows, target], [target, *rows]):
                self.inventory.write_text(json.dumps(self.machine | {"blockdevice_set": devices}))
                with self.subTest(devices=devices), patch.object(media, "build") as build:
                    with self.assertRaises(media.ReviewError) as error:
                        self.invoke()
                    self.assertNotIn("sensitive-marker", str(error.exception))
                    self.assertNotIn(target["serial"], str(error.exception))
                    build.assert_not_called()
                    self.assertFalse(self.output.exists())

    def test_other_physical_and_virtual_devices_allow_build(self):
        target, = self.machine["blockdevice_set"]
        devices = [target, {"type": "physical", "serial": "OTHER"},
                   {"type": "virtual"}, {"type": "virtual", "serial": None}]
        for order in (devices, devices[::-1]):
            self.inventory.write_text(json.dumps(self.machine | {"blockdevice_set": order}))
            with self.subTest(devices=order), patch.object(media, "build") as build:
                self.invoke()
                build.assert_called_once()

    def test_missing_inventory_stops_before_build(self):
        with patch.object(media, "build") as build:
            for field in self.machine:
                data = self.machine.copy()
                del data[field]
                self.inventory.write_text(json.dumps(data))
                with self.subTest(field=field), self.assertRaises((ValueError, KeyError)):
                    self.invoke()
            build.assert_not_called()
            self.assertFalse(self.output.exists())

    def test_malformed_link_diagnostic_is_redacted(self):
        self.machine["boot_interface"]["links"][0]["ip_address"] = "sensitive-marker"
        self.inventory.write_text(json.dumps(self.machine))
        result = subprocess.run([sys.executable, "-B", spec.origin, self.path, self.inventory, self.key,
                                 self.source, self.output, "--network", self.variables],
                                input="", text=True, capture_output=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertNotIn("sensitive-marker", result.stderr)
        self.assertNotIn("Traceback", result.stderr)
        self.assertFalse(self.output.exists())

    def test_rejects_bad_credentials(self):
        with patch.object(media, "build") as build:
            with self.assertRaisesRegex(ValueError, "SHA-512"):
                self.invoke(password_hash="plaintext")
            for invalid in ("ssh-ed25519 malformed", "ssh-rsa other", self.key.read_text() * 2):
                self.key.write_text(invalid)
                with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                    self.invoke()
            build.assert_not_called()

    def test_private_construction(self):
        self.machine["blockdevice_set"].append({"type": "physical", "serial": "DEMO-002"})
        self.inventory.write_text(json.dumps(self.machine))
        self.assertEqual(media.IMAGE, "proxmox-ve_9.3-1.iso")
        self.assertEqual(media.SHA256, "cc4fc97b9ac3a5712ad5b665195753571923a18e11f5c2ebb113fdc29a50bd36")
        digest = hashlib.sha256(self.source.read_bytes()).hexdigest()
        run = subprocess.run

        def simulate_iso(command, **kwargs):
            if command[0] != "xorriso":
                return run(command, **kwargs)
            iso = command[command.index("-dev") + 1]
            self.assertEqual(iso.parent.stat().st_mode & 0o777, 0o700)
            mapped = {command[i+2]: command[i+1] for i, opt in enumerate(command) if opt == "-map"}
            for path in mapped.values():
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            answer = tomllib.loads(mapped["/answer.toml"].read_text())
            self.assertEqual(answer["network"]["cidr"], self.profile["address"])
            self.assertEqual(answer["global"]["root-ssh-keys"], [self.key.read_text().split(" fixture")[0]])
            if serial:
                self.assertEqual(answer["first-boot"], {"source": "from-iso"})
                self.assertEqual(mapped["/proxmox-first-boot"].read_text(),
                                 "#!/bin/sh\ncat /etc/ssh/ssh_host_ed25519_key.pub > /dev/ttyS0\n")
            else:
                self.assertNotIn("first-boot", answer)
                self.assertNotIn("/proxmox-first-boot", mapped)
            iso.write_bytes(b"prepared")

        with patch.object(media, "SHA256", digest), \
                patch.object(subprocess, "check_output", return_value="-volume_date uuid 2026121900000000"), \
                patch.object(subprocess, "run", side_effect=simulate_iso):
            for serial in (False, True):
                self.output = self.path.with_name(f"serial-{serial}.iso")
                self.invoke(*(["--lab-serial"] if serial else []))
                self.assertEqual(self.output.read_bytes(), b"prepared")
                self.assertEqual(self.output.stat().st_mode & 0o777, 0o600)
            self.assertEqual(self.source.read_bytes(), b"synthetic ISO")

    @contextmanager
    def synthetic_build(self):
        run = subprocess.run

        def simulate_iso(command, **kwargs):
            if command[0] != "xorriso":
                return run(command, **kwargs)
            iso = command[command.index("-dev") + 1]
            iso.write_bytes(b"prepared")

        digest = hashlib.sha256(self.source.read_bytes()).hexdigest()
        with patch.object(media, "SHA256", digest), \
                patch.object(subprocess, "check_output", return_value="-volume_date uuid 2026121900000000"), \
                patch.object(subprocess, "run", side_effect=simulate_iso), \
                patch.object(sys, "stderr", io.StringIO()) as errors:
            yield errors

    def test_answer_cleanup_failure_prevents_publication(self):
        before = set(self.output.parent.iterdir())
        with self.synthetic_build(), patch.object(os, "link", wraps=os.link) as link, \
                patch.object(tempfile.TemporaryDirectory, "cleanup", side_effect=OSError("fixture")):
            with self.assertRaises(OSError):
                self.invoke()
            link.assert_not_called()
        self.assertEqual(set(self.output.parent.iterdir()), before)

    def test_persistent_cleanup_failure_warns_about_private_residue(self):
        with self.synthetic_build() as errors, \
                patch.object(shutil, "rmtree", side_effect=OSError("sensitive-marker")), \
                self.assertRaises(OSError):
            self.invoke()
        self.assertFalse(self.output.exists())
        answer, = self.output.parent.rglob("answer.toml")
        self.assertEqual(answer.stat().st_mode & 0o777, 0o600)
        self.assertEqual(answer.parent.stat().st_mode & 0o777, 0o700)
        self.assertIn("private", errors.getvalue())
        self.assertNotIn("sensitive-marker", errors.getvalue())
        self.assertNotIn("$6$", errors.getvalue())

    def test_racing_destination_preserved(self):
        link = os.link
        before = set(self.output.parent.iterdir())

        def race(source, destination):
            self.assertFalse(list(destination.parent.rglob("answer.toml")))
            destination.write_bytes(b"other build")
            link(source, destination)

        with self.synthetic_build(), patch.object(os, "link", side_effect=race), \
                self.assertRaises(FileExistsError):
            self.invoke()
        self.assertEqual(self.output.read_bytes(), b"other build")
        self.assertEqual(set(self.output.parent.iterdir()), before | {self.output})

    def test_stage_cleanup_warning_preserves_result(self):
        rmtree = shutil.rmtree
        link = os.link

        def fail_stage_cleanup(path, *args, **kwargs):
            if self.output.exists():
                raise OSError("sensitive-marker")
            return rmtree(path, *args, **kwargs)

        def collide(source, destination):
            destination.write_bytes(b"other build")
            link(source, destination)

        for collision in (False, True):
            self.output = self.path.with_name(f"collision-{collision}.iso")
            with self.subTest(collision=collision), self.synthetic_build() as errors, \
                    patch.object(shutil, "rmtree", side_effect=fail_stage_cleanup):
                if collision:
                    with patch.object(os, "link", side_effect=collide), self.assertRaises(FileExistsError):
                        self.invoke()
                    self.assertEqual(self.output.read_bytes(), b"other build")
                else:
                    self.invoke()
                    self.assertEqual(self.output.read_bytes(), b"prepared")
                    self.assertEqual(self.output.stat().st_mode & 0o777, 0o600)
                self.assertIn("warning", errors.getvalue())
                self.assertIn("private", errors.getvalue())
                self.assertNotIn("sensitive-marker", errors.getvalue())
                self.assertNotIn("media build failed", errors.getvalue())
                self.assertFalse(list(self.output.parent.rglob("answer.toml")))

    def test_failed_status_after_publication_is_a_warning(self):
        with self.synthetic_build() as errors, \
                patch.object(media, "print", create=True, side_effect=BrokenPipeError("sensitive-marker")):
            self.invoke()
        self.assertEqual(self.output.read_bytes(), b"prepared")
        self.assertIn("warning", errors.getvalue())
        self.assertNotIn("sensitive-marker", errors.getvalue())

    def test_failed_write_publishes_nothing(self):
        digest = hashlib.sha256(self.source.read_bytes()).hexdigest()
        before = set(self.output.parent.iterdir())
        with patch.object(media, "SHA256", digest), \
                patch.object(subprocess, "check_output", return_value="-volume_date uuid 2026121900000000"), \
                patch.object(subprocess, "run", side_effect=subprocess.CalledProcessError(1, "xorriso")), \
                self.assertRaises(subprocess.CalledProcessError):
            media.build(self.source, self.output, "fixture", False)
        self.assertEqual(set(self.output.parent.iterdir()), before)

    def test_answer(self):
        media.check(self.profile, self.machine, self.network)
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
                media.check(self.profile | {key: value}, self.machine, self.network)

    def test_ineligible(self):
        for key, value in [("status_name", "Ready"), ("status_name", "Deployed"),
                           ("architecture", "arm64/generic"), ("commissioning_status_name", "Pending"),
                           ("blockdevice_set", self.machine["blockdevice_set"]*2)]:
            with self.subTest(field=key), self.assertRaises(ValueError):
                media.check(self.profile, self.machine | {key: value}, self.network)

    def test_strict_profile(self):
        for omitted in SAMPLE.splitlines(keepends=True):
            self.path.write_text(SAMPLE.replace(omitted, ""))
            with self.assertRaises(ValueError):
                media.profile(self.path)
        for body in (SAMPLE + "mac: x\n", SAMPLE + "root-password: test\n",
                     SAMPLE.replace("abc123", "[abc123]"), SAMPLE.replace("abc123", "!!int 1"),
                     SAMPLE.replace("pve/1", "pve/2"), SAMPLE + "---\nextra: document\n"):
            self.path.write_text(body)
            with self.assertRaises((ValueError, media.yaml.YAMLError)):
                media.profile(self.path)

    def test_no_plaintext(self):
        with self.assertRaises(ValueError):
            media.answer(self.profile, "ssh-ed25519 fixture", "plaintext")

    def test_dangling_output_symlink_stops_before_staging(self):
        missing = self.output.with_name("missing.iso")
        self.output.symlink_to(missing)
        with patch.object(shutil, "copyfile") as copy:
            with self.assertRaisesRegex(media.ReviewError, "new absolute ISO path"):
                self.invoke()
            copy.assert_not_called()
        self.assertEqual(self.output.readlink(), missing)
        self.assertFalse(missing.exists())

    def test_bad_digest_and_existing_destination(self):
        with self.assertRaisesRegex(ValueError, "absolute"):
            media.build(self.source, Path("relative.iso"), "", False)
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
