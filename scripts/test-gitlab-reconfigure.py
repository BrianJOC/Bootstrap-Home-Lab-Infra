"""Run GitLab reconciliation locally with synthetic inputs and a counting gitlab-ctl."""

import os
from pathlib import Path
import secrets
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
ROLE = ROOT / "ansible/roles/gitlab_install"


class GitLabReconfigureTest(unittest.TestCase):
    def test_reconfigure_only_when_needed(self):
        with tempfile.TemporaryDirectory(prefix="gitlab-reconfigure-") as directory:
            work = Path(directory)
            config = work / "gitlab"
            ca_dir = work / "certificates"
            runtime = work / "runtime"
            for path in (config, ca_dir, runtime):
                path.mkdir()
            db = runtime / "gitlab-db-password"
            oidc = runtime / "gitlab-oidc-secret"
            db.write_text(secrets.token_hex())
            oidc.write_text(secrets.token_hex())

            # Exercise the same tasks as day2.yml, remapping host paths and ownership.
            tasks = (ROLE / "tasks/reconcile.yml").read_text()
            tasks = tasks.replace("/usr/local/share/ca-certificates", str(ca_dir))
            tasks = tasks.replace("/etc/bootstrap-home-infra", str(runtime))
            tasks = tasks.replace("owner: root", f'owner: "{os.getuid()}"')
            tasks = tasks.replace("group: root", f'group: "{os.getgid()}"')
            (work / "reconcile.yml").write_text(tasks)
            (work / "gitlab.rb.j2").write_text((ROLE / "templates/gitlab.rb.j2").read_text())
            (work / "play.yml").write_text(f"""---
- hosts: localhost
  gather_facts: false
  connection: local
  vars:
    ansible_python_interpreter: "{{{{ ansible_playbook_python }}}}"
    bootstrap_server_ip: 127.0.0.1
    service_data_root: ""
    gitlab_config_dir: "{config}"
  tasks:
    - ansible.builtin.include_tasks: reconcile.yml
""")
            stub = work / "gitlab-ctl"
            stub.write_text("""#!/bin/sh
set -eu
cd "$(dirname "$0")"
echo "$1" >> calls
if test -f interrupt; then
    cat runtime/gitlab-oidc-secret >&2
    exit 1
fi
""")
            stub.chmod(0o700)

            def reconcile(count, *, interrupted=False, domain="lab.test"):
                result = subprocess.run(
                    [ROOT / ".venv/bin/ansible-playbook", "-i", "localhost,", "play.yml",
                     "-e", f"internal_domain={domain}"],
                    cwd=work, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                    env={**os.environ, "HOME": str(work), "PATH": f"{work}:{os.environ['PATH']}",
                         "ANSIBLE_LOCAL_TEMP": str(work / "local"),
                         "ANSIBLE_REMOTE_TEMP": str(work / "remote")},
                    timeout=90,
                )
                for path in (db, oidc):
                    if path.read_text() in result.stdout:
                        self.fail("Ansible exposed a runtime secret")
                self.assertEqual(result.returncode, 2 if interrupted else 0, result.stdout)
                self.assertEqual((work / "calls").read_text().splitlines(), ["reconfigure"] * count)

                if interrupted:
                    self.assertFalse((runtime / "gitlab-reconfigured").exists())

            reconcile(1)
            reconcile(1)  # No custom CA
            stamp = runtime / "gitlab-reconfigured"
            self.assertEqual(stamp.stat().st_mode & 0o777, 0o600)
            for path in (db, oidc):
                if path.read_text() in stamp.read_text():
                    self.fail("Success marker exposed a runtime secret")

            ca = ca_dir / "acme-test-ca.crt"
            ca.write_text("first CA")
            reconcile(2)
            reconcile(2)
            ca.write_text("rotated CA")
            reconcile(3)
            db.write_text(secrets.token_hex())
            reconcile(4)
            oidc.write_text(secrets.token_hex())
            (work / "interrupt").touch()
            reconcile(5, interrupted=True)
            (work / "interrupt").unlink()
            reconcile(6)  # Inputs already on disk, last attempt failed
            reconcile(6)
            (work / "interrupt").touch()
            reconcile(7, interrupted=True, domain="changed.test")
            (work / "interrupt").unlink()
            reconcile(8, domain="changed.test")
            reconcile(8, domain="changed.test")


if __name__ == "__main__":
    unittest.main()
