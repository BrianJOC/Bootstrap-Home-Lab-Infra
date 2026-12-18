"""Unit tests for scripts/test-gitops-guest-sso.py without mutating a live guest."""
import http.cookiejar
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import urllib.error


ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("guest_sso", ROOT / "scripts/test-gitops-guest-sso.py")
sso = importlib.util.module_from_spec(SPEC)
if SPEC.loader is not None and (ROOT / "scripts/test-gitops-guest-sso.py").exists():
    SPEC.loader.exec_module(sso)


class GuestSSOUnitTests(unittest.TestCase):
    def setUp(self):
        self.assertTrue((ROOT / "scripts/test-gitops-guest-sso.py").exists(), "scripts/test-gitops-guest-sso.py missing")
        self.assertFalse(hasattr(sso, "_LAST_SESSION_JAR"), "must not store mutable global session jar")

    def test_evidence_captures_guest_identity_at_write_time(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "proof.json"
            with patch.object(Path, "read_text", autospec=True, side_effect=["machine\n", "boot\n"]) as read:
                sso.write_evidence(path, {"fixture": "stale:identity"})
            self.assertEqual(json.loads(path.read_text())["fixture"], "machine:boot")
            self.assertEqual([str(c.args[0]) for c in read.call_args_list],
                             ["/etc/machine-id", "/proc/sys/kernel/random/boot_id"])
            for identity in (["", "boot"], ["machine", "\n"]):
                with patch.object(Path, "read_text", side_effect=identity), self.assertRaises(sso.CheckFailure):
                    sso.write_evidence(path, {})

    def test_invalid_attempt_rejected_before_reading_credentials(self):
        with (patch.object(sso, "require_guest"), patch.object(Path, "read_text") as read,
              self.assertRaisesRegex(sso.CheckFailure, "attempt")):
            sso.main(["--source-fingerprint", "c" * 64, "--attempt-id", "bad"])
        read.assert_not_called()

    def test_failed_guest_run_records_attempt_and_source(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "proof.json"
            with (patch.object(sso, "require_guest"),
                  patch.object(Path, "read_text", side_effect=["mock", "mock", "machine", "boot"]),
                  patch.object(sso, "create_identities", side_effect=sso.CheckFailure("creation failed")),
                  patch.object(sso, "cleanup_authentik_identities", return_value=True),
                  patch.object(sso, "cleanup_gitlab_artifacts", return_value=True),
                  self.assertRaisesRegex(sso.CheckFailure, "creation failed")):
                sso.main(["--source-fingerprint", "c" * 64, "--attempt-id", "a" * 32,
                          "--evidence", str(path)])
            proof = json.loads(path.read_text())
            self.assertEqual(proof["attempt_id"], "a" * 32)
            self.assertEqual(proof["fixture"], "machine:boot")
            self.assertEqual(proof["source_fingerprint"], "c" * 64)
            self.assertEqual(proof["status"], "FAIL")

    def test_extract_csrf_and_omniauth_action(self):
        html = (
            '<html><head><meta name="csrf-token" content="tok_12345" /></head>'
            '<body><form action="/users/auth/openid_connect" method="post"></form></body></html>'
        )
        self.assertEqual(sso.extract_csrf_token(html), "tok_12345")
        self.assertTrue(sso.has_omniauth_form(html))
        self.assertFalse(sso.has_omniauth_form("<html><body>no oauth</body></html>"))
        with self.assertRaises(sso.CheckFailure):
            sso.extract_csrf_token("<html><head></head></html>")

    def test_extract_vault_callback_params_accepts_port_443_and_rejects_wrong_origin_or_port(self):
        good = "https://vault.lab.test/ui/vault/auth/oidc/oidc/callback?state=st_abc&code=cd_xyz"
        self.assertEqual(sso.extract_vault_callback_params(good), ("st_abc", "cd_xyz"))

        for bad in (
            "https://vault.lab.test:8200/ui/vault/auth/oidc/oidc/callback?state=st_abc&code=cd_xyz",
            "http://vault.lab.test/ui/vault/auth/oidc/oidc/callback?state=st_abc&code=cd_xyz",
            "http://localhost:8250/oidc/callback?state=st_abc&code=cd_xyz",
            "https://evil.example/ui/vault/auth/oidc/oidc/callback?state=st_abc&code=cd_xyz",
            "https://vault.lab.test/ui/vault/auth/oidc/oidc/callback?state=st_abc",
            "https://vault.lab.test/ui/vault/auth/oidc/oidc/callback?code=cd_xyz",
        ):
            with self.subTest(bad=bad):
                self.assertIsNone(sso.extract_vault_callback_params(bad))

    def test_verify_gitlab_unauthenticated_requires_explicit_jar_and_fails_closed(self):
        with self.assertRaises(sso.CheckFailure):
            sso.verify_gitlab_unauthenticated(None)

        jar = http.cookiejar.CookieJar()
        cases = (
            ("valid_signin_redirect", 302, "https://gitlab.lab.test/users/sign_in", True),
            ("relative_signin_redirect", 302, "/users/sign_in", True),
            ("wrong_host_redirect", 302, "https://evil.example/users/sign_in", False),
            ("http_200_leaked_session", 200, "", False),
            ("redirect_to_dashboard", 302, "https://gitlab.lab.test/", False),
        )
        for name, code, location, expected in cases:
            with self.subTest(case=name):
                class FakeOpener:
                    def open(self, req, timeout=30):
                        if code == 200:
                            class Resp:
                                status = 200
                                def __enter__(self): return self
                                def __exit__(self, *a): return False
                                def read(self): return b"dashboard"
                            return Resp()
                        raise urllib.error.HTTPError(
                            req.full_url, code, "Found", {"Location": location}, io.BytesIO(b"")
                        )

                with patch.object(sso.urllib.request, "build_opener", return_value=FakeOpener()):
                    self.assertEqual(sso.verify_gitlab_unauthenticated(jar), expected)

    def test_validate_vault_token_policies_enforces_least_privilege_default_only(self):
        self.assertTrue(sso.vault_policies_least_privilege(["default"]))
        for bad in ([], ["default", "root"], ["admin"], None, "default"):
            with self.subTest(bad=bad):
                self.assertFalse(sso.vault_policies_least_privilege(bad))

    def test_evaluate_sso_outcomes_accepts_passing_and_rejects_failures(self):
        passing = {
            "schema": 1,
            "status": "PASS",
            "source_fingerprint": "a" * 64,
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
        }
        self.assertTrue(sso.gitlab_sso_passed(passing))
        self.assertTrue(sso.vault_oidc_passed(passing))

        # Negative cases: any missing proof or extra Vault policy or failed cleanup must fail closed.
        for field in ("allowed_logged_in", "repo_created", "file_committed", "file_verified", "denied_blocked", "denied_unauthenticated", "project_cleaned"):
            mutated = json.loads(json.dumps(passing))
            mutated["gitlab_sso"][field] = False
            self.assertFalse(sso.gitlab_sso_passed(mutated), f"gitlab_sso must fail when {field}=False")

        for field in ("default_role_used", "port_443_callback_used", "token_issued", "token_revoked", "denied_blocked"):
            mutated = json.loads(json.dumps(passing))
            mutated["vault_oidc"][field] = False
            self.assertFalse(sso.vault_oidc_passed(mutated), f"vault_oidc must fail when {field}=False")

        overprivileged = json.loads(json.dumps(passing))
        overprivileged["vault_oidc"]["policies"] = ["default", "admin"]
        self.assertFalse(sso.vault_oidc_passed(overprivileged))

        uncleaned = json.loads(json.dumps(passing))
        uncleaned["identities_cleaned"] = False
        self.assertFalse(sso.gitlab_sso_passed(uncleaned))
        self.assertFalse(sso.vault_oidc_passed(uncleaned))


if __name__ == "__main__":
    unittest.main()
