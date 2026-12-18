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
            ("wrong_port_redirect", 302, "https://gitlab.lab.test:8443/users/sign_in", False),
            ("userinfo_redirect", 302, "https://other@gitlab.lab.test/users/sign_in", False),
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

    def check_denied(self, client, *, status=200, page=b"<title>\nPermission denied - authentik\n</title>",
                     target=None, initial_denial=False, interrupted=False, api=401, dashboard=302,
                     login_query="", final_location="", executor_redirect=None, loop=False,
                     second_redirect=None):
        callback = sso.VAULT_CALLBACK if client == "vault" else sso.GITLAB + "/users/auth/openid_connect/callback"
        authorize = sso.AUTHENTIK + "/application/o/authorize/?" + sso.urllib.parse.urlencode({
            "state": "test-state", "client_id": client, "redirect_uri": callback,
        })
        flow = "/if/flow/default-authentication-flow/"
        challenges = iter([
            {"component": "ak-stage-identification"},
            {"component": "ak-stage-password"},
            {"component": "ak-stage-access-denied"} if interrupted else
            {"component": "xak-flow-redirect", "to": target or authorize},
        ])
        started = False
        continuation = None
        password_gets = None

        def respond(request, *args, **kwargs):
            nonlocal started, continuation, password_gets
            url = request.full_url

            def reply(code, body=b"", location=""):
                if code != 200:
                    raise urllib.error.HTTPError(url, code, "fixture", {"Location": location}, io.BytesIO(body))
                response = io.BytesIO(body)
                response.status = code
                response.headers = {"Location": location}
                response.geturl = lambda: url
                return response

            if continuation is not None:
                self.assertEqual(url, continuation)
                self.assertEqual(request.get_method(), "GET")
                self.assertIsNone(request.data)
                if password_gets is not None:
                    password_gets += 1
                    self.assertLessEqual(password_gets, 2)
                    if loop:
                        return reply(302, location=url)
                    if password_gets == 1 and second_redirect:
                        return reply(302, location=second_redirect(url))
                continuation = None
            if url == sso.GITLAB + "/users/sign_in":
                return reply(200, b'<meta name="csrf-token" content="sample">/users/auth/openid_connect')
            if url == sso.GITLAB + "/users/auth/openid_connect":
                return reply(302, location=authorize)
            if url == sso.VAULT + "/v1/auth/oidc/oidc/auth_url":
                return reply(200, json.dumps({"data": {"auth_url": authorize}}).encode())
            if url == authorize and not started and not initial_denial:
                started = True
                return reply(302, location="/flows/-/default/authentication/")
            if url == sso.AUTHENTIK + "/flows/-/default/authentication/":
                return reply(302, location=flow + login_query)
            if url.startswith(sso.AUTHENTIK + "/api/v3/flows/executor/"):
                if executor_redirect is not None and request.data:
                    continuation = url
                    if "password" not in json.loads(request.data):
                        password_gets = None
                        return reply(302, location=url.removeprefix(sso.AUTHENTIK))
                    password_gets = 0
                    return reply(302, location=executor_redirect(url))
                return reply(200, json.dumps(next(challenges)).encode())
            if url == sso.GITLAB + "/":
                return reply(dashboard, location="/users/sign_in")
            if url == sso.GITLAB + "/api/v4/user":
                return reply(api)
            if status is None:
                raise urllib.error.URLError("fixture outage")
            return reply(status, page, final_location)

        check = sso.run_gitlab_sso_denied if client == "gitlab" else sso.run_vault_oidc_denied
        with patch.object(sso.urllib.request.OpenerDirector, "open", side_effect=respond) as requests:
            try:
                blocked = check("fixture-denied", "synthetic")
            except sso.CheckFailure:
                blocked = False
            if target:
                self.assertNotIn(target, [call.args[0].full_url for call in requests.call_args_list])
            if loop:
                self.assertEqual(password_gets, 2)
            return blocked

    def test_executor_allows_get_only_after_identical_post_redirect(self):
        for client in ("gitlab", "vault"):
            for name, location, loop, expected in (
                ("absolute", lambda url: url, False, True),
                ("relative", lambda url: url.removeprefix(sso.AUTHENTIK), False, True),
                ("changed-query", lambda url: url + "&other=value", False, False),
                ("changed-origin", lambda url: url.replace("authentik.", "other."), False, False),
                ("downgrade", lambda url: url.replace("https:", "http:"), False, False),
                ("callback", lambda url: sso.VAULT_CALLBACK + "?code=unexpected", False, False),
                ("empty", lambda url: "", False, False),
                ("loop", lambda url: url, True, False),
            ):
                with self.subTest(client=client, case=name):
                    self.assertEqual(self.check_denied(
                        client, login_query="?next=authorize", executor_redirect=location, loop=loop,
                    ), expected)

    def test_executor_rechecks_second_password_redirect(self):
        for client in ("gitlab", "vault"):
            for name, location, expected in (
                ("relative", lambda url: url.removeprefix(sso.AUTHENTIK), True),
                ("changed-query", lambda url: url + "&other=value", False),
                ("changed-origin", lambda url: url.replace("authentik.", "other."), False),
                ("callback", lambda url: sso.VAULT_CALLBACK + "?code=unexpected", False),
            ):
                with self.subTest(client=client, case=name):
                    self.assertEqual(self.check_denied(
                        client, login_query="?next=authorize",
                        executor_redirect=lambda url: url.removeprefix(sso.AUTHENTIK),
                        second_redirect=location,
                    ), expected)

    def test_policy_denial_requires_completed_login_and_explicit_authentik_page(self):
        for client in ("gitlab", "vault"):
            with self.subTest(client=client):
                self.assertTrue(self.check_denied(client))
            for case in (
                {"initial_denial": True}, {"interrupted": True}, {"status": None},
                {"status": 302}, {"status": 401}, {"status": 403}, {"status": 500},
                {"page": b"<title>Welcome</title>"}, {"page": b""},
                {"page": b"<title>Sign in</title><p>Permission denied</p>"},
                {"login_query": "?code=unexpected"}, {"login_query": "#code=unexpected"},
                {"final_location": sso.VAULT_CALLBACK + "?code=unexpected"},
            ):
                with self.subTest(client=client, case=case):
                    self.assertFalse(self.check_denied(client, **case))

    def test_denied_flow_rejects_unexpected_redirects_and_codes_before_following(self):
        for client in ("gitlab", "vault"):
            for target in (
                "https://unexpected.example/",
                "http://authentik.lab.test/application/o/authorize/",
                "https://authentik.lab.test:8443/application/o/authorize/",
                "https://authentik.lab.test/application/o/authorize/unexpected",
                "https://authentik.lab.test/application/o/authorize/?client_id=other",
                "https://authentik.lab.test/application/o/authorize/?code=unexpected",
                sso.VAULT_CALLBACK + "?state=test-state&code=unexpected",
                sso.GITLAB + "/users/auth/openid_connect/callback?state=test-state&code=unexpected",
            ):
                with self.subTest(client=client, target=target):
                    self.assertFalse(self.check_denied(client, target=target))

    def test_gitlab_denial_also_requires_sign_in_redirect_and_unauthorized_api(self):
        for dashboard, api in ((200, 401), (302, 200), (302, 403), (302, 500)):
            with self.subTest(dashboard=dashboard, api=api):
                self.assertFalse(self.check_denied("gitlab", dashboard=dashboard, api=api))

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


def reply(req, status, body=b"", location=""):
    headers = http.client.HTTPMessage()
    if location:
        headers["Location"] = location
    response = sso.urllib.response.addinfourl(io.BytesIO(body), headers, req.full_url, status)
    response.msg = "fixture"
    return response


class GuestSSOTransportTests(unittest.TestCase):
    def test_authentik_admin_requires_direct_success(self):
        for method, path, expected in (
            ("GET", "/core/groups/?name=adults", 200),
            ("POST", "/core/users/", 201),
            ("POST", "/core/users/11/set_password/", 204),
            ("DELETE", "/core/users/11/", 204),
        ):
            for status in (302, 202, expected):
                with self.subTest(path=path, status=status):
                    def respond(req):
                        if req.full_url == "https://other.example/login":
                            return reply(req, 200, b"{}")
                        return reply(req, status, b"{}", "https://other.example/login" if status == 302 else "")

                    with patch.object(sso.urllib.request.HTTPSHandler, "https_open", side_effect=respond) as send:
                        if status == expected:
                            sso.authentik_api("synthetic", method, path)
                        else:
                            with self.assertRaises(sso.CheckFailure):
                                sso.authentik_api("synthetic", method, path)
                        self.assertEqual(send.call_count, 1)

    def allowed(self, client, *, request_change=lambda url: url, callback_change=lambda url: url,
                failure="", status=302, landing="/dashboard/projects", consent=""):
        callback = (sso.GITLAB + "/users/auth/openid_connect/callback" if client == "gitlab"
                    else sso.VAULT_CALLBACK)
        authorize = request_change(sso.AUTHENTIK + "/application/o/authorize/?" + sso.urllib.parse.urlencode({
            "state": "original", "client_id": client, "redirect_uri": callback,
        }))
        target = callback_change(callback + "?state=original&code=sample")
        csrf = b'<meta name="csrf-token" content="fixture">'
        started = False
        self.sent = []
        self.result = {}

        def respond(req):
            nonlocal started
            url = req.full_url
            self.sent.append(url)
            path = sso.urllib.parse.urlsplit(url).path
            if failure and path.endswith(failure) and status == 302:
                return reply(req, 302, location="https://other.example/login")
            if url == sso.GITLAB + "/users/sign_in":
                return reply(req, 200, csrf + b"/users/auth/openid_connect")
            if url == sso.GITLAB + "/users/auth/openid_connect":
                return reply(req, 302, location=authorize)
            if url == sso.VAULT + "/v1/auth/oidc/oidc/auth_url":
                return reply(req, 200, json.dumps({"data": {"auth_url": authorize}}).encode())
            if url == authorize:
                if started:
                    return reply(req, 302, location=consent or target)
                started = True
                return reply(req, 302, location="/flows/-/default/authentication/")
            if url == sso.AUTHENTIK + "/flows/-/default/authentication/":
                return reply(req, 302, location="/if/flow/default-authentication-flow/")
            if url.startswith(callback + "?"):
                return reply(req, 302, location=landing)
            if path == "/api/v4/user":
                return reply(req, 200, b'{"username":"fixture"}')
            if path == "/api/v4/projects":
                return reply(req, 201, b'{"id":31}')
            if path.endswith("/sso-proof.txt"):
                return reply(req, 201)
            if path.endswith("/raw"):
                return reply(req, 200, b"gitlab-sso-verified:sample\n")
            if path == "/v1/auth/oidc/oidc/callback":
                return reply(req, status if failure == "/oidc/callback" else 200,
                             b'{"auth":{"client_token":"fixture","policies":["default"]}}')
            if path.endswith("/lookup-self"):
                return reply(req, status if failure == "/lookup-self" else 200, b'{"data":{"policies":["default"]}}')
            if path.endswith("/revoke-self"):
                return reply(req, status if failure == "/revoke-self" else 204)
            return reply(req, 200, csrf)

        with (patch.object(sso.urllib.request.HTTPSHandler, "https_open", side_effect=respond),
              patch.object(sso.urllib.request.HTTPHandler, "http_open", side_effect=respond),
              patch.object(sso, "authentik_flow_step", side_effect=[(authorize, True), (target, False)])):
            if client == "vault":
                sso.run_vault_oidc_allowed("fixture", "synthetic", self.result)
            else:
                sso.run_gitlab_sso_allowed("fixture", "synthetic", "sample", sso.GitLabArtifacts())

    def test_allowed_completes_both_flows(self):
        self.allowed("gitlab")
        self.assertIn(sso.GITLAB + "/users/auth/openid_connect/callback?state=original&code=sample", self.sent)
        self.allowed("vault")
        self.assertTrue(self.result["token_revoked"])

    def test_allowed_accepts_only_bound_callback_from_consent_flow(self):
        for client in ("gitlab", "vault"):
            with self.subTest(client=client):
                consent = "/if/flow/default-provider-authorization-implicit-consent/?state=original"
                self.allowed(client, consent=consent)
                with self.assertRaises(sso.CheckFailure):
                    self.allowed(client, consent=consent, callback_change=lambda url: url + "&state=wrong")
                self.assertEqual(self.sent[-1].partition("?")[0], sso.AUTHENTIK + "/application/o/authorize/")

    def test_allowed_rejects_wrong_consent_flow_or_state(self):
        for consent in (
            "/if/flow/other/?state=original",
            "/if/flow/default-provider-authorization-implicit-consent/?state=wrong",
            "/if/flow/default-provider-authorization-implicit-consent/?state=original&state=duplicate",
        ):
            with self.subTest(consent=consent), self.assertRaises(sso.CheckFailure):
                self.allowed("gitlab", consent=consent)

    def test_vault_credential_requests_require_direct_success(self):
        for endpoint in ("/oidc/callback", "/lookup-self", "/revoke-self"):
            for status in (302, 202, 200 if endpoint == "/revoke-self" else 201):
                with self.subTest(endpoint=endpoint, status=status):
                    with self.assertRaises(sso.CheckFailure):
                        self.allowed("vault", failure=endpoint, status=status)
                    self.assertNotIn("https://other.example/login", self.sent)
                    self.assertTrue(any(url.partition("?")[0].endswith(endpoint) for url in self.sent))
                    issued = endpoint == "/lookup-self" or (endpoint == "/oidc/callback" and status != 302)
                    self.assertEqual(self.result.get("token_revoked", False), issued)

    def test_allowed_requires_expected_authorization_before_following(self):
        for client in ("gitlab", "vault"):
            for change in (
                lambda url: url.replace("https:", "http:"),
                lambda url: url.replace("authentik.", "other@authentik."),
                lambda url: url.replace("/authorize/", "/other/"),
                lambda url: url.replace("client_id=", "client_id=other"),
                lambda url: url.replace("redirect_uri=", "redirect_uri=other"),
                lambda url: url + "&state=duplicate",
            ):
                with self.subTest(client=client, change=change):
                    with self.assertRaises(sso.CheckFailure):
                        self.allowed(client, request_change=change)
                    self.assertFalse(any("client_id=" in url for url in self.sent))

    def test_allowed_rejects_bad_or_missing_callback_before_following(self):
        for client in ("gitlab", "vault"):
            for change in (
                lambda url: "https://other.example/login",
                lambda url: url.replace("https:", "http:"),
                lambda url: url.replace(".test/", ".test:8443/"),
                lambda url: url.replace("/callback", "/other"),
                lambda url: url.replace("state=original", "state=other"),
                lambda url: url + "&state=duplicate",
                lambda url: url + "&code=duplicate",
                lambda url: url + "#fragment",
                lambda url: url.replace("&code=sample", ""),
                lambda url: sso.GITLAB + "/",
            ):
                with self.subTest(client=client, change=change):
                    with self.assertRaises(sso.CheckFailure):
                        self.allowed(client, callback_change=change)
                    self.assertEqual(self.sent[-1].partition("?")[0], sso.AUTHENTIK + "/application/o/authorize/")

    def test_gitlab_rejects_external_redirect_after_callback(self):
        with self.assertRaises(sso.CheckFailure):
            self.allowed("gitlab", landing="https://other.example/login")
        self.assertNotIn("https://other.example/login", self.sent)


class GuestAuthentikCleanupTests(unittest.TestCase):
    def test_lost_create_response_only_deletes_exact_owned_fixture_and_confirms_absence(self):
        for case in ("owned", "unrelated", "wrong-name", "duplicate", "lingering", "invalid-id", "missing"):
            with self.subTest(case=case):
                records, deleted, lookups = [], [], []
                user = {}

                def api(token, method, path, body=None):
                    if path == "/core/groups/?name=adults":
                        return {"results": [{"name": "adults", "pk": "adults-pk"}]}
                    if method == "POST":
                        self.assertEqual(body["groups"], ["adults-pk"])
                        user.update(body, pk=11)
                        raise sso.CheckFailure("lost response")
                    if method == "DELETE":
                        deleted.append(path)
                        return
                    self.assertEqual(path, "/core/users/?username=sso-gate-allowed-sample")
                    lookups.append(path)
                    if case == "missing" or (deleted and case != "lingering"):
                        return {"results": []}
                    if case == "unrelated":
                        user["attributes"] = {}
                    if case == "wrong-name":
                        user["username"] = "other"
                    if case == "invalid-id":
                        user["pk"] = True
                    return {"results": [user] * (2 if case == "duplicate" else 1)}

                with patch.object(sso, "authentik_api", side_effect=api):
                    with self.assertRaises(sso.CheckFailure):
                        sso.create_identities("synthetic", "sample", "synthetic", records)
                    cleaned = sso.cleanup_authentik_identities("synthetic", records)
                self.assertEqual(deleted, ["/core/users/11/"] if case in ("owned", "lingering") else [])
                self.assertEqual(len(lookups), 2 if deleted else 1)
                self.assertEqual(cleaned, case in ("owned", "missing"))


class GuestSSOCleanupTests(unittest.TestCase):
    def setUp(self):
        def stub(name, **kwargs):
            return self.enterContext(patch.object(sso, name, **kwargs))

        self.args = Namespace(source_fingerprint="a" * 64, attempt_id="b" * 32, evidence="unused")
        stub("require_guest")
        self.enterContext(patch.object(Path, "read_text", return_value="synthetic"))
        self.enterContext(patch.object(sso.secrets, "token_hex", return_value="abc123"))
        self.write = stub("write_evidence")
        self.auth_users = {}
        self.auth_delete_error = None

        def authentik_admin(token, method, path, body=None):
            if path == "/core/groups/?name=adults":
                return {"results": [{"name": "adults", "pk": "adults-pk"}]}
            if method == "POST" and path == "/core/users/":
                user = dict(body, pk=11 + len(self.auth_users))
                self.auth_users[user["username"]] = user
                return user
            if method == "GET":
                user = self.auth_users.get(path.removeprefix("/core/users/?username="))
                return {"results": [user] if user else []}
            if method == "DELETE":
                if self.auth_delete_error and path == "/core/users/11/":
                    raise self.auth_delete_error
                del self.auth_users[self.allowed if path == "/core/users/11/" else self.denied]

        self.auth = stub("authentik_api", side_effect=authentik_admin)
        self.allowed = "sso-gate-allowed-abc123"
        self.denied = "sso-gate-denied-abc123"
        self.users = {self.allowed: [{"id": 21, "username": self.allowed}], self.denied: []}
        self.fail_delete = None
        self.clock = 0
        self.remove_at = {}
        self.delay = {}
        self.lookup_failure = None

        def advance(seconds):
            self.assertGreater(seconds, 0)
            self.clock += seconds
            self.assertLessEqual(self.clock, 120)

        stub("time", monotonic=lambda: self.clock, sleep=advance)

        def gitlab_admin(token, method, path, timeout=10):
            if method == "GET":
                if "/users/21?hard_delete=true" in self.remove_at and path == self.lookup_failure:
                    raise sso.CheckFailure("lookup unavailable")
                if path.startswith("/projects/"):
                    if self.clock >= self.remove_at.get(path, float("inf")):
                        return sso.GITLAB_NOT_FOUND
                    return {"id": 31}
                users = self.users[path.removeprefix("/users?username=")]
                return [u for u in users if self.clock < self.remove_at.get(
                    f"/users/{u['id']}?hard_delete=true", float("inf"))]
            if path == self.fail_delete:
                raise sso.CheckFailure("cleanup rejected")
            self.assertNotIn(path, self.remove_at)
            self.remove_at[path] = self.clock + self.delay.get(path, 0)

        self.admin = stub("gitlab_admin_api", side_effect=gitlab_admin)
        csrf = b'<meta name="csrf-token" content="csrf">'
        self.responses = [
            (200, "", csrf + b"/users/auth/openid_connect"),
            (200, "", csrf),
            (200, "", json.dumps({"username": self.allowed}).encode()),
            (201, "", b'{"id": 31}'),
            (201, "", b""),
            (200, "", b"gitlab-sso-verified:abc123\n"),
        ]
        stub("open_response", side_effect=lambda *args, **kwargs: self.responses.pop(0))
        stub("open_no_redirect", side_effect=[
            (302, "", sso.AUTHENTIK + "/application/o/authorize/", b""),
            (302, "", "/dashboard/projects", b""),
        ])
        stub("complete_authentik_oidc", side_effect=[
            (sso.GITLAB_CALLBACK, ("stub", "stub")),
            (sso.VAULT_CALLBACK + "?state=stub&code=stub", ("stub", "stub")),
        ])
        self.gitlab_denied = stub("run_gitlab_sso_denied", return_value=True)
        stub("_vault_start_oidc", return_value=sso.AUTHENTIK)
        stub("run_vault_oidc_denied", return_value=True)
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
            response.status = 204 if req.full_url.endswith("/revoke-self") else 200
            return response

        self.vault = self.enterContext(patch.object(sso.urllib.request.OpenerDirector, "open", side_effect=vault))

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

    def test_waits_for_async_user_and_project_deletion_without_resubmitting(self):
        self.delay = {"/users/21?hard_delete=true": 90, "/projects/31": 40}
        self.exercise("PASS")
        self.assertGreaterEqual(self.clock, 90)
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])

    def test_residual_project_blocks_success_at_deadline(self):
        self.delay["/projects/31"] = 121
        evidence = self.exercise()
        self.assertFalse(evidence["gitlab_sso"]["project_cleaned"])
        self.assertEqual(self.clock, 120)

    def test_residual_user_blocks_success_at_deadline(self):
        self.delay["/users/21?hard_delete=true"] = 121
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertEqual(self.clock, 120)

    def test_failed_post_delete_lookup_blocks_success(self):
        self.lookup_failure = f"/users?username={self.allowed}"
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertEqual(self.clock, 0)

    def test_revocation_failure_fails_cleanup(self):
        self.revocation_error = True
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertFalse(evidence["vault_oidc"]["token_revoked"])

    def test_failed_commit_still_deletes_created_project(self):
        self.responses[4] = (403, "", b"")
        self.exercise()
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])

    def test_missing_project_id_uses_exact_fixture_path(self):
        self.responses[3] = (201, "", b"{}")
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
        self.auth_delete_error = http.client.IncompleteRead(b"")
        evidence = self.exercise()
        self.assertFalse(evidence["identities_cleaned"])
        self.assertEqual(self.deleted, ["/projects/31", "/users/21?hard_delete=true"])


class GuestGitLabAdminTests(unittest.TestCase):
    def test_only_project_get_404_proves_absence_and_redirects_are_disabled(self):
        with patch.object(sso.urllib.request, "build_opener") as build:
            opener = build.return_value
            opener.open.side_effect = urllib.error.HTTPError(sso.GITLAB, 404, "", {}, io.BytesIO())
            value = sso.gitlab_admin_api("synthetic", "GET", "/projects/31")
            self.assertIs(value, sso.GITLAB_NOT_FOUND)
            self.assertIsInstance(build.call_args.args[0], sso.NoRedirect)
            self.assertLessEqual(opener.open.call_args.kwargs["timeout"], 10)
            for method, path, status in (
                ("GET", "/users?username=sso-gate-allowed-abc123", 404),
                ("GET", "/projects/31", 403),
                ("GET", "/projects/31", 302),
                ("DELETE", "/projects/31", 404),
            ):
                with self.subTest(method=method, path=path, status=status):
                    opener.open.side_effect = urllib.error.HTTPError(sso.GITLAB, status, "", {}, io.BytesIO())
                    with self.assertRaises(sso.CheckFailure):
                        sso.gitlab_admin_api("synthetic", method, path)

    def test_unexpected_success_status_is_not_absence(self):
        with patch.object(sso.urllib.request, "build_opener") as build:
            response = build.return_value.open.return_value.__enter__.return_value
            response.status = 202
            response.read.return_value = b"[]"
            with self.assertRaises(sso.CheckFailure):
                sso.gitlab_admin_api("synthetic", "GET", "/users?username=sso-gate-allowed-abc123")


if __name__ == "__main__":
    unittest.main()
