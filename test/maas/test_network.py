"""Replay the Stage 7 interface check with synthetic ip -j -4 output."""
import json
from pathlib import Path
import subprocess
import sys
import unittest

import jinja2
import yaml


class NetworkTests(unittest.TestCase):
    def test_selected_address(self):
        tasks = Path(__file__).resolve().parents[2] / "ansible/roles/maas_install/tasks/main.yml"
        block = next(task["block"] for task in yaml.safe_load(tasks.read_text())
                     if task.get("when") == "maas_dhcp_enabled | bool")
        command = next(task["ansible.builtin.command"] for task in block
                       if "stdin" in task.get("ansible.builtin.command", {}))
        context = dict(lab_vlan_interface="eth0.17", lab_vlan_subnet="192.0.2.0/24",
                       dhcp_range_low="192.0.2.100", dhcp_range_high="192.0.2.199",
                       lab_gateway="192.0.2.1")
        argv = [jinja2.Template(arg, undefined=jinja2.StrictUndefined).render(context)
                for arg in command["argv"]]

        def address(host, prefix=24, **flags):
            return dict(family="inet", local=f"192.0.2.{host}", prefixlen=prefix, **flags)

        one = address(10)
        for name, rows, error in (
            ("one", [one], None),
            ("two", [one, address(11)], "ambiguous"),
            ("overlap", [one, address(101)], "overlap"),
            ("wrong prefix", [one, address(11, 25)], "subnet"),
            ("network", [address(0)], "subnet"),
            ("broadcast", [address(255)], "subnet"),
            ("tentative", [address(10, tentative=True)], "subnet"),
            ("deprecated", [address(10, deprecated=True)], "subnet"),
            ("failed", [address(10, dadfailed=True)], "subnet"),
            ("other subnet", [one, dict(one, local="198.51.100.10")], None),
        ):
            with self.subTest(name=name):
                link = dict(ifindex=3, ifname="eth0.17", flags=["UP", "LOWER_UP"], addr_info=rows)
                result = subprocess.run([sys.executable, *argv[1:]], input=json.dumps([link]),
                                        text=True, capture_output=True, check=False)
                self.assertEqual(result.returncode, int(error is not None), result.stderr)
                if error:
                    self.assertIn(error, result.stderr)


if __name__ == "__main__":
    unittest.main()
