"""Tests of the release verdict, evidence invalidation and execution boundary."""
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("release_check", Path(__file__).with_name("release-check.py"))
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)


class ReleaseTests(unittest.TestCase):
    SSO_ATTEMPT = "a" * 32

    def test_measured_experimental_gates_and_physical_gate_are_separate(self):
        state = {"source": "abc", "gates": {name: {"status": "PASS"} for name in release.GATES}}
        report = release.verdict(state)
        self.assertTrue(report["ready"])
        self.assertFalse(report["physical_ready"])
        self.assertEqual(report["checks"]["raspberry-pi"]["status"], "MISSING_TEST")
        self.assertEqual(release.verdict({"source": "abc", "gates": {}})["checks"]["authentik-login"]["status"], "NOT_RUN")

    def test_not_run_and_failure_fail_closed(self):
        with patch.object(release, "MISSING", {"raspberry-pi": "physical fixture required"}):
            state = {"source": "abc", "gates": {}}
            self.assertFalse(release.verdict(state)["ready"])
            state["gates"] = {name: {"status": "PASS"} for name in release.GATES}
            self.assertTrue(release.verdict(state)["ready"])
            state["gates"]["guest"] = {"status": "FAIL"}
            self.assertFalse(release.verdict(state)["ready"])

    def test_experimental_readiness_never_implies_physical_readiness(self):
        with patch.object(release, "MISSING", {"raspberry-pi": "physical fixture required"}):
            state = {"source": "abc", "gates": {name: {"status": "PASS"} for name in release.GATES}}
            report = release.verdict(state)
        self.assertTrue(report["ready"])
        self.assertFalse(report["physical_ready"])

    def test_changed_worktree_invalidates_old_passes(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "state.json"
            path.write_text(json.dumps({"schema": 1, "source": "old", "gates": {"source": {"status": "PASS"}}}))
            self.assertEqual(release.load_state(path, "old")["gates"]["source"]["status"], "PASS")
            self.assertEqual(release.load_state(path, "new")["gates"], {})

    def test_corrupt_state_does_not_silently_pass(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "state.json"
            path.write_text("not json")
            with self.assertRaises(ValueError):
                release.load_state(path, "new")

    def test_content_and_modes_change_fingerprint(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(release, "ROOT", Path(directory)):
            source = Path(directory) / "main.go"
            source.write_text("old")
            old = release.fingerprint(["main.go"])
            source.write_text("new")
            new = release.fingerprint(["main.go"])
            self.assertNotEqual(old, new)
            source.chmod(0o700)
            self.assertNotEqual(new, release.fingerprint(["main.go"]))

    def test_manifest_excludes_local_secrets_and_caches(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(release, "ROOT", Path(directory)):
            names = ["cmd/main.go", ".env", "config.yaml", "test/keys/test_id_ed25519",
                     "terraform/a.tfstate.backup", "terraform/secret.tfvars", "terraform/env.tfvars.json",
                     "ansible/collections/something.yml", "bin/bootstrap", "bin/hermit", "bin/.go.pkg",
                     "bin/.env", "bin/.secret", ".github/workflows/ci.yml"]
            for name in names:
                path = Path(directory) / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("fixture")
            fake = subprocess.CompletedProcess([], 0, stdout=("\0".join(names) + "\0").encode())
            with patch.object(release.subprocess, "run", return_value=fake):
                self.assertEqual(release.source_paths(), [".github/workflows/ci.yml", "bin/.go.pkg", "bin/hermit", "cmd/main.go"])

    def test_error_summary_does_not_echo_credentials(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "test.log"
            log.write_text('password=do-not-display\nThe read operation timed out\n' + json.dumps({"msg": "stage failed", "stage": "k3s", "error": "secret=do-not-display"}))
            summary = release.failure_hint(log)
            self.assertIn("k3s", summary)
            self.assertIn("download timed out", summary)
            self.assertNotIn("do-not-display", summary)

    def test_seed_evidence_requires_current_source_fixture_and_commit(self):
        evidence = {"schema": 1, "status": "PASS", "source_fingerprint": "c" * 64,
                    "main_sha": "a" * 40, "matched_files": 25}
        value = {"evidence": evidence, "manifest_source": "c" * 64, "fixture": "vm:boot"}
        self.assertTrue(release.verify_seed_evidence(value, "c" * 64, "vm:boot")[0])
        self.assertFalse(release.verify_seed_evidence(None, "c" * 64, "vm:boot")[0])
        self.assertFalse(release.verify_seed_evidence({"evidence": "{bad json"}, "c" * 64, "vm:boot")[0])
        self.assertFalse(release.verify_seed_evidence(value, "d" * 64, "vm:boot")[0])
        self.assertFalse(release.verify_seed_evidence(value, "c" * 64, "other:boot")[0])
        failed = json.loads(json.dumps(value))
        failed["evidence"]["status"] = "FAIL"
        self.assertFalse(release.verify_seed_evidence(failed, "c" * 64, "vm:boot")[0])

    def valid_lifecycle_evidence(self, source="c" * 64):
        fixture_id, deploy_sha = "vm:boot", "a" * 40
        checkpoint = {
            "deploy_pipeline": 17, "deploy_pipeline_sha": deploy_sha, "deploy_head_sha": "b" * 40,
            "removal_pipeline": 19, "removal_pipeline_sha": "d" * 40,
            "deploy_verified": True, "no_change_verified": True,
            "removal_verified": True, "removal_rerun_verified": True,
            "authentik_login_verified": True, "authentik_login_source_fingerprint": source,
            "authentik_login_pipeline_id": 17, "authentik_login_pipeline_sha": deploy_sha,
            "authentik_login_head_sha": "b" * 40,
            "full_resume_verified": True, "full_resume_source_fingerprint": source,
            "full_resume_pipeline_sha": deploy_sha,
        }
        outcomes = {"allowed_http_status": 200, "allowed_reached_application": True,
                    "denied_http_status": 403, "denied_forbidden": True}
        auth = {"schema": 1, "test": "installed-authentik-allowed-denied-login", "status": "PASS",
                "source_fingerprint": source, "source_sha": deploy_sha, "merge_head_sha": "b" * 40,
                "pipeline_id": 17, "pipeline_sha": deploy_sha, "identities_cleaned": True,
                "outcomes": outcomes}
        resume = {"schema": 1, "status": "PASS", "source_fingerprint": source,
                  "deploy_sha": deploy_sha, "interrupted_pipeline_id": 21,
                  "interrupted_pipeline_sha": deploy_sha, "interrupted_pipeline_status": "canceled",
                  "retry_pipeline_id": 22,
                  "retry_pipeline_sha": deploy_sha, "state_preserved": True,
                  "secrets_preserved": True, "cancel_observed": True, "states_compared": 6}
        return {"checkpoint": checkpoint, "authentik": auth, "resume": resume, "fixture": fixture_id}

    def test_lifecycle_evidence_requires_checkpoint_bound_current_records(self):
        source, fixture_id = "c" * 64, "vm:boot"
        value = self.valid_lifecycle_evidence(source)
        checks = release.verify_lifecycle_evidence(value, source, fixture_id)
        self.assertTrue(checks["authentik-login"][0])
        self.assertTrue(checks["full-resume"][0])
        self.assertFalse(release.verify_lifecycle_evidence(None, source, fixture_id)["authentik-login"][0])
        corrupt = json.loads(json.dumps(value))
        corrupt["authentik"]["outcomes"] = "{bad json"
        self.assertFalse(release.verify_lifecycle_evidence(corrupt, source, fixture_id)["authentik-login"][0])
        stale = json.loads(json.dumps(value))
        stale["resume"]["source_fingerprint"] = "e" * 64
        self.assertFalse(release.verify_lifecycle_evidence(stale, source, fixture_id)["full-resume"][0])
        for field, invalid in (("pipeline_id", 999), ("pipeline_sha", "e" * 40)):
            with self.subTest(field=field):
                wrong_pipeline = json.loads(json.dumps(value))
                wrong_pipeline["authentik"][field] = invalid
                self.assertFalse(release.verify_lifecycle_evidence(wrong_pipeline, source, fixture_id)["authentik-login"][0])
        wrong_fixture = json.loads(json.dumps(value))
        wrong_fixture["fixture"] = "other:boot"
        self.assertFalse(release.verify_lifecycle_evidence(wrong_fixture, source, fixture_id)["authentik-login"][0])

    def test_lifecycle_evidence_accepts_authentik_policy_denial_and_rejects_unverified_200(self):
        source, fixture_id = "c" * 64, "vm:boot"
        value = self.valid_lifecycle_evidence(source)
        value["authentik"]["outcomes"].update({
            "denied_http_status": 200,
            "denied_forbidden": True,
            "denied_enforced_by": "authentik-policy",
            "denied_app_redirect_status": 302,
        })
        self.assertTrue(release.verify_lifecycle_evidence(value, source, fixture_id)["authentik-login"][0])
        bad = json.loads(json.dumps(value))
        bad["authentik"]["outcomes"]["denied_app_redirect_status"] = 200
        self.assertFalse(release.verify_lifecycle_evidence(bad, source, fixture_id)["authentik-login"][0])
        bad_enforcer = json.loads(json.dumps(value))
        bad_enforcer["authentik"]["outcomes"]["denied_enforced_by"] = "unknown"
        self.assertFalse(release.verify_lifecycle_evidence(bad_enforcer, source, fixture_id)["authentik-login"][0])

    def test_verify_invalidates_old_passes_before_probe_or_sync_failure(self):
        source = "c" * 64

        class FakeRunner:
            def __init__(self):
                self.state = {"source": source, "fixture": "vm:boot",
                              "acceptance_checkpoint": "logs/acceptance-old.json",
                              "gates": {name: {"status": "PASS"} for name in release.GATES}}

            def record(self, name, status, detail, log=None):
                self.state["gates"][name] = {"status": status, "detail": detail}

        for probe_result, sync_result in ((False, True), (True, False)):
            with self.subTest(probe=probe_result, sync=sync_result):
                runner = FakeRunner()
                with (patch.object(release, "probe", return_value=probe_result),
                      patch.object(release, "sync_source", return_value=sync_result),
                      patch.object(release, "write_json"),
                      patch.object(release, "OUT", Path("/tmp/release-check-test"))):
                    self.assertFalse(release.verify(runner))
                self.assertFalse(release.verdict(runner.state)["ready"])
                self.assertNotEqual(runner.state["acceptance_checkpoint"], "logs/acceptance-old.json")

    def test_verify_preserves_unfinished_checkpoint_on_early_failure(self):
        class FakeRunner:
            def __init__(self):
                self.state = {"source": "c" * 64, "fixture": "vm:boot",
                              "acceptance_checkpoint": "logs/acceptance-resume.json",
                              "gates": {name: {"status": "NOT_RUN"} for name in release.GATES}}
                self.state["gates"]["merge-lifecycle"] = {"status": "FAIL"}

            def record(self, name, status, detail, log=None):
                self.state["gates"][name] = {"status": status, "detail": detail}

        runner = FakeRunner()
        with (patch.object(release, "probe", return_value=False),
              patch.object(release, "write_json"),
              patch.object(release, "OUT", Path("/tmp/release-check-test"))):
            self.assertFalse(release.verify(runner))
        self.assertEqual(runner.state["acceptance_checkpoint"], "logs/acceptance-resume.json")

    def test_verify_passes_current_fingerprint_to_merge_script(self):
        source = "c" * 64

        class FakeRunner:
            def __init__(self):
                self.state = {"source": source, "fixture": "vm:boot", "gates": {}}
                self.commands = []

            def guest(self, name, command, timeout):
                self.commands.append((name, command))
                return name != "merge-lifecycle"

            def record(self, name, status, detail, log=None):
                self.state["gates"][name] = {"status": status, "detail": detail}

        seed = {"evidence": {"schema": 1, "status": "PASS", "source_fingerprint": source,
                             "main_sha": "a" * 40, "matched_files": 25},
                "manifest_source": source, "fixture": "vm:boot"}
        sso_ev = self.valid_sso_evidence(source, "vm:boot")
        runner = FakeRunner()
        with (patch.object(release, "probe", return_value=True),
              patch("secrets.token_hex", return_value=self.SSO_ATTEMPT),
              patch.object(release, "sync_source", return_value=True),
              patch.object(release, "guest_json", side_effect=(seed, sso_ev)),
              patch.object(release, "write_json"),
              patch.object(release, "OUT", Path("/tmp/release-check-test"))):
            self.assertFalse(release.verify(runner))
        merge = next(command for name, command in runner.commands if name == "merge-lifecycle")
        sso_cmd = next(command for name, command in runner.commands if name == "sso-test")
        self.assertIn("--source-fingerprint " + source, sso_cmd)
        self.assertIn("--attempt-id " + self.SSO_ATTEMPT, sso_cmd)
        self.assertIn("--source-fingerprint " + source, merge)
        self.assertEqual(runner.state["gates"]["gitlab-sso"]["status"], "PASS")
        self.assertEqual(runner.state["gates"]["vault-oidc"]["status"], "PASS")
        self.assertEqual(runner.state["gates"]["authentik-login"]["status"], "FAIL")
        self.assertEqual(runner.state["gates"]["full-resume"]["status"], "FAIL")

    def test_failed_sso_command_and_replayed_proof_stop_before_merge(self):
        source = "c" * 64
        seed = {"evidence": {"schema": 1, "status": "PASS", "source_fingerprint": source,
                             "main_sha": "a" * 40, "matched_files": 25},
                "manifest_source": source, "fixture": "vm:boot"}

        class Runner:
            def __init__(self):
                self.state = {"source": source, "fixture": "vm:boot",
                              "acceptance_checkpoint": "logs/resume.json", "gates": {}}
                self.commands = {}

            def guest(self, name, command, timeout):
                self.commands[name] = command
                return name == "seed-source-test" or (name == "sso-test" and self.sso_success)

            def record(self, name, status, detail):
                self.state["gates"][name] = {"status": status}

        runner = Runner()
        for succeeded, attempt in ((False, self.SSO_ATTEMPT), (True, "b" * 32)):
            runner.sso_success = succeeded
            with (self.subTest(succeeded=succeeded),
                  patch.object(release, "probe", return_value=True),
                  patch.object(release, "sync_source", return_value=True),
                  patch.object(release, "source_paths", return_value=[]),
                  patch("secrets.token_hex", return_value=attempt),
                  patch.object(release, "guest_json", side_effect=(seed, self.valid_sso_evidence())) as reader):
                self.assertFalse(release.verify(runner))
                for gate in ("gitlab-sso", "vault-oidc"):
                    self.assertEqual(runner.state["gates"][gate]["status"], "FAIL")
                self.assertNotIn("merge-lifecycle", runner.commands)
                self.assertIn("--attempt-id " + attempt, runner.commands["sso-test"])
                self.assertEqual(reader.call_count, 2 if succeeded else 1)

    def test_successful_merge_without_bound_evidence_cannot_leave_ready_yes(self):
        source = "c" * 64

        class FakeRunner:
            def __init__(self):
                self.state = {"source": source, "fixture": "vm:boot",
                              "acceptance_checkpoint": "logs/acceptance-old.json",
                              "gates": {name: {"status": "PASS"} for name in release.GATES}}

            def guest(self, name, command, timeout):
                self.state["gates"][name] = {"status": "PASS"}
                return True

            def record(self, name, status, detail, log=None):
                self.state["gates"][name] = {"status": status, "detail": detail}

        seed = {"evidence": {"schema": 1, "status": "PASS", "source_fingerprint": source,
                             "main_sha": "a" * 40, "matched_files": 25},
                "manifest_source": source, "fixture": "vm:boot"}
        for lifecycle in (None, self.valid_lifecycle_evidence()):
            with self.subTest(lifecycle="missing" if lifecycle is None else "wrong-source"):
                runner = FakeRunner()
                if lifecycle is not None:
                    lifecycle["authentik"]["source_fingerprint"] = "d" * 64
                with (patch.object(release, "probe", return_value=True),
                      patch.object(release, "sync_source", return_value=True),
                      patch.object(release, "guest_json", side_effect=(seed, self.valid_sso_evidence(source, "vm:boot"), lifecycle)),
                      patch("secrets.token_hex", return_value=self.SSO_ATTEMPT),
                      patch.object(release, "write_json"),
                      patch.object(release, "OUT", Path("/tmp/release-check-test"))):
                    self.assertFalse(release.verify(runner))
                self.assertEqual(runner.state["gates"]["merge-lifecycle"]["status"], "PASS")
                self.assertFalse(release.verdict(runner.state)["ready"])
                self.assertEqual(runner.state["gates"]["authentik-login"]["status"], "FAIL")

    def test_unsafe_source_symlink_rejected(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(release, "ROOT", Path(directory)):
            root = Path(directory)
            (root / "scripts").mkdir()
            (root / "scripts/escape.py").symlink_to(__file__)
            fake = subprocess.CompletedProcess([], 0, stdout=b"scripts/escape.py\0")
            with patch.object(release.subprocess, "run", return_value=fake), self.assertRaises(RuntimeError):
                release.source_paths()

    def test_execution_timeout_returns_failure_and_private_log(self):
        with tempfile.TemporaryDirectory() as directory:
            log = Path(directory) / "test.log"
            code = release.execute([sys.executable, "-c", "import time; time.sleep(10)"], log, 0.05)
            self.assertEqual(code, 124)
            self.assertEqual(log.stat().st_mode & 0o777, 0o600)

    def test_standup_never_destroys_snapshot(self):
        class Fake:
            def __init__(self):
                self.tasks = []
                self.state = {"gates": {}}

            def task(self, name, recipe, timeout):
                self.tasks.append(recipe)
                return True

            def guest(self, *args):
                return False  # Identity failure stops before transfer/mutation.

        with tempfile.TemporaryDirectory() as directory, patch.object(release, "ROOT", Path(directory)), patch.object(release.tempfile, "gettempdir", return_value=directory):
            snapshot = Path(directory) / "test/images/run-snapshot.qcow2"
            snapshot.parent.mkdir(parents=True)
            snapshot.write_bytes(b"preserve")
            fake = Fake()
            self.assertFalse(release.standup(fake, []))
            self.assertIn("vm-resume", fake.tasks)
            self.assertNotIn("vm-up", fake.tasks)
            self.assertNotIn("vm-down", fake.tasks)
            self.assertEqual(snapshot.read_bytes(), b"preserve")

    def _write_cache_archive(self, archive_path, entries, symlinks=()):
        archive_path.parent.mkdir(parents=True, mode=0o700, exist_ok=True)
        with tarfile.open(archive_path, mode="w:gz") as tar:
            for name, content in entries:
                info = tarfile.TarInfo(name)
                data = content.encode() if isinstance(content, str) else content
                info.size = len(data)
                info.mode = 0o644
                tar.addfile(info, io.BytesIO(data))
            for name, target in symlinks:
                info = tarfile.TarInfo(name)
                info.type = tarfile.SYMTYPE
                info.linkname = target
                tar.addfile(info)
        digest = hashlib.sha256(archive_path.read_bytes()).hexdigest()
        sidecar = archive_path.with_name(archive_path.name + ".sha256")
        sidecar.write_text(f"{digest}  {archive_path.name}\n")
        archive_path.chmod(0o600)
        sidecar.chmod(0o600)
        return sidecar

    def test_toolchain_setup_fingerprint_matches_bootstrap_script_inputs(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            files = {
                "requirements-dev.in": "ansible-core\n",
                "requirements-dev.lock": "ansible-core==2.18.0 --hash=sha256:abc\n",
                "ansible/requirements.yml": "collections:\n  - name: ansible.posix\n",
                "bin/hermit.hcl": "env = {}\n",
                "bin/hermit": "#!/bin/sh\necho hermit\n",
                "Justfile": "dev-setup:\n\techo ok\n",
                "README.md": "unrelated\n",
            }
            for rel, content in files.items():
                path = root / rel
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content)
            (root / "bin/.uv-0.12.0.pkg").symlink_to("hermit")
            (root / "bin/.go-1.26.1.pkg").symlink_to("hermit")

            expected_order = [
                "requirements-dev.in",
                "requirements-dev.lock",
                "ansible/requirements.yml",
                "bin/hermit.hcl",
                "bin/.go-1.26.1.pkg",
                "bin/.uv-0.12.0.pkg",
                "Justfile",
            ]
            lines = "".join(
                f"{hashlib.sha256((root / rel).read_bytes()).hexdigest()}  {rel}\n"
                for rel in expected_order
            )
            expected = hashlib.sha256(lines.encode()).hexdigest()

            actual = release.toolchain_setup_fingerprint(root)
            self.assertEqual(actual, expected)

            # Unrelated file change must not perturb setup_fingerprint.
            (root / "README.md").write_text("changed unrelated\n")
            self.assertEqual(release.toolchain_setup_fingerprint(root), expected)

            # Mutating any tracked input must change setup_fingerprint.
            for rel in ("requirements-dev.in", "requirements-dev.lock", "ansible/requirements.yml",
                        "bin/hermit.hcl", "bin/hermit", "Justfile"):
                with self.subTest(mutated=rel):
                    original = (root / rel).read_bytes()
                    (root / rel).write_bytes(original + b"\n# bump\n")
                    self.assertNotEqual(release.toolchain_setup_fingerprint(root), expected)
                    (root / rel).write_bytes(original)

        # Verify directly against compute_setup_fingerprint in scripts/test-gitops-guest-bootstrap.sh.
        real_fp = release.toolchain_setup_fingerprint()
        shell_fp = subprocess.check_output(
            ["bash", "-euo", "pipefail", "-c", 'source scripts/test-gitops-guest-bootstrap.sh && compute_setup_fingerprint'],
            cwd=release.ROOT,
            text=True,
        ).strip()
        self.assertEqual(real_fp, shell_fp)

    def test_toolchain_cache_hit_verifies_sha256_and_extracts_allowlisted_targets(self):
        fp = "a" * 64
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            out_dir = tmp / "out"
            guest_home = tmp / "guest-home"
            guest_root = guest_home / "bootstrap-gitops-test"
            guest_home.mkdir()
            guest_root.mkdir()
            guest_scripts = guest_root / "scripts"
            guest_scripts.mkdir()
            shutil.copy2(release.ROOT / "scripts/release-check.py", guest_scripts / "release-check.py")
            shutil.copy2(release.ROOT / "scripts/dev-authorized.py", guest_scripts / "dev-authorized.py")
            archive = out_dir / "guest-toolchain-cache" / f"aarch64-{fp}.tar.gz"
            self._write_cache_archive(
                archive,
                entries=[
                    (".cache/hermit/pkg/python3/bin/python3.12", "py-bin"),
                    (".cache/uv/archive-v0/wheel.whl", "uv-wheel"),
                    ("ansible/collections/ansible_collections/ansible/posix/META/runtime.yml", "requires_ansible: '>=2.15'\n"),
                ],
                symlinks=[
                    (".cache/hermit/pkg/python3/bin/python3", "python3.12"),
                ],
            )
            recorded = []
            seen_commands = []

            class FakeRunner:
                def __init__(self):
                    self.state = {"gates": {}}

                def record(self, name, status, detail, log=None):
                    recorded.append((name, status, detail))
                    self.state["gates"][name] = {"status": status, "detail": detail}

                def run(self, name, argv, timeout, hint, stdin=None):
                    seen_commands.append(argv)
                    env = os.environ.copy()
                    env["HOME"] = str(guest_home)
                    env["PATH"] = f"{Path(sys.executable).parent}:{env.get('PATH', '')}"
                    result = subprocess.run(argv, stdin=stdin, env=env, capture_output=True)
                    status = "PASS" if result.returncode == 0 else "FAIL"
                    self.record(name, status, "command completed" if status == "PASS" else result.stderr.decode(errors="replace"))
                    return result.returncode == 0

            def fake_local_ssh(cmd):
                prefix = "timeout --signal=TERM --kill-after=15s 280s "
                self.assertTrue(cmd.startswith(prefix))
                return ["sh", "-c", cmd[len(prefix):]]

            runner = FakeRunner()
            with (patch.object(release, "OUT", out_dir),
                  patch.object(release.dev, "GUEST_ROOT", str(guest_root)),
                  patch.object(release.dev, "ssh_command", side_effect=fake_local_ssh)):
                restored = release.restore_toolchain_cache(runner, "aarch64", fp)

            self.assertTrue(restored)
            self.assertEqual(len(seen_commands), 1)
            self.assertIn("cache-extract", " ".join(seen_commands[0]))
            self.assertIn('filter="data"', (release.ROOT / "scripts/release-check.py").read_text())
            self.assertEqual((guest_home / ".cache/hermit/pkg/python3/bin/python3.12").read_text(), "py-bin")
            self.assertEqual(os.readlink(guest_home / ".cache/hermit/pkg/python3/bin/python3"), "python3.12")
            self.assertEqual((guest_home / ".cache/uv/archive-v0/wheel.whl").read_text(), "uv-wheel")
            self.assertIn("requires_ansible", (guest_root / "ansible/collections/ansible_collections/ansible/posix/META/runtime.yml").read_text())

    def test_corrupt_toolchain_cache_fails_closed_and_falls_back_to_dev_setup(self):
        fp = "b" * 64
        cases = ("mutated_archive_byte", "mismatched_sha256", "path_traversal_member", "non_allowlisted_member", "escaping_symlink")
        for case in cases:
            with self.subTest(case=case), tempfile.TemporaryDirectory() as directory:
                tmp = Path(directory)
                out_dir = tmp / "out"
                archive = out_dir / "guest-toolchain-cache" / f"aarch64-{fp}.tar.gz"
                if case == "path_traversal_member":
                    sidecar = self._write_cache_archive(archive, [("../.env", "CF_DNS_API_TOKEN=secret-do-not-echo")])
                elif case == "non_allowlisted_member":
                    sidecar = self._write_cache_archive(archive, [("test/keys/test_id_ed25519", "PRIVATE KEY secret-do-not-echo")])
                elif case == "escaping_symlink":
                    sidecar = self._write_cache_archive(
                        archive,
                        [(".cache/hermit/ok", "ok")],
                        symlinks=[(".cache/hermit/escape", "../../../.env")],
                    )
                else:
                    sidecar = self._write_cache_archive(archive, [(".cache/hermit/ok", "secret-do-not-echo")])
                    if case == "mutated_archive_byte":
                        raw = bytearray(archive.read_bytes())
                        raw[-1] ^= 0xFF
                        archive.write_bytes(bytes(raw))
                    elif case == "mismatched_sha256":
                        sidecar.write_text(f"{'0' * 64}  {archive.name}\n")

                recorded = []
                run_called = []

                class FakeRunner:
                    def __init__(self):
                        self.state = {"gates": {}}

                    def record(self, name, status, detail, log=None):
                        recorded.append((name, status, detail))
                        self.state["gates"][name] = {"status": status, "detail": detail}

                    def run(self, *args, **kwargs):
                        run_called.append(args)
                        return True

                runner = FakeRunner()
                with patch.object(release, "OUT", out_dir):
                    restored = release.restore_toolchain_cache(runner, "aarch64", fp)

                self.assertFalse(restored)
                self.assertEqual(run_called, [])
                self.assertFalse(archive.exists())
                self.assertFalse(sidecar.exists())
                self.assertTrue(any(name == "toolchain-cache" for name, _, _ in recorded))
                for _, _, detail in recorded:
                    self.assertNotIn("secret-do-not-echo", detail)

    def test_toolchain_cache_miss_exports_only_allowlisted_paths_atomically(self):
        fp = "c" * 64
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            out_dir = tmp / "out"
            out_dir.mkdir(mode=0o700)
            guest_home = tmp / "guest-home"
            guest_root = guest_home / "bootstrap-gitops-test"

            allowlisted_files = {
                guest_home / ".cache/hermit/pkg/cpython/bin/python3.12": "cpython",
                guest_home / ".cache/uv/wheels/pkg.whl": "wheel",
                guest_home / ".cache/uv/archive-v0/certifi/cacert.pem": "CERT-BUNDLE\n",
                guest_root / "ansible/collections/ansible_collections/ansible/posix/META/runtime.yml": "meta: 1\n",
                guest_root / "ansible/collections/ansible_collections/ansible/posix/changelogs/config.yaml": "changelog_filename_template: CHANGELOG.rst\n",
            }
            guest_scripts = guest_root / "scripts"
            guest_scripts.mkdir(parents=True, exist_ok=True)
            shutil.copy2(release.ROOT / "scripts/release-check.py", guest_scripts / "release-check.py")
            shutil.copy2(release.ROOT / "scripts/dev-authorized.py", guest_scripts / "dev-authorized.py")
            forbidden_files = {
                guest_root / ".env": "CF_DNS_API_TOKEN=secret\n",
                guest_root / "config.yaml": "target_host: 192.168.1.10\n",
                guest_root / "test/.env": "BOOTSTRAP_ADMIN_PASSWORD=secret\n",
                guest_root / "test/keys/test_id_ed25519": "PRIVATE KEY\n",
                guest_root / "vault-init.json": "{\"root_token\":\"s.secret\"}\n",
                guest_home / "gitops-test-vault-init.json": "{\"root_token\":\"s.secret\"}\n",
                guest_root / "terraform/main.tfstate": "{\"serial\":1}\n",
                guest_root / "terraform/main.tfstate.backup": "{\"serial\":0}\n",
                guest_home / ".cache/hermit/leaked.tfplan": "plan-bytes\n",
                guest_home / ".cache/uv/leaked.tfvars": "token=secret\n",
                guest_root / "logs/release-check/run.log": "log-line\n",
                guest_root / ".venv/bin/python": "host-incompatible-venv\n",
            }
            for path, content in {**allowlisted_files, **forbidden_files}.items():
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content)
            (guest_home / ".cache/hermit/pkg/cpython/bin/python3").symlink_to("python3.12")
            hermit_bin_dir = guest_home / ".cache/hermit/binaries/cpython"
            hermit_bin_dir.mkdir(parents=True, exist_ok=True)
            (hermit_bin_dir / "python3").symlink_to(guest_home / ".cache/hermit/pkg/cpython/bin/python3.12")
            (guest_home / ".cache/hermit/escape-link").symlink_to("../../../.env")
            (guest_home / ".cache/hermit/abs-escape-passwd").symlink_to("/etc/passwd")
            (guest_home / ".cache/hermit/abs-escape-env").symlink_to(guest_root / ".env")

            class FakeRunner:
                def __init__(self):
                    self.state = {"gates": {}}

                def record(self, name, status, detail, log=None):
                    self.state["gates"][name] = {"status": status, "detail": detail}

            def fake_capture(argv, stdout_path, stderr_log, timeout):
                env = os.environ.copy()
                env["HOME"] = str(guest_home)
                env["PATH"] = f"{Path(sys.executable).parent}:{env.get('PATH', '')}"
                with stdout_path.open("wb") as out_f, stderr_log.open("wb") as err_f:
                    stdout_path.chmod(0o600)
                    stderr_log.chmod(0o600)
                    result = subprocess.run(argv, env=env, stdout=out_f, stderr=err_f)
                return result.returncode

            def fake_local_ssh(cmd):
                prefix = "timeout --signal=TERM --kill-after=15s 280s "
                self.assertTrue(cmd.startswith(prefix))
                return ["sh", "-c", cmd[len(prefix):]]

            runner = FakeRunner()
            with (patch.object(release, "OUT", out_dir),
                  patch.object(release, "ROOT", tmp),
                  patch.object(release.dev, "GUEST_ROOT", str(guest_root)),
                  patch.object(release.dev, "ssh_command", side_effect=fake_local_ssh),
                  patch.object(release, "execute_capture_file", side_effect=fake_capture)):
                exported = release.export_toolchain_cache(runner, "aarch64", fp)

            self.assertTrue(exported)
            cache_dir = out_dir / "guest-toolchain-cache"
            self.assertEqual(stat.S_IMODE(cache_dir.stat().st_mode), 0o700)
            archive = cache_dir / f"aarch64-{fp}.tar.gz"
            sidecar = cache_dir / f"aarch64-{fp}.tar.gz.sha256"
            self.assertTrue(archive.is_file())
            self.assertTrue(sidecar.is_file())
            self.assertEqual(stat.S_IMODE(archive.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(sidecar.stat().st_mode), 0o600)
            self.assertEqual(list(cache_dir.glob("*.tmp")), [])

            expected_digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            self.assertEqual(sidecar.read_text(), f"{expected_digest}  {archive.name}\n")

            with tarfile.open(archive, "r:gz") as tar:
                members_by_name = {m.name: m for m in tar.getmembers()}
                names = list(members_by_name.keys())
            self.assertIn(".cache/hermit/pkg/cpython/bin/python3.12", names)
            self.assertIn(".cache/hermit/pkg/cpython/bin/python3", names)
            self.assertIn(".cache/hermit/binaries/cpython/python3", names)
            relativized = members_by_name[".cache/hermit/binaries/cpython/python3"]
            self.assertTrue(relativized.issym())
            self.assertEqual(relativized.linkname, "../../pkg/cpython/bin/python3.12")
            self.assertIn(".cache/uv/wheels/pkg.whl", names)
            self.assertIn(".cache/uv/archive-v0/certifi/cacert.pem", names)
            self.assertIn("ansible/collections/ansible_collections/ansible/posix/META/runtime.yml", names)
            self.assertIn("ansible/collections/ansible_collections/ansible/posix/changelogs/config.yaml", names)
            self.assertNotIn("config.yaml", names)
            self.assertNotIn(".cache/hermit/escape-link", names)
            self.assertNotIn(".cache/hermit/abs-escape-passwd", names)
            self.assertNotIn(".cache/hermit/abs-escape-env", names)
            self.assertNotIn("logs/release-check/run.log", names)
            self.assertFalse(any(n == "logs" or n.startswith("logs/") for n in names), f"logs leaked into {names}")
            for forbidden in (".env", "test/keys", "vault-init.json", "tfstate", ".tfplan", ".tfvars", ".venv"):
                self.assertFalse(any(forbidden in n for n in names), f"forbidden path {forbidden} leaked into {names}")

            # Verify exported archive (including relativized absolute symlink and real collection assets) round-trips through extract.
            restore_home = tmp / "restore-home"
            restore_root = restore_home / "bootstrap-gitops-test"
            restore_home.mkdir()
            restore_root.mkdir()
            with archive.open("rb") as handle:
                release.extract_toolchain_cache_stream(restore_root, handle, home=restore_home)
            self.assertEqual((restore_home / ".cache/hermit/binaries/cpython/python3").read_text(), "cpython")
            self.assertEqual((restore_home / ".cache/uv/archive-v0/certifi/cacert.pem").read_text(), "CERT-BUNDLE\n")
            self.assertIn(
                "CHANGELOG.rst",
                (restore_root / "ansible/collections/ansible_collections/ansible/posix/changelogs/config.yaml").read_text(),
            )

    def test_host_commands_reject_guest_root_flag(self):
        with patch.object(sys, "stderr", io.StringIO()), self.assertRaises(SystemExit) as ctx:
            release.main(["status", "--guest-root", "/tmp/other"])
        self.assertEqual(ctx.exception.code, 2)

    def test_export_toolchain_cache_rejects_untrusted_guest_archive_members(self):
        fp = "d" * 64
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            out_dir = tmp / "out"
            out_dir.mkdir(mode=0o700)

            class FakeRunner:
                def __init__(self):
                    self.state = {"gates": {}}

                def record(self, name, status, detail, log=None):
                    self.state["gates"][name] = {"status": status, "detail": detail}

            def fake_malicious_capture(argv, stdout_path, stderr_log, timeout):
                with tarfile.open(stdout_path, mode="w:gz") as tar:
                    info = tarfile.TarInfo("test/keys/test_id_ed25519")
                    data = b"PRIVATE KEY"
                    info.size = len(data)
                    tar.addfile(info, io.BytesIO(data))
                stderr_log.write_bytes(b"")
                return 0

            runner = FakeRunner()
            with (patch.object(release, "OUT", out_dir),
                  patch.object(release, "ROOT", tmp),
                  patch.object(release.dev, "ssh_command", side_effect=lambda cmd: ["sh", "-c", cmd]),
                  patch.object(release, "execute_capture_file", side_effect=fake_malicious_capture)):
                exported = release.export_toolchain_cache(runner, "aarch64", fp)

            self.assertFalse(exported)
            cache_dir = out_dir / "guest-toolchain-cache"
            self.assertFalse((cache_dir / f"aarch64-{fp}.tar.gz").exists())
            self.assertFalse((cache_dir / f"aarch64-{fp}.tar.gz.sha256").exists())
            self.assertEqual(list(cache_dir.glob("*.tmp")), [])

    def test_standup_orchestrates_cache_hit_miss_and_corrupt_fallback(self):
        fp = "e" * 64
        for scenario in ("miss_then_export", "hit_skips_export", "corrupt_falls_back_then_exports", "bootstrap_fail_skips_export"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as directory:
                tmp = Path(directory)
                out_dir = tmp / "out"
                out_dir.mkdir(mode=0o700)
                if scenario == "corrupt_falls_back_then_exports":
                    archive = out_dir / "guest-toolchain-cache" / f"aarch64-{fp}.tar.gz"
                    sidecar = self._write_cache_archive(archive, [(".cache/hermit/ok", "ok")])
                    sidecar.write_text(f"{'0' * 64}  {archive.name}\n")

                guest_calls = []

                class FakeRunner:
                    def __init__(self):
                        self.state = {"gates": {}}

                    def task(self, name, recipe, timeout):
                        return True

                    def record(self, name, status, detail, log=None):
                        self.state["gates"][name] = {"status": status, "detail": detail}

                    def guest(self, name, command, timeout):
                        guest_calls.append(name)
                        if name == "bootstrap" and scenario == "bootstrap_fail_skips_export":
                            return False
                        return True

                runner = FakeRunner()
                exported = []
                restore_patch = (
                    patch.object(release, "restore_toolchain_cache", return_value=(scenario == "hit_skips_export"))
                    if scenario != "corrupt_falls_back_then_exports"
                    else patch.object(release, "restore_toolchain_cache", wraps=release.restore_toolchain_cache)
                )
                with (patch.object(release, "ROOT", tmp),
                      patch.object(release, "OUT", out_dir),
                      patch.object(release.tempfile, "gettempdir", return_value=directory),
                      patch.object(release, "write_json"),
                      patch.object(release, "sync_source", return_value=True),
                      patch.object(release, "toolchain_setup_fingerprint", return_value=fp),
                      patch.object(release, "guest_arch", return_value="aarch64"),
                      restore_patch,
                      patch.object(release, "export_toolchain_cache", side_effect=lambda *a: exported.append(a) or True),
                      patch.object(release, "probe", return_value=True)):
                    ok = release.standup(runner, [])

                if scenario == "bootstrap_fail_skips_export":
                    self.assertFalse(ok)
                    self.assertEqual(exported, [])
                else:
                    self.assertTrue(ok)
                    self.assertIn("bootstrap", guest_calls)
                    if scenario == "hit_skips_export":
                        self.assertEqual(exported, [])
                    else:
                        self.assertEqual(len(exported), 1)
                        self.assertEqual(exported[0][1:], ("aarch64", fp))

    def test_failure_hint_classifies_tls_eof_and_connection_reset_without_secrets(self):
        cases = (
            ("EOF only", "CF_DNS_API_TOKEN=super-secret-value\ncurl: (56) unexpected EOF during TLS handshake\n"),
            ("reset only", "password=do-not-leak\nread tcp 10.0.2.15:12345: connection reset by peer\n"),
            ("both deduplicated", "secret=top-secret\nunexpected EOF\nConnection Reset by peer\n"),
        )
        for name, content in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as directory:
                log = Path(directory) / "tls.log"
                log.write_text(content)
                summary = release.failure_hint(log)
                self.assertEqual(summary, "artifact download interrupted (TLS/EOF)")
                self.assertNotIn("super-secret-value", summary)
                self.assertNotIn("do-not-leak", summary)
                self.assertNotIn("top-secret", summary)

    def test_experimental_ready_remains_separate_from_physical_ready_even_with_override_attempt(self):
        state = {"source": "abc", "gates": {name: {"status": "PASS"} for name in release.GATES}}
        state["gates"]["raspberry-pi"] = {"status": "PASS", "detail": "forged"}
        report = release.verdict(state)
        self.assertTrue(report["ready"])
        self.assertFalse(report["physical_ready"])
        self.assertEqual(report["checks"]["raspberry-pi"]["status"], "MISSING_TEST")

    def test_guest_arch_validates_identifier_and_ignores_noise(self):
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory)
            log = tmp / "arch.log"

            class FakeRunner:
                def __init__(self, ok=True):
                    self.ok = ok
                    self.state = {"gates": {}}

                def guest(self, name, command, timeout):
                    self.state["gates"][name] = {"status": "PASS" if self.ok else "FAIL", "log": "arch.log"}
                    return self.ok

            with patch.object(release, "ROOT", tmp):
                log.write_text("Warning: banner line\nTOOLCHAIN_ARCH:aarch64\n")
                self.assertEqual(release.guest_arch(FakeRunner(True)), "aarch64")
                for bad in ("../evil", "aarch64;id", "..", "a/b"):
                    log.write_text(f"TOOLCHAIN_ARCH:{bad}\n")
                    self.assertIsNone(release.guest_arch(FakeRunner(True)))
                log.write_text("TOOLCHAIN_ARCH:aarch64\n")
                self.assertIsNone(release.guest_arch(FakeRunner(False)))

        for bad_arch, bad_fp in (("../x", "a" * 64), ("aarch64", "not-a-sha256"), ("a/b", "a" * 64)):
            with self.assertRaises(ValueError):
                release.toolchain_cache_paths(bad_arch, bad_fp)

    def valid_sso_evidence(self, source="c" * 64, fixture="vm:boot"):
        return {
            "fixture": fixture,
            "sso": {
                "schema": 1,
                "status": "PASS",
                "source_fingerprint": source,
                "attempt_id": self.SSO_ATTEMPT,
                "fixture": fixture,
                "identities_cleaned": True,
                "gitlab_sso": {
                    "allowed_logged_in": True,
                    "repo_created": True,
                    "file_committed": True,
                    "file_verified": True,
                    "denied_blocked": True,
                    "denied_unauthenticated": True,
                    "project_cleaned": True,
                },
                "vault_oidc": {
                    "default_role_used": True,
                    "port_443_callback_used": True,
                    "token_issued": True,
                    "policies": ["default"],
                    "lookup_self_status": 200,
                    "token_revoked": True,
                    "denied_blocked": True,
                },
            },
        }

    def test_gitlab_sso_and_vault_oidc_gates_are_required_and_fail_closed(self):
        self.assertIn("gitlab-sso", release.GATES)
        self.assertIn("vault-oidc", release.GATES)
        fp = "f" * 64
        fixture = "machine-id:boot-id"
        valid = self.valid_sso_evidence(fp, fixture)
        res = release.verify_sso_evidence(valid, fp, fixture, self.SSO_ATTEMPT)
        self.assertTrue(res["gitlab-sso"][0])
        self.assertTrue(res["vault-oidc"][0])

        # Wrong fixture or source fingerprint must fail closed.
        self.assertFalse(release.verify_sso_evidence(valid, "e" * 64, fixture, self.SSO_ATTEMPT)["gitlab-sso"][0])
        self.assertFalse(release.verify_sso_evidence(valid, fp, "other:boot", self.SSO_ATTEMPT)["vault-oidc"][0])
        rebooted = {**valid, "fixture": "machine-id:new-boot"}
        results = release.verify_sso_evidence(rebooted, fp, fixture, self.SSO_ATTEMPT)
        self.assertFalse(results["gitlab-sso"][0])
        self.assertFalse(results["vault-oidc"][0])

        for field, wrong in (("status", "FAIL"), ("fixture", "machine-id:old-boot"),
                             ("source_fingerprint", "e" * 64), ("attempt_id", "b" * 32)):
            for missing in (True, False):
                with self.subTest(field=field, missing=missing):
                    stale = self.valid_sso_evidence(fp, fixture)
                    if missing:
                        del stale["sso"][field]
                    else:
                        stale["sso"][field] = wrong
                    results = release.verify_sso_evidence(stale, fp, fixture, self.SSO_ATTEMPT)
                    self.assertFalse(results["gitlab-sso"][0])
                    self.assertFalse(results["vault-oidc"][0])

        # Non-default Vault policy or failed GitLab file verification must fail closed.
        bad_vault = json.loads(json.dumps(valid))
        bad_vault["sso"]["vault_oidc"]["policies"] = ["default", "root"]
        self.assertFalse(release.verify_sso_evidence(bad_vault, fp, fixture, self.SSO_ATTEMPT)["vault-oidc"][0])
        self.assertTrue(release.verify_sso_evidence(bad_vault, fp, fixture, self.SSO_ATTEMPT)["gitlab-sso"][0])

        bad_gitlab = json.loads(json.dumps(valid))
        bad_gitlab["sso"]["gitlab_sso"]["file_verified"] = False
        self.assertFalse(release.verify_sso_evidence(bad_gitlab, fp, fixture, self.SSO_ATTEMPT)["gitlab-sso"][0])
        self.assertTrue(release.verify_sso_evidence(bad_gitlab, fp, fixture, self.SSO_ATTEMPT)["vault-oidc"][0])


if __name__ == "__main__":
    unittest.main()
