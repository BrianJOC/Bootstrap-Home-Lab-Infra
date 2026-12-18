#!/usr/bin/env python3
"""Exercise live GitLab OmniAuth OIDC (with repo/file CRUD) and Vault OIDC SSO on the disposable guest.

Runs only on the disposable guest, uses explicit per-flow CookieJars (no global
session state), verifies both allowed (adults) and denied (non-adults) users,
cleans up all ephemeral Authentik/GitLab/Vault objects in finally, and records
only sanitized boolean/status evidence (never tokens, passwords, or cookies).
"""
import argparse
from datetime import datetime, timezone
import http.client
import http.cookiejar
import json
import os
from pathlib import Path
import re
import secrets
import socket
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


AUTHENTIK = "https://authentik.lab.test"
GITLAB = "https://gitlab.lab.test"
VAULT = "https://vault.lab.test"
GITLAB_CALLBACK = f"{GITLAB}/users/auth/openid_connect/callback"
VAULT_CALLBACK = f"{VAULT}/ui/vault/auth/oidc/oidc/callback"
AUTHENTIK_TOKEN_FILE = Path.home() / ".bootstrap/authentik-bootstrap-token"
GITLAB_TOKEN_FILE = Path.home() / ".bootstrap/gitlab-api-token"
GITLAB_NOT_FOUND = object()
GITLAB_CLEANUP_WAIT = 120


class CheckFailure(RuntimeError):
    """Sanitized failure whose message never includes credentials or bodies."""


def require_guest():
    if socket.gethostname() != "bootstrap-test":
        raise CheckFailure("refusing to run outside the disposable bootstrap-test guest")


def write_evidence(path, evidence):
    machine = Path("/etc/machine-id").read_text().strip()
    boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    if not machine or not boot:
        raise CheckFailure("guest fixture identity is missing")
    evidence = {**evidence, "fixture": f"{machine}:{boot}"}
    out = Path(path)
    out.parent.mkdir(parents=True, mode=0o700, exist_ok=True)
    tmp = out.with_name(f".{out.name}.tmp.{os.getpid()}")
    tmp.write_text(json.dumps(evidence, indent=2, sort_keys=True) + "\n")
    tmp.chmod(0o600)
    tmp.replace(out)


def authentik_api(token, method, path, body=None):
    payload = None if body is None else json.dumps(body).encode()
    headers = {"Authorization": f"Bearer {token}", "Accept": "application/json"}
    if payload is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(f"{AUTHENTIK}/api/v3{path}", data=payload, headers=headers, method=method)
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=30) as resp:
            expected = 200 if method == "GET" else 201 if method == "POST" and path == "/core/users/" else 204
            if resp.status != expected:
                raise CheckFailure(f"Authentik admin API {method} returned unexpected HTTP {resp.status}")
            raw = resp.read()
            return json.loads(raw) if raw else None
    except urllib.error.HTTPError as err:
        err.close()
        raise CheckFailure(f"Authentik admin API {method} {path} failed with HTTP {err.code}") from None
    except (OSError, ValueError, http.client.HTTPException):
        raise CheckFailure(f"Authentik admin API {method} {path} request failed") from None


def gitlab_admin_api(token, method, path, timeout=10):
    req = urllib.request.Request(
        f"{GITLAB}/api/v4{path}",
        headers={"PRIVATE-TOKEN": token, "Accept": "application/json"},
        method=method,
    )
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=timeout) as resp:
            expected = (200,) if method == "GET" else (202, 204)
            if resp.status not in expected:
                raise CheckFailure(f"GitLab admin API {method} returned unexpected HTTP {resp.status}")
            raw = resp.read()
            return json.loads(raw) if raw else None
    except urllib.error.HTTPError as err:
        err.close()
        if method == "GET" and path.startswith("/projects/") and err.code == 404:
            return GITLAB_NOT_FOUND
        raise CheckFailure(f"GitLab admin API {method} {path} failed with HTTP {err.code}") from None
    except (urllib.error.URLError, TimeoutError, OSError):
        raise CheckFailure(f"GitLab admin API {method} {path} could not be reached") from None


def create_identities(token, nonce, password, records):
    groups = authentik_api(token, "GET", "/core/groups/?name=adults")
    results = groups.get("results") if isinstance(groups, dict) else None
    adults = [g for g in (results or []) if g.get("name") == "adults"]
    if len(adults) != 1 or not adults[0].get("pk"):
        raise CheckFailure("Authentik adults group is missing")
    adults_pk = adults[0]["pk"]
    created = {}
    for kind, group_pks in (("allowed", [adults_pk]), ("denied", [])):
        username = f"sso-gate-{kind}-{nonce}"
        # The server can commit a creation even when its response never arrives.
        record = {"username": username, "owner": secrets.token_hex(16)}
        records.append(record)
        user = authentik_api(token, "POST", "/core/users/", {
            "attributes": {"sso_gate_owner": record["owner"]},
            "username": username,
            "name": f"SSO Gate {kind.title()} {nonce}",
            "email": f"{username}@lab.test",
            "is_active": True,
            "groups": group_pks,
        })
        pk = owned_authentik_id(record, user)
        record["pk"] = pk
        authentik_api(token, "POST", f"/core/users/{pk}/set_password/", {"password": password})
        created[kind] = username
    return created["allowed"], created["denied"]


CLEANUP_ERRORS = (CheckFailure, ValueError, OSError, http.client.HTTPException)


def owned_authentik_id(record, user):
    if not isinstance(user, dict):
        raise CheckFailure("Invalid Authentik fixture response")
    pk = user.get("pk")
    attributes = user.get("attributes")
    if (
        type(pk) is not int or pk <= 0 or pk != record.get("pk", pk)
        or user.get("username") != record["username"]
        or not isinstance(attributes, dict) or attributes.get("sso_gate_owner") != record["owner"]
    ):
        raise CheckFailure("Authentik user did not match the owned fixture")
    return pk


def authentik_fixture_id(token, record):
    username = urllib.parse.quote(record["username"], safe="")
    doc = authentik_api(token, "GET", f"/core/users/?username={username}")
    results = doc.get("results") if isinstance(doc, dict) else None
    if not isinstance(results, list) or len(results) > 1:
        raise CheckFailure("Ambiguous Authentik fixture lookup")
    return owned_authentik_id(record, results[0]) if results else None


def cleanup_authentik_identities(token, records):
    cleaned = True
    for record in records:
        try:
            pk = authentik_fixture_id(token, record)
            if pk is not None:
                authentik_api(token, "DELETE", f"/core/users/{pk}/")
                if authentik_fixture_id(token, record) is not None:
                    cleaned = False
        except CLEANUP_ERRORS:
            cleaned = False
    return cleaned


class GitLabArtifacts:
    def __init__(self):
        self.usernames = []
        self.project = None


def gitlab_fixture_user_id(admin_token, username, timeout=10):
    users = gitlab_admin_api(admin_token, "GET", f"/users?username={urllib.parse.quote(username)}", timeout=timeout)
    if users == []:
        return None
    if not isinstance(users, list) or len(users) != 1 or not isinstance(users[0], dict):
        raise CheckFailure("GitLab fixture lookup returned an ambiguous result")
    uid = users[0].get("id")
    if users[0].get("username") != username or type(uid) is not int or uid <= 0:
        raise CheckFailure("GitLab fixture lookup did not identify the expected user")
    return uid


def wait_for_gitlab_cleanup(admin_token, artifacts):
    deadline = time.monotonic() + GITLAB_CLEANUP_WAIT

    def timeout():
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise CheckFailure("GitLab fixture deletion did not finish in time")
        return min(10, remaining)

    project = artifacts.project
    usernames = artifacts.usernames
    while project or usernames:
        if project:
            result = gitlab_admin_api(admin_token, "GET", f"/projects/{project}", timeout=timeout())
            if result is GITLAB_NOT_FOUND:
                project = None
            elif not isinstance(result, dict) or type(result.get("id")) is not int:
                raise CheckFailure("GitLab project lookup returned an invalid response")
        usernames = [
            name for name in usernames
            if gitlab_fixture_user_id(admin_token, name, timeout=timeout()) is not None
        ]
        if project or usernames:
            time.sleep(min(5, timeout()))
    return time.monotonic() <= deadline


def cleanup_gitlab_artifacts(admin_token, artifacts):
    cleaned = True
    if artifacts.project:
        try:
            gitlab_admin_api(admin_token, "DELETE", f"/projects/{artifacts.project}")
        except CLEANUP_ERRORS:
            cleaned = False
    for username in artifacts.usernames:
        try:
            uid = gitlab_fixture_user_id(admin_token, username)
            if uid is not None:
                gitlab_admin_api(admin_token, "DELETE", f"/users/{uid}?hard_delete=true")
        except CLEANUP_ERRORS:
            cleaned = False
    try:
        return cleaned and wait_for_gitlab_cleanup(admin_token, artifacts)
    except CLEANUP_ERRORS:
        return False


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def open_response(opener, url, data=None, headers=None, method=None):
    req = urllib.request.Request(url, data=data, headers=headers or {}, method=method)
    try:
        resp = opener.open(req, timeout=45)
        return resp.status, resp.geturl(), resp.read()
    except urllib.error.HTTPError as err:
        body = err.read()
        return err.code, err.geturl(), body
    except (urllib.error.URLError, TimeoutError, OSError):
        raise CheckFailure("SSO HTTP request could not be completed") from None


def open_no_redirect(jar, url, data=None, headers=None, method=None):
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))
    req = urllib.request.Request(url, data=data, headers=headers or {}, method=method)
    try:
        with opener.open(req, timeout=45) as resp:
            return resp.status, resp.geturl(), resp.headers.get("Location", ""), resp.read()
    except urllib.error.HTTPError as err:
        loc = err.headers.get("Location", "")
        body = err.read()
        return err.code, err.geturl(), loc, body
    except (urllib.error.URLError, TimeoutError, OSError):
        raise CheckFailure("SSO no-redirect HTTP request could not be completed") from None


def decode_challenge(body):
    try:
        val = json.loads(body)
    except (UnicodeDecodeError, json.JSONDecodeError):
        raise CheckFailure("Authentik returned an invalid flow challenge") from None
    if not isinstance(val, dict) or not isinstance(val.get("component"), str):
        raise CheckFailure("Authentik returned an invalid flow challenge")
    return val


def extract_csrf_token(html_text):
    match = re.search(r'<meta\s+name=["\']csrf-token["\']\s+content=["\']([^"\']+)["\']', html_text)
    if not match:
        match = re.search(r'<meta\s+content=["\']([^"\']+)["\']\s+name=["\']csrf-token["\']', html_text)
    if not match or not match.group(1):
        raise CheckFailure("GitLab sign-in page did not contain a CSRF token")
    return match.group(1)


def has_omniauth_form(html_text):
    return "/users/auth/openid_connect" in html_text


def extract_callback_params(url, callback):
    if not isinstance(url, str) or url.partition("?")[0] != callback or "#" in url:
        return None
    qs = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query, keep_blank_values=True)
    state = qs.get("state", [])
    code = qs.get("code", [])
    if len(state) != 1 or not state[0] or len(code) != 1 or not code[0] or "error" in qs:
        return None
    return state[0], code[0]


def extract_vault_callback_params(url):
    return extract_callback_params(url, VAULT_CALLBACK)


def vault_policies_least_privilege(policies):
    return isinstance(policies, list) and policies == ["default"]


def verify_gitlab_unauthenticated(jar):
    if not isinstance(jar, http.cookiejar.CookieJar):
        raise CheckFailure("verify_gitlab_unauthenticated requires an explicit CookieJar")
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))
    req = urllib.request.Request(f"{GITLAB}/")
    try:
        with opener.open(req, timeout=30) as resp:
            resp.read()
            return False
    except urllib.error.HTTPError as err:
        location = err.headers.get("Location", "")
        err.read()
        if err.code != 302:
            return False
        parsed = urllib.parse.urlsplit(urllib.parse.urljoin(f"{GITLAB}/", location))
        return (
            parsed.scheme == "https"
            and parsed.netloc == "gitlab.lab.test"
            and parsed.path == "/users/sign_in"
        )
    except (urllib.error.URLError, TimeoutError, OSError):
        raise CheckFailure("could not verify that denied user remains unauthenticated at GitLab") from None


def authentik_flow_step(jar, login_url, username, password):
    parsed = urllib.parse.urlsplit(login_url)
    flow_match = re.fullmatch(r"/if/flow/([A-Za-z0-9_-]+)/?", parsed.path)
    if parsed.scheme != "https" or parsed.netloc != "authentik.lab.test" or not flow_match:
        raise CheckFailure("OIDC redirect did not reach an Authentik authentication flow")
    slug = flow_match.group(1)
    query = urllib.parse.urlencode({"query": parsed.query})
    endpoint = f"{AUTHENTIK}/api/v3/flows/executor/{slug}/?{query}"
    accept = {"Accept": "application/json"}
    status, _, _, body = open_no_redirect(jar, endpoint, headers=accept)
    if status != 200:
        raise CheckFailure("Authentik did not start the authentication flow")
    challenge = decode_challenge(body)
    identified = password_submitted = False
    for _ in range(8):
        component = challenge.get("component")
        if component == "ak-stage-identification":
            identified = True
            payload = {"component": component, "uid_field": username}
        elif component == "ak-stage-password":
            password_submitted = identified
            payload = {"component": component, "password": password}
        elif component == "ak-stage-access-denied":
            raise CheckFailure("Authentik denied authentication before application policy evaluation")
        elif component == "xak-flow-redirect":
            target = challenge.get("to")
            if not isinstance(target, str) or not target:
                raise CheckFailure("Authentik completed flow without redirect target")
            return urllib.parse.urljoin(f"{AUTHENTIK}/", target), password_submitted
        else:
            raise CheckFailure(f"Authentik presented unsupported step: {component}")
        status, _, location, body = open_no_redirect(
            jar, endpoint, json.dumps(payload).encode(), {**accept, "Content-Type": "application/json"},
        )
        # The installed password stage redirects twice before returning the next challenge.
        for _ in range(2):
            if status != 302 or location not in (endpoint, endpoint.removeprefix(AUTHENTIK)):
                break
            status, _, location, body = open_no_redirect(jar, endpoint, headers=accept)
        if status != 200 or not body:
            raise CheckFailure("Authentik rejected or aborted the flow step")
        challenge = decode_challenge(body)
    raise CheckFailure("Authentik authentication exceeded stage limit")


def complete_authentik_oidc(jar, start_url, username, password, client, callback):
    current, state = login_to_authentik(jar, start_url, username, password, client, callback)
    status, _, location, _ = open_no_redirect(jar, current)
    if status != 302 or not location:
        raise CheckFailure("Missing Authentik OIDC callback redirect")
    target = urllib.parse.urljoin(current, location)
    if target.partition("?")[0] == AUTHENTIK + "/if/flow/default-provider-authorization-implicit-consent/":
        parsed = urllib.parse.urlsplit(target)
        query = urllib.parse.parse_qs(parsed.query, keep_blank_values=True)
        if parsed.fragment or "code" in query or query.get("state") != [state]:
            raise CheckFailure("Unexpected authorization response before consent")
        target, _ = authentik_flow_step(jar, target, username, password)
    params = extract_callback_params(target, callback)
    if not params or params[0] != state:
        raise CheckFailure("Unexpected OIDC callback or state")
    return target, params


def start_gitlab_oidc(jar, opener):
    status, _, body = open_response(opener, f"{GITLAB}/users/sign_in")
    html_text = body.decode("utf-8", errors="replace")
    if status != 200 or not has_omniauth_form(html_text):
        raise CheckFailure("GitLab sign-in page did not expose the Authentik OpenID Connect form")
    csrf = extract_csrf_token(html_text)
    form_data = urllib.parse.urlencode({"authenticity_token": csrf}).encode()
    code, _, loc, _ = open_no_redirect(
        jar, f"{GITLAB}/users/auth/openid_connect",
        data=form_data,
        headers={"Content-Type": "application/x-www-form-urlencoded", "Referer": f"{GITLAB}/users/sign_in"},
        method="POST",
    )
    if code not in (302, 303) or not loc or urllib.parse.urlsplit(loc).hostname != "authentik.lab.test":
        raise CheckFailure("GitLab OmniAuth did not redirect to authentik.lab.test")

    return loc


def run_gitlab_sso_allowed(username, password, nonce, artifacts):
    jar = http.cookiejar.CookieJar()
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))
    loc = start_gitlab_oidc(jar, opener)
    callback, _ = complete_authentik_oidc(jar, loc, username, password, "gitlab", GITLAB_CALLBACK)
    status, _, location, _ = open_no_redirect(jar, callback)
    if status != 302 or not location:
        raise CheckFailure("GitLab callback did not redirect to a landing page")
    landing = urllib.parse.urljoin(callback, location)
    parsed = urllib.parse.urlsplit(landing)
    if parsed.scheme != "https" or parsed.netloc != "gitlab.lab.test" or parsed.path == "/users/sign_in":
        raise CheckFailure("Unexpected GitLab landing page")
    status, _, final_body = open_response(opener, landing)
    final_text = final_body.decode("utf-8", errors="replace")
    if (
        status != 200
        or "Could not authenticate you from OpenIDConnect" in final_text
    ):
        raise CheckFailure("GitLab OmniAuth login for allowed Authentik user did not complete")

    session_csrf = extract_csrf_token(final_text)
    u_status, _, u_body = open_response(opener, f"{GITLAB}/api/v4/user", headers={"Accept": "application/json"})
    if u_status != 200:
        raise CheckFailure("GitLab authenticated browser session could not read /api/v4/user")
    user_doc = json.loads(u_body.decode("utf-8"))
    if user_doc.get("username") != username:
        raise CheckFailure("GitLab authenticated session user did not match ephemeral Authentik user")

    # Create a disposable project and commit a file using ONLY the SSO browser session (zero PATs).
    proj_name = f"sso-proof-{nonce}"
    # A lost POST response can still leave a project at this exact namespace and path.
    artifacts.project = urllib.parse.quote(f"{username}/{proj_name}", safe="")
    p_status, _, p_body = open_response(
        opener,
        f"{GITLAB}/api/v4/projects",
        data=json.dumps({"name": proj_name, "visibility": "private", "initialize_with_readme": True}).encode(),
        headers={"Content-Type": "application/json", "Accept": "application/json", "X-CSRF-Token": session_csrf},
        method="POST",
    )
    if p_status != 201:
        raise CheckFailure(f"GitLab SSO user could not create disposable project (HTTP {p_status})")
    try:
        project = json.loads(p_body)
    except ValueError:
        raise CheckFailure("GitLab project creation returned an invalid response") from None
    project_id = project.get("id") if isinstance(project, dict) else None
    if type(project_id) is not int or project_id <= 0:
        raise CheckFailure("GitLab project creation returned no project ID")
    artifacts.project = project_id

    proof_content = f"gitlab-sso-verified:{nonce}\n"
    f_status, _, _ = open_response(
        opener,
        f"{GITLAB}/api/v4/projects/{project_id}/repository/files/sso-proof.txt",
        data=json.dumps({
            "branch": "main",
            "content": proof_content,
            "commit_message": "Verify Authentik SSO repository commit",
        }).encode(),
        headers={"Content-Type": "application/json", "Accept": "application/json", "X-CSRF-Token": session_csrf},
        method="POST",
    )
    if f_status != 201:
        raise CheckFailure(f"GitLab SSO user could not commit file (HTTP {f_status})")

    r_status, _, r_body = open_response(
        opener,
        f"{GITLAB}/api/v4/projects/{project_id}/repository/files/sso-proof.txt/raw?ref=main",
    )
    if r_status != 200 or r_body.decode("utf-8", errors="replace") != proof_content:
        raise CheckFailure("GitLab SSO committed file could not be verified")


def login_to_authentik(jar, auth_url, username, password, client, callback):
    """Authenticate and resume exactly the original OIDC request for either policy outcome."""
    authorize = urllib.parse.urlsplit(auth_url)
    query = urllib.parse.parse_qs(authorize.query, keep_blank_values=True)
    if (
        authorize._replace(query="").geturl() != AUTHENTIK + "/application/o/authorize/"
        or query.get("client_id") != [client]
        or query.get("redirect_uri") != [callback]
        or len(query.get("state", [])) != 1 or not query["state"][0]
        or "code" in query
    ):
        raise CheckFailure("Unexpected Authentik authorization request")

    def redirect(url):
        status, _, location, _ = open_no_redirect(jar, url)
        if status != 302 or not location:
            raise CheckFailure("Expected Authentik login redirect")
        target = urllib.parse.urljoin(url, location)
        parsed = urllib.parse.urlsplit(target)
        if parsed.fragment or "code" in urllib.parse.parse_qs(parsed.query, keep_blank_values=True):
            raise CheckFailure("Unexpected authorization response before login")
        return target

    login = redirect(auth_url)
    if login.partition("?")[0] == AUTHENTIK + "/flows/-/default/authentication/":
        login = redirect(login)
    if login.partition("?")[0] != AUTHENTIK + "/if/flow/default-authentication-flow/":
        raise CheckFailure("Unexpected Authentik login flow")
    target, password_submitted = authentik_flow_step(jar, login, username, password)
    resumed = urllib.parse.urlsplit(target)
    if (
        not password_submitted
        or resumed._replace(query="") != authorize._replace(query="")
        or urllib.parse.parse_qs(resumed.query, keep_blank_values=True) != query
    ):
        raise CheckFailure("User did not resume the original authorization request")

    return target, query["state"][0]


def verify_authentik_policy_denial(jar, auth_url, username, password, client, callback):
    target, _ = login_to_authentik(jar, auth_url, username, password, client, callback)
    status, _, location, body = open_no_redirect(jar, target)
    return (
        status == 200 and not location
        and re.search(rb"<title>\s*Permission denied - authentik\s*</title>", body) is not None
    )


def run_gitlab_sso_denied(username, password):
    jar = http.cookiejar.CookieJar()
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPCookieProcessor(jar))
    loc = start_gitlab_oidc(jar, opener)
    denied_blocked = verify_authentik_policy_denial(
        jar, loc, username, password, "gitlab", GITLAB_CALLBACK
    )
    unauth_redirect = verify_gitlab_unauthenticated(jar)
    api_status, _, _ = open_response(opener, f"{GITLAB}/api/v4/user", headers={"Accept": "application/json"})
    return denied_blocked and unauth_redirect and api_status == 401


def _vault_start_oidc(role=""):
    payload = json.dumps({"role": role, "redirect_uri": VAULT_CALLBACK}).encode()
    req = urllib.request.Request(
        f"{VAULT}/v1/auth/oidc/oidc/auth_url",
        data=payload,
        headers={"Content-Type": "application/json", "Accept": "application/json"},
        method="POST",
    )
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=30) as resp:
            if resp.status != 200:
                raise CheckFailure("Vault returned an unexpected OIDC auth_url status")
            doc = json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as err:
        err.read()
        raise CheckFailure(f"Vault OIDC auth_url failed with HTTP {err.code} (check default_role and port-443 allowed_redirect_uris)") from None
    except (urllib.error.URLError, TimeoutError, OSError):
        raise CheckFailure("Vault OIDC auth_url endpoint could not be reached") from None
    auth_url = (doc.get("data") or {}).get("auth_url", "")
    if not auth_url or urllib.parse.urlsplit(auth_url).hostname != "authentik.lab.test":
        raise CheckFailure("Vault OIDC auth_url did not point to authentik.lab.test")
    return auth_url


def run_vault_oidc_allowed(username, password, result):
    jar = http.cookiejar.CookieJar()
    auth_url = _vault_start_oidc(role="")
    _, (state, code) = complete_authentik_oidc(jar, auth_url, username, password, "vault", VAULT_CALLBACK)
    qs = urllib.parse.urlencode({"state": state, "code": code})
    cb_req = urllib.request.Request(f"{VAULT}/v1/auth/oidc/oidc/callback?{qs}", headers={"Accept": "application/json"})
    opener = urllib.request.build_opener(NoRedirect())
    try:
        with opener.open(cb_req, timeout=30) as resp:
            callback_status = resp.status
            cb_doc = json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as err:
        err.close()
        raise CheckFailure(f"Vault OIDC callback token exchange failed with HTTP {err.code}") from None
    except (OSError, ValueError, http.client.HTTPException):
        raise CheckFailure("Vault OIDC callback request failed") from None

    auth = cb_doc.get("auth") if isinstance(cb_doc, dict) else None
    client_token = auth.get("client_token") if isinstance(auth, dict) else None
    if not isinstance(client_token, str) or not client_token:
        raise CheckFailure("Vault OIDC token missing")

    try:
        # Even an unexpected 2xx callback can issue a token that must be revoked.
        if callback_status != 200:
            raise CheckFailure("Unexpected Vault OIDC callback status")
        result.update(default_role_used=True, port_443_callback_used=True, token_issued=True)
        policies = auth.get("policies")
        if not vault_policies_least_privilege(policies):
            raise CheckFailure("Vault OIDC token violated least-privilege default policy")
        result["policies"] = policies
        l_req = urllib.request.Request(
            f"{VAULT}/v1/auth/token/lookup-self",
            headers={"X-Vault-Token": client_token, "Accept": "application/json"},
        )
        with opener.open(l_req, timeout=30) as resp:
            if resp.status != 200:
                raise CheckFailure("Unexpected Vault lookup-self status")
            result["lookup_self_status"] = resp.status
            lookup_doc = json.loads(resp.read().decode("utf-8"))
            if not vault_policies_least_privilege((lookup_doc.get("data") or {}).get("policies")):
                raise CheckFailure("Vault lookup-self reported unexpected policies")
    except (OSError, ValueError, http.client.HTTPException):
        raise CheckFailure("Vault lookup-self request failed") from None
    finally:
        try:
            r_req = urllib.request.Request(
                f"{VAULT}/v1/auth/token/revoke-self",
                headers={"X-Vault-Token": client_token},
                method="POST",
            )
            with opener.open(r_req, timeout=30) as resp:
                result["token_revoked"] = resp.status == 204
        except CLEANUP_ERRORS:
            result["token_revoked"] = False
        if not result["token_revoked"]:
            raise CheckFailure("Vault OIDC token revocation failed") from None


def run_vault_oidc_denied(username, password):
    jar = http.cookiejar.CookieJar()
    auth_url = _vault_start_oidc(role="")
    return verify_authentik_policy_denial(jar, auth_url, username, password, "vault", VAULT_CALLBACK)


def gitlab_sso_passed(evidence):
    if not isinstance(evidence, dict) or evidence.get("schema") != 1 or evidence.get("identities_cleaned") is not True:
        return False
    g = evidence.get("gitlab_sso")
    if not isinstance(g, dict):
        return False
    return all(g.get(k) is True for k in (
        "allowed_logged_in",
        "repo_created",
        "file_committed",
        "file_verified",
        "denied_blocked",
        "denied_unauthenticated",
        "project_cleaned",
    ))


def vault_oidc_passed(evidence):
    if not isinstance(evidence, dict) or evidence.get("schema") != 1 or evidence.get("identities_cleaned") is not True:
        return False
    v = evidence.get("vault_oidc")
    if not isinstance(v, dict):
        return False
    return (
        all(v.get(k) is True for k in (
            "default_role_used",
            "port_443_callback_used",
            "token_issued",
            "token_revoked",
            "denied_blocked",
        ))
        and v.get("lookup_self_status") == 200
        and vault_policies_least_privilege(v.get("policies"))
    )


def run(args):
    require_guest()
    if not re.fullmatch(r"[0-9a-f]{64}", args.source_fingerprint):
        raise CheckFailure("source-content fingerprint is missing or malformed")
    if not re.fullmatch(r"[0-9a-f]{32}", args.attempt_id):
        raise CheckFailure("SSO attempt identifier is missing or malformed")
    auth_token = AUTHENTIK_TOKEN_FILE.read_text().strip()
    gitlab_token = GITLAB_TOKEN_FILE.read_text().strip()
    if not auth_token or not gitlab_token:
        raise CheckFailure("bootstrap Authentik or GitLab admin token is missing")

    nonce = secrets.token_hex(6)
    password = secrets.token_urlsafe(24)
    authentik_records = []
    gitlab_artifacts = GitLabArtifacts()
    evidence = {
        "schema": 1,
        "test": "installed-gitlab-and-vault-oidc-sso",
        "checked_at": datetime.now(timezone.utc).isoformat(),
        "source_fingerprint": args.source_fingerprint,
        "attempt_id": args.attempt_id,
        "status": "FAIL",
        "identities_cleaned": False,
        "gitlab_sso": {
            "allowed_logged_in": False,
            "repo_created": False,
            "file_committed": False,
            "file_verified": False,
            "denied_blocked": False,
            "denied_unauthenticated": False,
            "project_cleaned": False,
        },
        "vault_oidc": {
            "default_role_used": False,
            "port_443_callback_used": False,
            "token_issued": False,
            "policies": [],
            "lookup_self_status": 0,
            "token_revoked": False,
            "denied_blocked": False,
        },
    }

    failure = None
    try:
        allowed_name, denied_name = create_identities(auth_token, nonce, password, authentik_records)

        try:
            gitlab_artifacts.usernames.append(allowed_name)
            run_gitlab_sso_allowed(allowed_name, password, nonce, gitlab_artifacts)
            evidence["gitlab_sso"].update({
                "allowed_logged_in": True,
                "repo_created": True,
                "file_committed": True,
                "file_verified": True,
            })
            gitlab_artifacts.usernames.append(denied_name)
            if run_gitlab_sso_denied(denied_name, password):
                evidence["gitlab_sso"].update({
                    "denied_blocked": True,
                    "denied_unauthenticated": True,
                })
            else:
                failure = failure or CheckFailure("denied non-adults user was not cleanly blocked from GitLab SSO")
        except CheckFailure as err:
            failure = failure or err

        try:
            run_vault_oidc_allowed(allowed_name, password, evidence["vault_oidc"])
            if run_vault_oidc_denied(denied_name, password):
                evidence["vault_oidc"]["denied_blocked"] = True
            else:
                failure = failure or CheckFailure("denied non-adults user was not cleanly blocked from Vault OIDC")
        except CheckFailure as err:
            failure = failure or err
    except CheckFailure as err:
        failure = failure or err
    finally:
        ak_clean = cleanup_authentik_identities(auth_token, authentik_records)
        gl_clean = cleanup_gitlab_artifacts(gitlab_token, gitlab_artifacts)
        evidence["gitlab_sso"]["project_cleaned"] = gl_clean
        evidence["identities_cleaned"] = ak_clean and gl_clean and evidence["vault_oidc"]["token_revoked"]
        if failure is None and gitlab_sso_passed(evidence) and vault_oidc_passed(evidence):
            evidence["status"] = "PASS"
        write_evidence(args.evidence, evidence)

    if evidence["status"] != "PASS":
        raise failure or CheckFailure("GitLab SSO or Vault OIDC gate did not satisfy all fail-closed checks")
    print("installed GitLab SSO (login + repo/file CRUD + deny) and Vault OIDC (default role + port-443 + default policy + deny) passed")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source-fingerprint", required=True, help="SHA-256 fingerprint of synchronized release sources")
    parser.add_argument("--attempt-id", required=True, help="Unique identifier generated by the release runner")
    parser.add_argument("--evidence", default="logs/release-check/sso-evidence.json")
    run(parser.parse_args(argv))


if __name__ == "__main__":
    try:
        main()
    except CheckFailure as err:
        print(f"ERROR: {err}", file=sys.stderr)
        raise SystemExit(1) from None
