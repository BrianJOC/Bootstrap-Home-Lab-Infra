"""DEC-001/006/007. Exercise the shipped guard without host privileges or networking."""
import errno
import importlib.util
import json
from pathlib import Path
import socket
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import jinja2
import yaml

ROLE = Path(__file__).resolve().parents[2] / "ansible/roles/maas_install"
SPEC = importlib.util.spec_from_file_location("guard", ROLE / "files/maas-dns-guard.py")
guard = importlib.util.module_from_spec(SPEC)


class WiringTests(unittest.TestCase):
    def test_lost_guard_during_health_wait_stops_supervisor(self):
        tasks = yaml.safe_load((ROLE / "tasks/verify.yml").read_text())
        blocks = [t for t in tasks if "maas_runtime_ready" in str(t.get("block", []))]
        self.assertEqual(len(blocks), 1)
        wait = next(t for t in blocks[0]["block"] if t.get("register") == "maas_runtime_ready")
        self.assertIn("DNS guard", wait["until"])
        self.assertIn("healthy", wait["until"])
        inhibit, fail = blocks[0]["rescue"]
        sequence = yaml.safe_load((ROLE / "tasks" / inhibit["ansible.builtin.include_tasks"]).read_text())
        stop = next(task for task in sequence if "ansible.builtin.systemd_service" in task)
        self.assertEqual(stop["ansible.builtin.systemd_service"],
                         {"name": "snap.maas.supervisor.service", "state": "stopped", "daemon_reload": True})
        self.assertIn("ansible.builtin.fail", fail)
        env = jinja2.Environment(undefined=jinja2.StrictUndefined)
        wait_for = env.compile_expression(wait["until"])
        failed = env.compile_expression(wait.get("failed_when", "maas_runtime_ready.rc != 0"))
        self.assertTrue(failed(maas_runtime_ready={"rc": 0, "stdout": "DNS guard"}))
        self.assertFalse(failed(maas_runtime_ready={"rc": 0, "stdout": "healthy"}))
        protect = env.compile_expression(blocks[0]["rescue"][0].get("when", "true"))
        for label in ("Technitium listeners", "Technitium A answers", "MAAS API", "rackd", "TFTP"):
            result = {"rc": 1, "stdout": label + "\r\n"}
            self.assertFalse(wait_for(maas_runtime_ready=result))
            self.assertFalse(protect(maas_runtime_ready=result))
        self.assertTrue(wait_for(maas_runtime_ready={"rc": 1, "stdout": "DNS guard\r\n"}))
        for result in ({}, {"stdout": "DNS guard"}, {"stdout": "unexpected"}):
            self.assertTrue(protect(maas_runtime_ready=result))

    def test_both_guard_failures_reinhibit_before_failure(self):
        tasks = yaml.safe_load((ROLE / "tasks/verify.yml").read_text())
        env = jinja2.Environment(undefined=jinja2.StrictUndefined)
        rescues = [t["rescue"] for t in tasks if "rescue" in t]
        self.assertEqual(len(rescues), 2)
        for index, (inhibit, fail) in enumerate(rescues):
            with self.subTest(index=index):
                self.assertIn("ansible.builtin.fail", fail)
                if index == 0:
                    self.assertNotIn("when", inhibit)
                self.assertEqual(inhibit["ansible.builtin.include_tasks"], "inhibit.yml")
                self.assertIs(inhibit["vars"]["maas_supervisor_exists"], True)
                directory, copy, stop, check = yaml.safe_load((ROLE / "tasks/inhibit.yml").read_text())
                dest = "/etc/systemd/system/snap.maas.supervisor.service.d/inhibit.conf"
                self.assertEqual(directory["ansible.builtin.file"]["path"], str(Path(dest).parent))
                self.assertEqual(copy["ansible.builtin.copy"]["dest"], dest)
                # Bootstrap can still have maas_already_installed=False after installation.
                context = dict(inhibit["vars"], maas_already_installed=False)
                content = env.from_string(copy["ansible.builtin.copy"]["content"]).render(context)
                self.assertIn("ConditionPathExists=!" + dest, content)
                self.assertIn("Requires=maas-dns-repair-blocked.target", content)
                self.assertEqual(stop["ansible.builtin.systemd_service"],
                                 {"name": "snap.maas.supervisor.service", "state": "stopped",
                                  "daemon_reload": True})
                self.assertEqual(check["ansible.builtin.script"], "maas-dns-guard.py blocked")
                for task in (directory, copy, stop, check):
                    self.assertTrue(env.compile_expression(task.get("when", "true"))(**context))
                    self.assertNotIn("ignore_errors", task)
                    self.assertNotIn("failed_when", task)

    def test_admin_queries_are_censored(self):
        tasks = yaml.safe_load((ROLE / "tasks/configure.yml").read_text())
        queries = [t for t in tasks if "maas apikey" in t.get("ansible.builtin.command", "")]
        self.assertEqual({t["register"] for t in queries}, {"maas_admin_check", "maas_api_key_result"})
        for query in queries:
            self.assertIs(query.get("no_log"), True)

    def test_supervisor_gets_enforcement_before_snap_install(self):
        tasks = [task.get("ansible.builtin.include_tasks") for task in self.startup_tasks(False)]
        self.assertLess(tasks.index("dns.yml"), tasks.index("install.yml"))
        dns = (ROLE / "tasks/dns.yml").read_text()
        self.assertIn("maas-dns-guard.py", dns)
        self.assertIn("ExecStartPre=/usr/local/sbin/maas-dns-guard attach", dns)

    def test_day_two_verifies_existing_snap_without_initialization(self):
        day_two = (ROLE / "tasks/reconcile.yml").read_text()
        self.assertIn("dns.yml", day_two)
        self.assertIn("verify.yml", day_two)
        self.assertNotIn("configure.yml", day_two)


    def test_stop_and_inhibit_before_install_until_loaded(self):
        tasks = yaml.safe_load((ROLE / "tasks/dns.yml").read_text())
        repair = next(t for t in tasks[0]["block"] if "block" in t and "maas_dns_state.rc" in t.get("when", ""))
        sequence = []
        for task in repair["block"]:
            if task.get("ansible.builtin.include_tasks") == "inhibit.yml":
                sequence.extend(yaml.safe_load((ROLE / "tasks/inhibit.yml").read_text()))
            else:
                sequence.append(task)
        actions = []
        for task in sequence:
            if "ansible.builtin.copy" in task:
                actions.append(task["ansible.builtin.copy"]["dest"].split("/")[-1])
            if "ansible.builtin.systemd_service" in task:
                service = task["ansible.builtin.systemd_service"]
                if service.get("daemon_reload"):
                    actions.append("reload")
                if "state" in service:
                    actions.append(service["state"])
            if task.get("ansible.builtin.file", {}).get("state") == "absent":
                actions.append("unblock")
            if "maas-dns-guard loaded" in str(task.get("ansible.builtin.command", "")):
                actions.append("verify")
        self.assertEqual(actions, ["inhibit.conf", "reload", "stopped", "maas-dns-guard",
                                   "maas-dns-ready", "technitium.conf", "reload", "verify",
                                   "unblock", "reload"])

    def test_handoff_blocks_reinitialization_even_when_ssh_fails(self):
        code = (ROLE.parents[2] / "internal/stages/stage7_maas.go").read_text()
        check, run = code.split("func (s *MAASStage) Run(")
        self.assertIn('terraformHandoffStatus("bootstrap-maas")', check)
        self.assertIn("host reconciliation", check)
        self.assertLess(run.index('terraformHandoffStatus("bootstrap-maas")'), run.index("RunPlaybook("))

    def startup_tasks(self, installed, stale=True, *, day_two=False, snap_rc=None, context=None,
                      inspection=None):
        # Follow the entry point's includes, probe results and conditions up to configuration.
        if context is None:
            context = {}
        context["maas_dhcp_enabled"] = False
        env = jinja2.Environment(undefined=jinja2.StrictUndefined)
        env.filters["bool"] = bool
        results = {
            "snap list maas": {"rc": int(not installed) if snap_rc is None else snap_rc},
            "systemctl show -p LoadState --value snap.maas.supervisor.service":
                {"rc": 0, "stdout": "loaded" if installed else "not-found"},
        }

        class ProbeFailure(Exception):
            pass

        def walk(tasks):
            for task in tasks:
                if not env.compile_expression(task.get("when", "true"))(**context):
                    continue
                include = task.get("ansible.builtin.include_tasks")
                if include in ("configure.yml", "verify.yml"):
                    yield task
                    return
                command = task.get("ansible.builtin.command")
                if task.get("register") == "maas_supervisor_load":
                    self.assertEqual(command, {"argv": ["systemctl", "show", "-p", "LoadState", "--value",
                                                        "snap.maas.supervisor.service"]})
                    command = " ".join(command["argv"])
                    task = {**task, "ansible.builtin.command": command}
                if isinstance(command, str) and command in results:
                    result = results[command]
                    self.assertIn("register", task)
                    context[task["register"]] = result
                    if result["rc"] and task.get("failed_when", True):
                        raise ProbeFailure(command)
                if task.get("register") == "maas_dns_state":
                    result = dict(inspection) if inspection is not None else {
                        "rc": int(stale), "stdout": "repair-required\r\n" if stale else "",
                    }
                    context["maas_dns_state"] = result
                    result.setdefault("failed", result.get("rc", 1) != 0)
                    if "failed_when" in task:
                        result["failed"] = env.compile_expression(task["failed_when"])(**context)
                    if result["failed"]:
                        raise ProbeFailure("inspection")

                for key, value in task.get("ansible.builtin.set_fact", {}).items():
                    context[key] = env.compile_expression(value[2:-2])(**context)
                if include:
                    context.update(task.get("vars", {}))
                    if include == "inhibit.yml":
                        value = context["maas_supervisor_exists"]
                        context["maas_supervisor_exists"] = env.compile_expression(value[2:-2])(**context)
                yield task
                if "ansible.builtin.fail" in task:
                    raise ValueError(task["ansible.builtin.fail"]["msg"])
                assertion = task.get("ansible.builtin.assert", {})
                condition = assertion.get("that")
                if isinstance(condition, str) and not env.compile_expression(condition)(**context):
                    raise ValueError(assertion["fail_msg"])
                if "block" in task:
                    try:
                        yield from walk(task["block"])
                    except ProbeFailure:
                        if "rescue" not in task:
                            raise
                        yield from walk(task["rescue"])
                elif include:
                    yield from walk(yaml.safe_load((ROLE / "tasks" / include).read_text()))

        entry = "reconcile.yml" if day_two else "main.yml"
        return walk(yaml.safe_load((ROLE / "tasks" / entry).read_text()))

    def startup(self, installed, stale=True, *, day_two=False):
        events = []
        for task in self.startup_tasks(installed, stale, day_two=day_two):
            if day_two:
                self.assertNotIn(task.get("ansible.builtin.include_tasks"), ("configure.yml", "install.yml"))
                if task.get("ansible.builtin.include_tasks") == "verify.yml":
                    events.append("verify")
                if task.get("ansible.builtin.script") == "maas-dns-guard.py blocked":
                    events.append("blocked")
            if task.get("ansible.builtin.copy", {}).get("dest", "").endswith("/inhibit.conf"):
                self.assertIn("ConditionPathExists=!/etc/systemd/system/snap.maas.supervisor.service.d/inhibit.conf",
                              task["ansible.builtin.copy"]["content"])
                events.append("inhibit")
            if "community.general.snap" in task:
                self.assertEqual(task["community.general.snap"]["name"], "maas")
                self.assertNotIn("failed_when", task)
                self.assertNotIn("ignore_errors", task)
                events.append("install")
            command = task.get("ansible.builtin.command")
            if command in ("/usr/local/sbin/maas-dns-guard preinstall",
                           "/usr/local/sbin/maas-dns-guard loaded"):
                self.assertNotIn("failed_when", task)
                self.assertNotIn("ignore_errors", task)
                events.append(command.split()[-1])
            if task.get("ansible.builtin.file", {}).get("state") == "absent":
                events.append("release")
            service = task.get("ansible.builtin.systemd_service", {})
            if service.get("daemon_reload"):
                events.append("reload")
            if service.get("name") == "snap.maas.supervisor.service":
                events.append(service["state"])
        return events

    def test_missing_snap_never_releases_before_the_effective_guard_is_loaded(self):
        for stale in (True, False):
            with self.subTest(stale=stale):
                self.assertEqual(self.startup(False, stale),
                                 ["inhibit", "preinstall", "install", "reload", "loaded",
                                  "release", "reload", "started"])

    def test_resume_and_unchanged_run_do_not_reinstall(self):
        self.assertEqual(self.startup(True), ["inhibit", "reload", "stopped", "reload",
                                              "loaded", "release", "reload", "started"])
        self.assertEqual(self.startup(True, stale=False), ["started"])

    def test_snap_inventory_failure_cannot_downgrade_an_installed_block(self):
        tasks = list(self.startup_tasks(True))
        probe = next(t for t in tasks if t.get("register") == "maas_supervisor_load")
        self.assertEqual(probe["ansible.builtin.command"],
                         "systemctl show -p LoadState --value snap.maas.supervisor.service")
        self.assertNotIn("failed_when", probe)
        fact = next(t["ansible.builtin.set_fact"] for t in tasks if "ansible.builtin.set_fact" in t)
        template = jinja2.Template(fact["maas_already_installed"], undefined=jinja2.StrictUndefined)
        for state in ("loaded", "not-found", "masked", ""):
            installed = template.render(maas_snap_check={"rc": 1}, maas_supervisor_load={"stdout": state})
            self.assertEqual(installed, str(state != "not-found"))
        repair = list(self.startup_tasks(True))
        check = next(i for i, t in enumerate(repair) if t.get("ansible.builtin.script") == "maas-dns-guard.py blocked")
        condition = repair[check + 1]["ansible.builtin.assert"]["that"]
        env = jinja2.Environment(undefined=jinja2.StrictUndefined)
        valid = env.compile_expression(condition)
        self.assertFalse(valid(maas_snap_check={"rc": 1}))
        self.assertTrue(valid(maas_snap_check={"rc": 0}))
        self.assertFalse(valid())
        self.assertFalse(valid(maas_snap_check={}))
        # Evaluate the same assertion with the actual registered day-two variables.
        list(self.startup_tasks(True, day_two=True, context=env.globals))
        self.assertEqual(env.globals["maas_snap_check"]["rc"], 0)
        self.assertTrue(valid())  # Day two checks snap list directly.

    def test_inspection_failure_blocks_before_refusal(self):
        for day_two in (False, True):
            for result in ({"rc": 126}, {"failed": True}, {}, {"rc": 1, "stdout": "unexpected"},
                           {"rc": 0, "failed": True}, {"rc": -1}, {"rc": None}):
                with self.subTest(day_two=day_two, inspection=result):
                    tasks = []
                    context = {}
                    with self.assertRaisesRegex(ValueError, "inspection"):
                        tasks.extend(self.startup_tasks(True, day_two=day_two, inspection=result, context=context))
                    self.assertEqual(context["maas_snap_check"]["rc"], 0)
                    inhibitor = tasks[-5]["ansible.builtin.copy"]
                    self.assertTrue(inhibitor["dest"].endswith("/inhibit.conf"))
                    self.assertIn("Requires=maas-dns-repair-blocked.target",
                                  jinja2.Template(inhibitor["content"]).render(context))
                    self.assertEqual(tasks[-4]["ansible.builtin.systemd_service"],
                                     {"name": "snap.maas.supervisor.service", "state": "stopped",
                                      "daemon_reload": True})
                    self.assertEqual(tasks[-3]["ansible.builtin.script"], "maas-dns-guard.py blocked")
                    self.assertIn("maas_snap_check", tasks[-2]["ansible.builtin.assert"]["that"])
                    for task in tasks:
                        self.assertNotEqual(task.get("ansible.builtin.file", {}).get("state"), "absent")
                        self.assertNotEqual(task.get("ansible.builtin.systemd_service", {}).get("state"), "started")
                        self.assertNotIn(task.get("ansible.builtin.include_tasks"),
                                         ("configure.yml", "install.yml", "verify.yml"))

    def test_bootstrap_checks_all_local_addresses(self):
        tasks = yaml.safe_load((ROLE / "tasks/main.yml").read_text())
        network = next(t["block"] for t in tasks if t.get("when") == "maas_dhcp_enabled | bool")
        read, validate, ping = [t["ansible.builtin.command"] for t in network if "ansible.builtin.command" in t]
        context = dict(lab_vlan_interface="eth0.17", lab_vlan_subnet="192.0.2.0/24", lab_gateway="192.0.2.1",
                       dhcp_range_low="192.0.2.100", dhcp_range_high="192.0.2.199")
        def render(command):
            return [jinja2.Template(s, undefined=jinja2.StrictUndefined).render(context) for s in command["argv"]]

        self.assertEqual(validate["stdin"], "{{ maas_lab_addresses.stdout }}")
        self.assertEqual(render(ping), ["ping", "-4", "-I", "eth0.17", "-c", "1", "-W", "2", "192.0.2.1"])
        argv = render(validate)
        self.assertEqual(argv[:2], ["/usr/bin/python3", "-c"])

        def link(index, name, address, prefix):
            return dict(ifindex=index, ifname=name, flags=["UP", "LOWER_UP"],
                        addr_info=[dict(family="inet", local=address, prefixlen=prefix)])

        lab = link(5, "eth0.17", "192.0.2.10", 24)
        other = link(6, "eth1", "198.51.100.10", 24)
        cases = [([other, lab], None), ([lab, other], None),
                 ([other, link(5, "eth2", "192.0.2.10", 24)], "subnet"),
                 ([link(5, "eth0.17", "192.0.2.10", 25), other], "subnet"),
                 ([link(5, "eth0.17", "192.0.2.110", 24), other], "local address")]
        for host in (1, 99, 100, 150, 199, 200):
            conflict = "local address" if host == 1 or 100 <= host <= 199 else None
            cases.append(([lab, link(6, "eth1", f"192.0.2.{host}", 32)], conflict))
        for links, error in cases:
            with self.subTest(links=links):
                run = subprocess.run([sys.executable, *argv[1:]], input=json.dumps(links),
                                     text=True, capture_output=True, check=False)
                self.assertEqual(run.returncode, int(error is not None), run.stderr)
                if error:
                    self.assertIn(error, run.stderr)
        self.assertEqual(render(read), ["ip", "-j", "-4", "address", "show"])

    def test_day_two_inventory_failure_blocks_before_refusal(self):
        for stale in (True, False):
            with self.subTest(stale=stale):
                tasks = []
                context = {}
                with self.assertRaisesRegex(ValueError, "snap list maas"):
                    tasks.extend(self.startup_tasks(True, stale, day_two=True, snap_rc=1, context=context))
                self.assertEqual(tasks[-2]["ansible.builtin.script"], "maas-dns-guard.py blocked")
                stop = tasks[-3]["ansible.builtin.systemd_service"]
                self.assertEqual(stop, {"name": "snap.maas.supervisor.service",
                                        "state": "stopped", "daemon_reload": True})
                inhibitor = tasks[-4]["ansible.builtin.copy"]
                self.assertTrue(inhibitor["dest"].endswith("/inhibit.conf"))
                content = jinja2.Template(inhibitor["content"], undefined=jinja2.StrictUndefined)
                self.assertIn("Requires=maas-dns-repair-blocked.target", content.render(context))
                for task in tasks:
                    self.assertNotIn(task.get("ansible.builtin.include_tasks"),
                                     ("configure.yml", "install.yml", "verify.yml"))
                    self.assertNotEqual(task.get("ansible.builtin.file", {}).get("state"), "absent")

    def test_day_two_missing_unit_refuses_without_installation(self):
        for snap_rc in (0, 1):
            with self.subTest(snap_rc=snap_rc):
                tasks = []
                with self.assertRaisesRegex(ValueError, "supervisor"):
                    tasks.extend(self.startup_tasks(False, day_two=True, snap_rc=snap_rc))
                for task in tasks:
                    self.assertNotIn(task.get("ansible.builtin.include_tasks"),
                                     ("dns.yml", "configure.yml", "install.yml", "verify.yml"))
                    self.assertNotIn("community.general.snap", task)

    def test_day_two_recovery_and_repeat(self):
        self.assertEqual(self.startup(True, day_two=True),
                         ["inhibit", "reload", "stopped", "blocked", "reload",
                          "loaded", "release", "reload", "started", "verify"])
        self.assertEqual(self.startup(True, stale=False, day_two=True), ["started", "verify"])

    def test_installed_supervisor_survives_combined_resets(self):
        SPEC.loader.exec_module(guard)
        installed, fresh = {}, {}
        tasks = list(self.startup_tasks(True, context=installed))
        list(self.startup_tasks(False, context=fresh))
        inhibitor = guard.OVERRIDE.with_name("inhibit.conf")
        copy = next(t["ansible.builtin.copy"] for t in tasks
                    if t.get("ansible.builtin.copy", {}).get("dest") == str(inhibitor))
        template = jinja2.Template(copy["content"], undefined=jinja2.StrictUndefined)
        target = "maas-dns-repair-blocked.target"
        template.globals.update(fresh)
        self.assertNotIn(target, template.render(maas_already_installed=False))
        template.globals.update(installed)
        override = next(t["vars"]["maas_dns_override"] for t in tasks if "maas_dns_override" in t.get("vars", {}))
        # Apply the two empty assignments from a later zz-stale.conf.
        directives = {}
        for dropin in (template.render(maas_already_installed=True), override,
                       "[Unit]\nConditionPathExists=\n[Service]\nExecStartPre=\n"):
            for line in dropin.splitlines():
                if line.startswith("["):
                    section = line
                elif "=" in line:
                    key, value = line.split("=", 1)
                    values = directives.setdefault((section, key), [])
                    if value:
                        values.append(value)
                    else:
                        values.clear()
        self.assertEqual(directives["[Unit]", "ConditionPathExists"], [])
        self.assertEqual(directives["[Service]", "ExecStartPre"], [])
        requires = directives["[Unit]", "Requires"]
        self.assertIn(target, requires)
        stop = next(i for i, t in enumerate(tasks)
                    if t.get("ansible.builtin.systemd_service", {}).get("state") == "stopped")
        self.assertTrue(tasks[stop]["ansible.builtin.systemd_service"]["daemon_reload"])
        check = tasks[stop + 1]
        self.assertEqual(check["ansible.builtin.script"], "maas-dns-guard.py blocked")
        self.assertNotIn("failed_when", check)
        self.assertNotIn("ignore_errors", check)
        changed = jinja2.Environment(undefined=jinja2.StrictUndefined).compile_expression(check["changed_when"])
        self.assertTrue(changed(**{check["register"]: {"stdout": "reset-failed\r\n"}}))
        self.assertFalse(changed(**{check["register"]: {"stdout": ""}}))
        self.assertEqual(tasks[stop + 3]["ansible.builtin.copy"]["dest"], str(guard.GUARD))
        self.assertFalse(any(t.get("ansible.builtin.script") == check["ansible.builtin.script"]
                             for t in self.startup_tasks(False)))
        supervisor = (f"LoadState=loaded\nActiveState=inactive\nMainPID=0\nNeedDaemonReload=no\n"
                      f"DropInPaths={inhibitor} {guard.OVERRIDE} zz-stale.conf\n"
                      f"Requires={' '.join(requires)}\nExecStartPre=")
        missing = "LoadState=not-found\nActiveState=inactive"
        with patch.object(guard, "output", side_effect=[supervisor, missing, supervisor]) as show:
            guard.blocked()
            self.assertIn(target, show.call_args_list[1].args)
            with self.assertRaisesRegex(RuntimeError, "requires guard attachment"):
                guard.loaded(guard.properties())
        for before, after in ((target, target + ".other"), (str(inhibitor), ""), ("Reload=no", "Reload=yes"),
                              ("inactive", "active"), ("MainPID=0", "MainPID=97"), ("loaded", "error"),
                              ("not-found", "loaded"), ("not-found", "masked")):
            with self.subTest(before=before, after=after), patch.object(
                guard, "output", side_effect=[supervisor.replace(before, after), missing.replace(before, after)]
            ), self.assertRaises(RuntimeError):
                guard.blocked()


class GuardTests(unittest.TestCase):
    def setUp(self):
        SPEC.loader.exec_module(guard)

    def test_failed_supervisor_repair_requires_verified_inhibitor(self):
        inhibitor = guard.OVERRIDE.with_name("inhibit.conf")
        failed = {"LoadState": "loaded", "ActiveState": "failed", "MainPID": "0",
                  "NeedDaemonReload": "no", "DropInPaths": str(inhibitor), "Requires": guard.BLOCKER}
        missing = "LoadState=not-found\nActiveState=inactive"
        reset = ("systemctl", "reset-failed", guard.UNIT)
        for change in ({"ActiveState": "active"}, {"ActiveState": "deactivating"}, {"MainPID": "97"},
                       {"LoadState": "error"}, {"NeedDaemonReload": "yes"}, {"DropInPaths": ""},
                       {"Requires": ""}):
            with self.subTest(change=change), patch.object(guard, "properties", return_value=failed | change), \
                 patch.object(guard, "output", return_value=missing) as command:
                with self.assertRaises(RuntimeError):
                    guard.blocked()
                self.assertNotIn(reset, [call.args for call in command.call_args_list])
        with patch.object(guard, "properties", return_value=failed), \
             patch.object(guard, "output", return_value="LoadState=loaded\nActiveState=inactive") as command:
            with self.assertRaises(RuntimeError):
                guard.blocked()
            self.assertEqual(command.call_count, 1)
            self.assertIn(guard.BLOCKER, command.call_args.args)

    def test_failed_supervisor_interrupted_repair_rechecks_state(self):
        failed = (f"LoadState=loaded\nActiveState=failed\nMainPID=0\nNeedDaemonReload=no\n"
                  f"DropInPaths={guard.OVERRIDE.with_name('inhibit.conf')}\nRequires={guard.BLOCKER}")
        inactive = failed.replace("ActiveState=failed", "ActiveState=inactive")
        missing = "LoadState=not-found\nActiveState=inactive"
        reset = ("systemctl", "reset-failed", guard.UNIT)
        with patch.object(guard, "output") as command, patch("builtins.print") as report:
            command.side_effect = [failed, missing, "", subprocess.TimeoutExpired("systemctl", 10)]
            with self.assertRaises(subprocess.TimeoutExpired):
                guard.blocked()
            self.assertEqual(command.call_args_list[2].args, reset)
            for state, target in ((failed, missing), (inactive.replace("MainPID=0", "MainPID=1"), missing),
                                  (inactive.replace(guard.BLOCKER, ""), missing),
                                  (inactive, missing.replace("not-found", "loaded"))):
                command.side_effect = [failed, missing, "", state, target]
                with self.subTest(state=state, target=target), self.assertRaises(RuntimeError):
                    guard.blocked()
            report.assert_not_called()
            command.reset_mock()
            command.side_effect = [failed, missing, "", inactive, missing, inactive, missing]
            guard.blocked()
            report.assert_called_once_with("reset-failed")
            guard.blocked()
            report.assert_called_once_with("reset-failed")
            self.assertEqual([call.args[-1] for call in command.call_args_list],
                             [guard.UNIT, guard.BLOCKER, guard.UNIT, guard.UNIT, guard.BLOCKER,
                              guard.UNIT, guard.BLOCKER])
            self.assertEqual(command.call_args_list[2].args, reset)

    def test_bpf_attributes_have_zero_padded_storage(self):
        with patch.object(guard.os, "uname") as uname, patch.object(guard.ctypes, "CDLL") as libc:
            uname.return_value.machine = "aarch64"
            syscall = libc.return_value.syscall
            syscall.return_value = 0
            for command, layout, fields in (
                (guard.BPF_PROG_LOAD, "IIQQIIQII16sII", (18, 5, 123, 456, 0, 0, 0, 0, 0, b"maas_dns", 0, 8)),
                (guard.BPF_PROG_ATTACH, "IIII", (10, 11, 8, 0)),
                (guard.BPF_PROG_QUERY, "IIIIQI", (10, 8, 1, 0, 123, 64)),
            ):
                with self.subTest(command=command):
                    guard.bpf(command, layout, *fields)
                    number, operation, attr, size = syscall.call_args.args
                    self.assertEqual((number, operation), (280, command))
                    self.assertEqual(size, 256)
                    self.assertEqual(attr.raw, struct.pack("<" + layout, *fields).ljust(size, b"\0"))

    def test_inspection_distinguishes_stale_guard_from_probe_failure(self):
        with patch.object(guard, "reviewed") as reviewed, patch.object(guard, "verify") as verify:
            with patch("builtins.print") as report:
                guard.inspect("ready", "override")
                reviewed.assert_called_once_with("ready", "override")
                verify.assert_called_once_with()
                report.assert_not_called()
                verify.side_effect = subprocess.TimeoutExpired("systemctl", 10)
                with self.assertRaises(subprocess.TimeoutExpired):
                    guard.inspect("ready", "override")
                report.assert_not_called()
                for error in (FileNotFoundError(), RuntimeError("missing guard")):
                    reviewed.side_effect = error
                    with self.assertRaises(SystemExit) as refusal:
                        guard.inspect("ready", "override")
                    self.assertEqual(refusal.exception.code, 1)
                    report.assert_called_once_with("repair-required")
                    report.reset_mock()

    def test_later_reset_refused_before_snap_can_attempt_a_start(self):
        with tempfile.TemporaryDirectory() as root, patch.object(guard, "output", return_value=root):
            specific = Path(root) / (guard.UNIT + ".d")
            generic = Path(root) / "service.d"
            specific.mkdir()
            generic.mkdir()
            (generic / "defaults.conf").write_text("[Service]\nTimeoutStopSec=30s\n")
            with patch.object(guard, "OVERRIDE", specific / "technitium.conf"):
                guard.OVERRIDE.touch()
                with self.assertRaisesRegex(RuntimeError, "missing MAAS startup protection"):
                    guard.preinstall()
                guard.OVERRIDE.with_name("inhibit.conf").touch()
                guard.preinstall()
                for folder in (specific, generic):
                    for reset in ("[Service]\nExecStartPre=\n", "[Unit]\nConditionPathExists=\n",
                                  "[Service]\nSocketBindAllow = tcp:80", "[Service]\n SocketBindDeny=53"):
                        conflict = folder / "zz-stale.conf"
                        conflict.write_text(reset)
                        with self.subTest(path=folder, reset=reset), self.assertRaises(RuntimeError):
                            guard.preinstall()
                        conflict.unlink()
                guard.preinstall()

    def test_program_denies_only_port_53(self):
        # Interpret the actual five instructions, including the byte order.
        ops = list(struct.iter_unpack("<BBhi", guard.PROGRAM))
        self.assertEqual(ops[:2], [(0xb7, 0, 0, 1), (0x61, 0x12, 24, 0)])
        self.assertEqual(ops[2][:3], (0x55, 2, 1))
        self.assertEqual(ops[3:], [(0xb7, 0, 0, 0), (0x95, 0, 0, 0)])
        denied = [p for p in range(65536) if socket.htons(p) == ops[2][3]]
        self.assertEqual(denied, [53])

    def test_probe_does_not_accept_a_busy_or_unprotected_port(self):
        for failure in (None, OSError(errno.EADDRINUSE, "busy"), OSError(errno.EINVAL, "bad")):
            with self.subTest(failure=failure), patch.object(socket, "socket") as sock:
                sock.return_value.__enter__.return_value.bind.side_effect = failure
                with self.assertRaises((RuntimeError, OSError)):
                    guard.probe()

    def test_probe_checks_all_transports_and_other_ports(self):
        with patch.object(socket, "socket") as sock, patch.object(guard, "ipv6", return_value=True):
            bind = sock.return_value.__enter__.return_value.bind
            bind.side_effect = [OSError(errno.EPERM, "denied"), None] * 4
            guard.probe()
            self.assertEqual([c.args[0][1] for c in bind.call_args_list], [53, 5240] * 4)
            self.assertEqual({c.args for c in sock.call_args_list},
                             {(f, t) for f in (socket.AF_INET, socket.AF_INET6)
                              for t in (socket.SOCK_DGRAM, socket.SOCK_STREAM)})

    def test_both_effective_programs_required(self):
        ids = [42, 43]
        with patch.object(guard, "program_ids", side_effect=[[42], [43]]) as query:
            guard.effective("/unit", ids)
            self.assertEqual([c.args[1] for c in query.call_args_list], [8, 9])
        for result in (([], [43]), ([42], []), ([42], [44])):
            with patch.object(guard, "program_ids", side_effect=result):
                with self.assertRaises(RuntimeError):
                    guard.effective("/unit", ids)

    def test_systemd_keeps_each_mandatory_pre_start_command(self):
        common = f"NeedDaemonReload=no\nDropInPaths={guard.OVERRIDE}\n"
        attach = (f"ExecStartPre={{ path={guard.GUARD} ; argv[]={guard.GUARD} attach ; "
                  "ignore_errors=no ; start_time=[n/a] ; status=0/0 }\n")
        ready = (f"ExecStartPre={{ path={guard.READY} ; argv[]={guard.READY} ; "
                 "ignore_errors=no ; start_time=[n/a] ; status=0/0 }\n")
        with patch.object(guard, "output") as show:
            show.return_value = common + attach + ready
            guard.loaded(guard.properties())
            for commands in (attach, ready, ready + attach, attach + attach + ready,
                             attach + ready.replace("errors=no", "errors=yes"),
                             attach + ready.replace(f"path={guard.READY}", "path=/bin/true"),
                             attach.replace("errors=no", "errors=yes") + ready,
                             attach.replace(" attach ", " verify ") + ready):
                show.return_value = common + commands
                with self.assertRaises(RuntimeError):
                    guard.loaded(guard.properties())

    def test_stale_supervisor_cannot_pass_after_interruption(self):
        unit = {"ActiveState": "active", "MainPID": "12", "NeedDaemonReload": "no",
                "InvocationID": "current", "ControlGroup": "/system.slice/" + guard.UNIT,
                "DropInPaths": str(guard.OVERRIDE),
                "ExecStartPre": (f"{{ path={guard.GUARD} ; argv[]={guard.GUARD} attach ; ignore_errors=no ; }}\n"
                                 f"{{ path={guard.READY} ; argv[]={guard.READY} ; ignore_errors=no ; }}")}
        receipt = {"invocation": "current", "programs": [42, 43], "files": ["a", "b", "c"]}
        with patch.object(guard, "fingerprints", return_value=receipt["files"]), \
             patch.object(guard, "check_tree") as tree:
            guard.running(unit, receipt)
            tree.assert_called_once()
            for change, stale in [
                ({"NeedDaemonReload": "yes"}, {}),  # copied, not reloaded
                ({"ExecStartPre": "old"}, {}),      # stale loaded pre-start
                ({}, {"invocation": "previous"}),    # reloaded, not restarted
                ({}, {"files": ["a", "b", "old"]}),
                ({"ActiveState": "inactive"}, {}),   # stopped, not restarted
                ({"MainPID": "0"}, {}),
                ({"DropInPaths": ""}, {}),
            ]:
                with self.subTest(change=change, stale=stale), self.assertRaises(RuntimeError):
                    guard.running(unit | change, receipt | stale)

    def process_fixture(self):
        self.enterContext(patch.object(Path, "is_file", return_value=True))
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name) / guard.UNIT
        root.mkdir()
        (root / "cgroup.procs").write_text("12\n")
        return root

    def test_supervisor_requires_children_view(self):
        root = self.process_fixture()
        with patch.object(guard, "cgroup", return_value=root), patch.object(guard, "effective"), \
             patch.object(Path, "is_file", return_value=False):
            with self.assertRaisesRegex(OSError, "children"):
                guard.check_tree("12", root, [42, 43])

    def test_orphan_and_nested_cgroups_are_checked_once(self):
        root = self.process_fixture()
        nested = root / "worker"
        nested.mkdir()
        (nested / "cgroup.procs").write_text("14\n14\n")
        (root / "cgroup.procs").write_text("12\n13\n")
        groups = {"12": root, "13": root, "14": nested, "15": root.parent}
        with patch.object(guard, "cgroup", side_effect=groups.__getitem__) as group, \
             patch.object(guard, "children", return_value=[]) as children, \
             patch.object(guard, "effective") as effective:
            guard.check_tree("12", root, [42, 43])
            self.assertCountEqual([c.args[0] for c in group.call_args_list], ["12", "13", "14"])
            self.assertCountEqual([c.args[0] for c in effective.call_args_list], [root, nested])
            for orphan in ("13", "14"):
                children.side_effect = lambda pid: ["15"] if pid == orphan else []
                with self.assertRaisesRegex(RuntimeError, "outside guarded"):
                    guard.check_tree("12", root, [42, 43])
            children.side_effect = None
            effective.side_effect = lambda path, ids: guard.require(path != nested, "missing subgroup hook")
            with self.assertRaisesRegex(RuntimeError, "missing subgroup hook"):
                guard.check_tree("12", root, [42, 43])

    def test_exited_child_is_benign_but_supervisor_and_permissions_are_required(self):
        root = self.process_fixture()
        with patch.object(guard, "children", return_value=["13"]), \
             patch.object(guard, "effective"), patch.object(guard, "cgroup") as groups:
            groups.side_effect = [root, ProcessLookupError()]
            guard.check_tree("12", root, [42, 43])
            groups.side_effect = [ProcessLookupError()]
            with self.assertRaises(ProcessLookupError):
                guard.check_tree("12", root, [42, 43])
            groups.side_effect = [root, PermissionError()]
            with self.assertRaises(PermissionError):
                guard.check_tree("12", root, [42, 43])
        with patch.object(guard.Path, "iterdir", return_value=[guard.Path("gone")]), \
             patch.object(guard.Path, "read_text", side_effect=ProcessLookupError):
            self.assertEqual(list(guard.children("13")), [])

    def test_unprotected_descendant_blocks_verification(self):
        root = self.process_fixture()
        with patch.object(guard, "children", side_effect=lambda p: ["13"] if p == "12" else []), \
             patch.object(guard, "cgroup", side_effect=[root, root.parent / "other"]), \
             patch.object(guard, "effective"):
            with self.assertRaises(RuntimeError):
                guard.check_tree("12", root, [42, 43])

    def test_docker_proxy_must_forward_to_this_container(self):
        ip = "172.20.0.3"
        command = ["docker-proxy", "-proto", "udp", "-host-ip", "::", "-host-port", "53",
                   "-container-ip", ip, "-container-port", "53"]
        self.assertTrue(guard.proxy_matches(command, "udp", "::", {ip}))
        for index, bad in ((2, "tcp"), (4, "0.0.0.0"), (6, "54"), (8, "172.20.0.4"), (10, "54")):
            altered = command.copy()
            altered[index] = bad
            self.assertFalse(guard.proxy_matches(altered, "udp", "::", {ip}))

    def test_direct_dns_answers_must_be_unique(self):
        ip = "192.0.2.5"
        with patch.object(guard, "output", return_value=ip) as command:
            guard.answers(ip, "home.test")
            self.assertEqual(command.call_count, 2)
            for call, mode in zip(command.call_args_list, ("+notcp", "+tcp")):
                self.assertIn("@" + ip, call.args)
                self.assertIn("maas.home.test.", call.args)
                self.assertIn(mode, call.args)
            for answer in ("", "192.0.2.6", ip + "\n" + ip):
                with self.subTest(answer=answer), self.assertRaises(RuntimeError):
                    command.return_value = answer
                    guard.answers(ip, "home.test")

    def test_actual_listeners_required_for_both_families_and_transports(self):
        info = json.dumps([{"State": {"Running": True},
                            "NetworkSettings": {"Networks": {"default": {"IPAddress": "172.20.0.3"}}}}])
        v4 = 'LISTEN 0 10 0.0.0.0:53 0.0.0.0:* users:(("docker-proxy",pid=5,fd=4))'
        v6 = 'LISTEN 0 10 [::]:53 [::]:* users:(("docker-proxy",pid=6,fd=4))'
        good = v4 + "\n" + v6
        with patch.object(guard, "output") as output, patch.object(guard, "ipv6", return_value=True), \
             patch.object(Path, "read_text", return_value=""), patch.object(guard, "proxy_matches", return_value=True):
            output.side_effect = [info, good, good]
            guard.listeners()
            output.side_effect = [info, "private-fixture"]
            with self.assertRaisesRegex(RuntimeError, "^invalid tcp listener response$"):
                guard.listeners()
            shared = good.replace("fd=4))", 'fd=4),("named",pid=9,fd=7))')
            for tcp, udp in ((good, v4), (v6, good), (good.replace("docker-proxy", "named"), good),
                             (shared, good), (good, shared)):
                output.side_effect = [info, tcp, udp]
                with self.assertRaises(RuntimeError):
                    guard.listeners()
            output.side_effect = [info, good, good]
            with patch.object(guard, "proxy_matches", return_value=False), self.assertRaises(RuntimeError):
                guard.listeners()

    def test_bad_status_line_does_not_disclose_response(self):
        with patch.object(guard.http.client, "HTTPConnection") as connection:
            client = connection.return_value
            client.getresponse.side_effect = guard.http.client.BadStatusLine("private-fixture")
            with self.assertRaisesRegex(RuntimeError, "^invalid MAAS API response$"):
                guard.api(5240)
            client.close.assert_called_once()

    def test_rack_and_tftp_have_independent_checks(self):
        with patch.object(guard.subprocess, "run") as status:
            status.return_value.returncode = 3
            status.return_value.stdout = "bind9 FATAL\nrackd RUNNING pid 123, uptime 0:01:02"
            self.assertEqual(guard.rack(), "123")
            status.return_value.stdout = "rackd EXITED"
            with self.assertRaises(RuntimeError):
                guard.rack()
        with patch.object(guard, "output") as output:
            output.return_value = 'UNCONN 0 0 192.0.2.1:69 0.0.0.0:* users:(("python3",pid=123,fd=14))'
            guard.tftp("123")
            with self.assertRaises(RuntimeError):
                guard.tftp("12")
            output.return_value = ""
            with self.assertRaises(RuntimeError):
                guard.tftp("123")

    def test_only_http_200_is_healthy(self):
        with patch.object(guard.http.client, "HTTPConnection") as connection:
            client = connection.return_value
            client.getresponse.return_value.status = 200
            guard.api(5240)
            client.request.assert_called_with("GET", "/MAAS/api/2.0/version/")
            for status in (301, 302, 403, 500):
                client.getresponse.return_value.status = status
                with self.assertRaises(RuntimeError):
                    guard.api(5240)


    def test_protected_files_must_match_the_reviewed_source(self):
        expected = ["guard", "ready", "override"]
        with patch.object(guard, "digest", return_value="guard"), \
             patch.object(guard, "fingerprints", return_value=expected) as actual:
            guard.reviewed("ready", "override")
            for index in range(len(expected)):
                stale = expected.copy()
                stale[index] = "stale"
                actual.return_value = stale
                with self.assertRaises(RuntimeError):
                    guard.reviewed("ready", "override")

    def test_only_bad_receipts_request_repair(self):
        receipt = {"invocation": "a" * 32, "programs": [42, 43], "files": ["b" * 64] * 3}
        with tempfile.TemporaryDirectory() as root, patch.object(guard, "RECEIPT", Path(root) / "guard.json"), \
             patch.object(guard, "reviewed"), patch.object(guard, "properties"), \
             patch.object(guard, "running") as running, patch("builtins.print") as report:
            malformed = [b"", b"{", b"null", b"[]", b"{}", b"\xff"]
            for field, bad in (("invocation", [None, "", "invalid"]), ("files", [None, [], ["bad"] * 3]),
                               ("programs", [None, "12", [], [1], [1, 2, 3], [1, 1], [True, 2],
                                             [0, 1], [-1, 5], [1.0, 2], ["42", 43], [2**32, 43]])):
                malformed.extend(json.dumps(receipt | {field: value}).encode() for value in bad)
            for raw in malformed:
                guard.RECEIPT.write_bytes(raw)
                with self.subTest(raw=raw):
                    with self.assertRaisesRegex(RuntimeError, "^corrupt DNS guard receipt$"):
                        guard.verify()
                    with self.assertRaises(SystemExit) as refusal:
                        guard.inspect("ready", "override")
                    self.assertEqual(refusal.exception.code, 1)
                    report.assert_called_once_with("repair-required")
                    report.reset_mock()
            running.assert_not_called()

    def test_interrupted_receipt_replacement_and_retry(self):
        receipt = {"invocation": "a" * 32, "programs": [42, 43], "files": ["b" * 64] * 3}
        with tempfile.TemporaryDirectory() as root, patch.object(guard, "RECEIPT", Path(root) / "guard.json"), \
             patch.object(guard, "reviewed"), patch.object(guard, "properties") as unit, \
             patch.object(guard, "running") as running, patch("builtins.print") as report:
            guard.RECEIPT.write_bytes(b"{")
            with patch.object(guard, "cgroup", return_value=Path(root) / guard.UNIT), \
                 patch.object(guard, "install", return_value=[42, 43]), patch.object(guard.subprocess, "run"), \
                 patch.dict(guard.os.environ, INVOCATION_ID=receipt["invocation"]), \
                 patch.object(guard, "fingerprints", return_value=receipt["files"]):
                with patch.object(guard.os, "replace", side_effect=OSError("interrupted")):
                    with self.assertRaisesRegex(OSError, "interrupted"):
                        guard.attach()
                self.assertEqual(guard.RECEIPT.read_bytes(), b"{")
                self.assertEqual(list(Path(root).iterdir()), [guard.RECEIPT])
                guard.attach()
            self.assertEqual(guard.RECEIPT.stat().st_mode & 0o777, 0o600)
            guard.inspect("ready", "override")
            running.assert_called_once_with(unit.return_value, receipt)
            for error in (FileNotFoundError(), PermissionError(), ValueError(), RuntimeError(),
                          subprocess.TimeoutExpired("show", 10)):
                unit.side_effect = error
                with self.assertRaises(type(error)):
                    guard.inspect("ready", "override")
                report.assert_not_called()

    def test_guard_failure_prevents_startup_receipt(self):
        group = guard.CGROUP / "system.slice" / guard.UNIT
        with patch.object(guard, "cgroup", return_value=group), \
             patch.object(guard, "install", return_value=[42, 43]), \
             patch.object(guard.subprocess, "run", side_effect=RuntimeError("ineffective")) as run, \
             patch.object(Path, "write_text") as write, patch.object(guard.os, "replace") as publish:
            with self.assertRaisesRegex(RuntimeError, "ineffective"):
                guard.attach()
            run.assert_called_once_with(["unshare", "--net", "--", guard.GUARD, "probe"], check=True)
            write.assert_not_called()
            publish.assert_not_called()


if __name__ == "__main__":
    unittest.main()
