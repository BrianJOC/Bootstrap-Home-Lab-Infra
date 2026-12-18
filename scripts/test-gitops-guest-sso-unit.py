"""Unit tests for scripts/test-gitops-guest-sso.py without mutating a live guest."""
from argparse import Namespace
import http.client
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


class GuestSSOCleanupTests(unittest.TestCase):
    def setUp(self):
        def stub(name, **kwargs):
            return self.enterContext(patch.object(sso, name, **kwargs))

        self.args = Namespace(source_fingerprint="a" * 64, attempt_id="b" * 32, evidence="unused")
        stub("require_guest")
        self.enterContext(patch.object(Path, "read_text", return_value="synthetic"))
        self.enterContext(patch.object(sso.secrets, "token_hex", return_value="abc123"))
        self.write = stub("write_evidence")
        self.auth_responses = [
            {"results": [{"name": "adults", "pk": "adults-pk"}]},
            {"pk": 11}, None, {"pk": 12}, None, None, None,
        ]
        self.auth = stub("authentik_api", side_effect=self.auth_responses)
        self.allowed = "sso-gate-allowed-abc123"
        self.denied = "sso-gate-denied-abc123"
        self.users = {self.allowed: [{"id": 21, "username": self.allowed}], self.denied: []}
        self.fail_delete = None

        def gitlab_admin(token, method, path):
            if method == "GET":
                return self.users[path.removeprefix("/users?username=")]
            if path == self.fail_delete:
                raise sso.CheckFailure("cleanup rejected")

        self.admin = stub("gitlab_admin_api", side_effect=gitlab_admin)
        csrf = b'<meta name="csrf-token" content="csrf">'
        self.responses = [
            (200, "", csrf + b"/users/auth/openid_connect"),
            (200, "", json.dumps({"username": self.allowed}).encode()),
            (201, "", b'{"id": 31}'),
            (201, "", b""),
            (200, "", b"gitlab-sso-verified:abc123\n"),
        ]
        stub("open_response", side_effect=lambda *args, **kwargs: self.responses.pop(0))
        stub("open_no_redirect", return_value=(302, "", sso.AUTHENTIK + "/application/o/authorize/", b""))
        stub("complete_authentik_oidc", side_effect=[
            ("landed", sso.GITLAB + "/", csrf),
            ("stopped", sso.VAULT_CALLBACK + "?state=stub&code=stub", b""),
        ])
        self.gitlab_denied = stub("run_gitlab_sso_denied", return_value=True)
        stub("_vault_start_oidc", return_value=sso.AUTHENTIK)
        stub("run_vault_oidc_denied", return_value=True)
        stub("_ssl_context")
        self.policies = ["default"]
        self.revocation_error = False

        def vault(req, **kwargs):
            if "/oidc/callback?" in req.full_url:
                body = {"auth": {"client_token": "fixture-token", "policies": self.policies}}
            elif req.full_url.endswith("/lookup-self"):
                body = {"data": {"policies": ["default"]}}
            else:
                self.assertEqual(req.full_url, sso.VAULT + "/v1/auth/token/revoke-self")
                self.assertEqual(req.get_method(), "POST")
                self.assertEqual(req.get_header("X-vault-token"), "fixture-token")
                if self.revocation_error:
                    raise urllib.error.URLError("unreachable")
                body = {}
            response = io.BytesIO(json.dumps(body).encode())
            response.status = 200
            return response

        self.vault = self.enterContext(patch.object(sso.urllib.request, "urlopen", side_effect=vault))

    def exercise(self, expected="FAIL"):
        if expected == "PASS":
            sso.run(self.args)
        else:
            with self.assertRaises(sso.CheckFailure):
                sso.run(self.args)
        evidence = self.write.call_args.args[1]
        self.assertEqual(evidence["status"], expected)
        self.assertNotIn("fixture-token", json.dumps(evidence))
        self.assertEqual([c.args[2] for c in self.auth.call_args_list if c.args[1] == "DELETE"],
                         ["/core/users/11/", "/core/users/12/"])
        self.deleted = [c.args[2] for c in self.admin.call_args_list if c.args[1] == "DELETE"]
        return evidence

    def test_success_cleans_all_fixtures(self):
        evidence = self.exercise("PASS")
        self.assertTrue(evidence["identities_cleaned"])
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])
        self.assertTrue(evidence["vault_oidc"]["token_revoked"])

    def test_excess_privilege_still_revokes_token(self):
        self.policies.append("admin")
        evidence = self.exercise()
        self.assertTrue(self.vault.call_args.args[0].full_url.endswith("/revoke-self"))
        self.assertTrue(evidence["vault_oidc"]["token_issued"])
        self.assertTrue(evidence["vault_oidc"]["token_revoked"])
        self.assertNotIn("admin", json.dumps(evidence))

    def test_revocation_failure_fails_cleanup(self):
        self.revocation_error = True
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertFalse(evidence["vault_oidc"]["token_revoked"])

    def test_failed_commit_still_deletes_created_project(self):
        self.responses[3] = (403, "", b"")
        self.exercise()
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])

    def test_missing_project_id_uses_exact_fixture_path(self):
        self.responses[2] = (201, "", b"{}")
        self.exercise()
        self.assertIn("/projects/sso-gate-allowed-abc123%2Fsso-proof-abc123", self.deleted)

    def test_accidental_denied_login_and_failed_deletion_continue_cleanup(self):
        self.gitlab_denied.return_value = False
        self.users[self.denied] = [{"id": 22, "username": self.denied}]
        self.fail_delete = "/users/21?hard_delete=true"
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertIn("/users/22?hard_delete=true", self.deleted)

    def test_ambiguous_lookup_fails_closed_without_deleting_unrelated_user(self):
        self.users[self.allowed] = [{"id": 23, "username": "unrelated"}]
        evidence = self.exercise()
        self.assertFalse(evidence["gitlab_sso"]["project_cleaned"])
        self.assertEqual(self.deleted, ["/projects/31"])

    def test_truncated_authentik_cleanup_response_does_not_skip_gitlab(self):
        self.auth_responses[-2] = http.client.IncompleteRead(b"")
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])


if __name__ == "__main__":
    unittest.main()
