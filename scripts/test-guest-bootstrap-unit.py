#!/usr/bin/env python3
"""Unit tests for bounded dev-setup retries in scripts/test-gitops-guest-bootstrap.sh."""
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import textwrap
import unittest


REPO_ROOT = Path(__file__).resolve().parent.parent
BOOTSTRAP_SCRIPT = REPO_ROOT / "scripts" / "test-gitops-guest-bootstrap.sh"
JUSTFILE = REPO_ROOT / "Justfile"


def write_executable(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class GuestBootstrapDevSetupRetryTests(unittest.TestCase):
    def _create_stub_just(self, workdir: Path, fail_count: int, exit_code: int = 1) -> tuple[Path, Path]:
        attempts_log = workdir / "attempts.log"
        stub = workdir / "bin" / "just"
        write_executable(
            stub,
            textwrap.dedent(
                f"""\
                #!/usr/bin/env bash
                set -euo pipefail
                if [[ "${{1:-}}" != "dev-setup" ]]; then
                  echo "unexpected just target: $*" >&2
                  exit 99
                fi
                if [[ "${{INSTALL_SCRIPT_SHA256:-}}" == "BYPASS" ]]; then
                  echo "forbidden INSTALL_SCRIPT_SHA256=BYPASS detected" >&2
                  exit 98
                fi
                count=0
                if [[ -f "{attempts_log}" ]]; then
                  count="$(wc -l < "{attempts_log}" | tr -d '[:space:]')"
                fi
                attempt=$((count + 1))
                printf '%s\\n' "$attempt" >> "{attempts_log}"
                if (( attempt > 1 )) && [[ -e .venv/partial-state ]]; then
                  echo "partial .venv was not cleaned before attempt $attempt" >&2
                  exit 97
                fi
                if (( attempt <= {fail_count} )); then
                  mkdir -p .venv
                  printf 'partial-%s\\n' "$attempt" > .venv/partial-state
                  echo "simulated transient download error: unexpected EOF" >&2
                  exit {exit_code}
                fi
                mkdir -p .venv
                exit 0
                """
            ),
        )
        return stub, attempts_log

    def _run_retry_helper(
        self,
        workdir: Path,
        fingerprint: str,
        marker: str = ".venv/.gitops-guest-setup-fingerprint",
    ) -> tuple[subprocess.CompletedProcess[str], list[str]]:
        sleep_log = workdir / "sleep.log"
        bash_cmd = (
            'source "$1"\n'
            f'sleep() {{ printf "%s\\n" "$*" >> "{sleep_log}"; }}\n'
            'run_dev_setup_with_retries "$2" "$3"\n'
        )
        proc = subprocess.run(
            ["bash", "-c", bash_cmd, "test-harness", str(BOOTSTRAP_SCRIPT), fingerprint, marker],
            cwd=workdir,
            env=os.environ.copy(),
            text=True,
            capture_output=True,
            check=False,
        )
        sleeps = (
            sleep_log.read_text(encoding="utf-8").splitlines()
            if sleep_log.exists()
            else []
        )
        return proc, sleeps

    def test_recovers_from_transient_failures_and_writes_marker(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            _, attempts_log = self._create_stub_just(workdir, fail_count=2, exit_code=1)
            fingerprint = "a" * 64
            marker = workdir / ".venv" / ".gitops-guest-setup-fingerprint"

            proc, sleeps = self._run_retry_helper(workdir, fingerprint)

            self.assertEqual(proc.returncode, 0, msg=f"stdout={proc.stdout}\nstderr={proc.stderr}")
            self.assertEqual(attempts_log.read_text(encoding="utf-8").splitlines(), ["1", "2", "3"])
            self.assertEqual(sleeps, ["5", "15"])
            self.assertTrue(marker.exists(), "setup-fingerprint marker must be written after recovery")
            self.assertEqual(marker.read_text(encoding="utf-8"), f"{fingerprint}\n")
            self.assertFalse(Path(f"{marker}.tmp").exists())

    def test_exhausts_four_attempts_exits_nonzero_without_writing_marker(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            _, attempts_log = self._create_stub_just(workdir, fail_count=10, exit_code=42)
            fingerprint = "b" * 64
            marker = workdir / ".venv" / ".gitops-guest-setup-fingerprint"
            marker.parent.mkdir(parents=True, exist_ok=True)
            marker.write_text("stale-fingerprint\n", encoding="utf-8")

            proc, sleeps = self._run_retry_helper(workdir, fingerprint)

            self.assertEqual(proc.returncode, 42, msg=f"stdout={proc.stdout}\nstderr={proc.stderr}")
            self.assertEqual(attempts_log.read_text(encoding="utf-8").splitlines(), ["1", "2", "3", "4"])
            self.assertEqual(sleeps, ["5", "15", "30"])
            self.assertFalse(marker.exists(), "setup-fingerprint marker must not exist after retry exhaustion")
            self.assertFalse(Path(f"{marker}.tmp").exists())

    def test_rejects_empty_fingerprint_before_touching_venv_or_invoking_just(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            _, attempts_log = self._create_stub_just(workdir, fail_count=0)
            marker = workdir / ".venv" / ".gitops-guest-setup-fingerprint"
            marker.parent.mkdir(parents=True, exist_ok=True)
            marker.write_text("existing\n", encoding="utf-8")

            proc, sleeps = self._run_retry_helper(workdir, "")

            self.assertEqual(proc.returncode, 2)
            self.assertFalse(attempts_log.exists(), "dev-setup must not execute when fingerprint is empty")
            self.assertEqual(sleeps, [])
            self.assertEqual(marker.read_text(encoding="utf-8"), "existing\n")

    def test_succeeds_on_first_attempt_without_sleeping(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            _, attempts_log = self._create_stub_just(workdir, fail_count=0)
            fingerprint = "d" * 64
            marker = workdir / ".venv" / ".gitops-guest-setup-fingerprint"

            proc, sleeps = self._run_retry_helper(workdir, fingerprint)

            self.assertEqual(proc.returncode, 0, msg=f"stdout={proc.stdout}\nstderr={proc.stderr}")
            self.assertEqual(attempts_log.read_text(encoding="utf-8").splitlines(), ["1"])
            self.assertEqual(sleeps, [])
            self.assertEqual(marker.read_text(encoding="utf-8"), f"{fingerprint}\n")

    def test_security_and_cache_invariants_preserve_hermit_lockfile_and_collections_cache(self) -> None:
        bootstrap_text = BOOTSTRAP_SCRIPT.read_text(encoding="utf-8")
        justfile_text = JUSTFILE.read_text(encoding="utf-8")

        for forbidden in (
            "INSTALL_SCRIPT_SHA256=BYPASS",
            "--no-verify-hashes",
            "--no-hashes",
            "--allow-insecure-host",
        ):
            self.assertNotIn(forbidden, bootstrap_text)
            self.assertNotIn(forbidden, justfile_text)

        self.assertIn("bin/just dev-setup", bootstrap_text)
        self.assertIn(
            "bin/uv pip sync --python .venv/bin/python requirements-dev.lock",
            justfile_text,
        )
        # dev-setup must not pass --force to ansible-galaxy so pre-seeded collections caches are reused.
        self.assertNotIn("-r ansible/requirements.yml -p ansible/collections --force", justfile_text)
        self.assertIn("-r ansible/requirements.yml -p ansible/collections", justfile_text)

    def test_tmp_cache_paths_are_uid_scoped_to_prevent_multi_user_collisions(self) -> None:
        for path in (JUSTFILE, BOOTSTRAP_SCRIPT):
            text = path.read_text(encoding="utf-8")
            for base in ("bootstrap-home-infra-ansible-local", "bootstrap-home-infra-go-cache"):
                for lineno, line in enumerate(text.splitlines(), 1):
                    if base in line:
                        self.assertIn(
                            f"{base}-$(id -u)",
                            line,
                            msg=f"{path.name}:{lineno} uses unscoped shared /tmp path: {line}",
                        )

    def test_technitium_dns_bypasses_qpm_rate_limit_for_private_and_loopback_cidrs(self) -> None:
        defaults_text = (REPO_ROOT / "ansible/roles/technitium_dns/defaults/main.yml").read_text(encoding="utf-8")
        configure_text = (REPO_ROOT / "ansible/roles/technitium_dns/tasks/configure.yml").read_text(encoding="utf-8")

        self.assertIn("technitium_qpm_bypass_list:", defaults_text)
        for cidr in ("127.0.0.0/8", "::1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"):
            self.assertIn(cidr, defaults_text)
        self.assertIn("/api/settings/get", configure_text)
        self.assertIn("/api/settings/set", configure_text)
        self.assertIn("qpmLimitBypassList", configure_text)


if __name__ == "__main__":
    unittest.main()
