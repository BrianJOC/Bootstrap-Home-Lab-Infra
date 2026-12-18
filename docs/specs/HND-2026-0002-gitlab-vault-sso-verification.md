# Specification — HND-2026-0002 (GitLab & Vault Human OIDC SSO Remediation and Release Gates)

- **Handoff ID:** `HND-2026-0002`
- **Effort Tier:** `tier-2-standard`
- **Door Type:** `two-way`

## 1. Objective & Non-Goals

- **Requested Outcome:** Fix the two live human-SSO wiring defects caught against the bootstrapped ARM64 QEMU guest (GitLab Omnibus custom ACME CA trust and Vault OIDC redirect URI / default role configuration) and add deterministic, fail-closed automated `gitlab-sso` and `vault-oidc` verification gates to `scripts/release-check.py` so regressions are caught automatically without manual inspection.
- **Non-Goals:**
  - Mutating any real homelab host, physical Raspberry Pi, UniFi, TrueNAS, Cloudflare, or production Vault/GitLab instance.
  - Changing the internal Vault API/JWT address (`https://vault.<domain>:8200`) used by GitLab CI JWT auth, Terraform, or host health/renewal scripts.
  - Expanding Vault OIDC human token permissions beyond `token_policies = ["default"]` (least-privilege remains enforced per `DEC-002`).
  - Modifying or certifying the physical `raspberry-pi` hardware gate (`physical_ready` remains `false` on QEMU).
  - Committing `.trellis/handoffs/`, `.trellis/tickets/`, or `.trellis/verdicts/` files into git (`DEC-001`).

## 2. Interfaces & Invariants

### 2.1 GitLab Omnibus Custom ACME CA Trust (`DEC-003`)

- **Problem:** `ansible/roles/tls_lego/tasks/configure.yml` installs custom/test ACME CAs at `/usr/local/share/ca-certificates/acme-test-ca.crt` and `/usr/local/share/ca-certificates/acme-test-issuing-ca.crt` and runs `update-ca-certificates --fresh`. GitLab Omnibus bundles its own embedded OpenSSL trust store (`/opt/gitlab/embedded/ssl/certs/`) managed from `/etc/gitlab/trusted-certs/`, ignoring OS-only CA additions and causing OmniAuth OpenID Connect discovery/token exchange against `https://authentik.<domain>` to fail with `certificate verify failed (unable to get local issuer certificate)`.
- **Contract (`ansible/roles/gitlab_install/tasks/reconcile.yml`):**
  1. Ensure `/etc/gitlab/trusted-certs` exists (`root:root`, mode `0755`).
  2. Discover any present custom ACME CA files matching `/usr/local/share/ca-certificates/acme-test*.crt` on the target host (no-op on production Let's Encrypt installations where no test CA files exist).
  3. Copy each present custom ACME CA certificate into `/etc/gitlab/trusted-certs/<basename>` (`root:root`, mode `0644`, `remote_src: true`).
  4. Trigger `gitlab-ctl reconfigure` whenever either `gitlab.rb` OR any `/etc/gitlab/trusted-certs/` entry changes so Omnibus hashes the certificates into `/opt/gitlab/embedded/ssl/certs/` and restarts/reloads OmniAuth TLS trust cleanly.
- **Invariant:** Production Let's Encrypt runs with no `acme-test*.crt` files perform zero unnecessary copies or reconfigures; custom/Pebble ACME environments trust the issuing CA in GitLab Omnibus Ruby with zero `verify_ssl: false` or TLS verification bypasses.

### 2.2 Vault OIDC Callback URI & Default Role (`DEC-002`, `DEC-003`)

- **Problem:** Both `terraform/modules/vault-oidc/main.tf` and Authentik's `vault` OAuth2 provider (`internal/stages/stage5_authentik.go` and `internal/gitops/project.go`) registered `https://vault.<domain>:8200/ui/vault/auth/oidc/oidc/callback`, whereas Nginx proxies the browser UI at port `443` (`https://vault.<domain>`). Additionally, `vault_jwt_auth_backend.oidc` left `default_role` empty (`""`).
- **Contract — Vault OIDC Service Definition (`internal/stages/stage5_authentik.go`, `internal/gitops/project.go`):**
  - `redirect_uri`: `"https://vault." + domain + "/ui/vault/auth/oidc/oidc/callback"` (port `443` via Nginx; no loopback `localhost:8250` callback registered).
  - `groups`: `[]string{"adults"}` (unchanged).
  - Existing `terraform/modules/authentik-config/main.tf` schema remains unchanged; `authentik_application.service.meta_launch_url = regex("^https://[^/]+", each.value.redirect_uri)` automatically points Authentik's Vault launch tile to `https://vault.<domain>` (port `443`).
  - Internal `vault_address` (`https://vault.<domain>:8200`) remains unchanged everywhere.
- **Contract — Vault OIDC Terraform Module (`terraform/modules/vault-oidc/main.tf`):**
  - Set `default_role = "default"` on `vault_jwt_auth_backend.oidc`.
  - Keep `token_policies = ["default"]` on `vault_jwt_auth_backend_role.default` (`DEC-002`).
  - Set `allowed_redirect_uris` to:
    ```hcl
    allowed_redirect_uris = [
      "https://vault.${var.internal_domain}/ui/vault/auth/oidc/oidc/callback",
    ]
    ```
  - Preserve `oidc_discovery_url = "https://authentik.${var.internal_domain}/application/o/vault/"`, `bound_audiences = [var.oidc_client_id]`, `user_claim = "sub"`, and `role_type = "oidc"`. If Vault's live OIDC discovery against Pebble requires explicit CA configuration beyond the OS CA store, accept an optional `oidc_discovery_ca_pem = ""` variable populated only when custom test CA certs exist (never disabling TLS verification).

### 2.3 Deterministic Automated Release Gates (`DEC-004`)

- **New Guest Verifier (`scripts/test-gitops-guest-sso.py` + `scripts/test-gitops-guest-sso-unit.py`):**
  - Pure stdlib Python (zero third-party browser dependencies), strictly gated to the disposable guest (`require_guest()`), with explicit per-user `http.cookiejar.CookieJar` instances (no mutable module globals).
  - Creates ephemeral Authentik `allowed` (`adults` group) and `denied` (non-`adults`) test users via `~/.bootstrap/authentik-bootstrap-token`, and guarantees deletion of both Authentik identities and any created GitLab user/project in `finally:`.
  - **Check 1 — `gitlab-sso`:**
    1. **Allowed user (`adults`):** Fetches `https://gitlab.lab.test/users/sign_in`, extracts the OmniAuth CSRF token and POSTs `/users/auth/openid_connect`, verifies redirect to `https://authentik.lab.test/application/o/authorize/...` → completes Authentik's live multi-step login/authorization flow → follows callback to `https://gitlab.lab.test/users/auth/openid_connect/callback` → verifies authenticated GitLab session (non-sign-in landing + `/api/v4/user` or authenticated session user matches the ephemeral username) → creates a disposable project (`sso-proof-<nonce>`) and commits a file (`sso-proof.txt`) via the authenticated SSO user session → verifies the committed file reads back cleanly → deletes the disposable project and SSO user in `finally:`.
    2. **Denied user (non-`adults`):** Runs the same GitLab OmniAuth flow through Authentik and verifies Authentik's policy blocks authorization AND GitLab never creates an authenticated session for the denied user (fail-closed check on `https://gitlab.lab.test/` redirecting to `/users/sign_in`).
  - **Check 2 — `vault-oidc`:**
    1. **Allowed user (`adults`):** Calls `POST https://vault.lab.test/v1/auth/oidc/oidc/auth_url` with `{"role": "", "redirect_uri": "https://vault.lab.test/ui/vault/auth/oidc/oidc/callback"}` (proving `default_role = "default"` AND port-443 `allowed_redirect_uris` through Nginx!) → receives a valid `auth_url` pointing to `https://authentik.lab.test/application/o/authorize/...` → completes Authentik's live login/authorization flow → captures `code` and `state` from the `302` callback to `https://vault.lab.test/ui/vault/auth/oidc/oidc/callback` → exchanges them via `GET https://vault.lab.test/v1/auth/oidc/oidc/callback?state=...&code=...` → verifies Vault issues a real non-empty `client_token` with `policies == ["default"]` (`DEC-002`) → verifies `GET /v1/auth/token/lookup-self` succeeds (`HTTP 200`) and revokes the ephemeral token via `POST /v1/auth/token/revoke-self`.
    2. **Denied user (non-`adults`):** Requests `auth_url` from Vault, authenticates to Authentik, and verifies Authentik's policy blocks issuance (no callback `code` issued, no Vault token obtained).
  - **Evidence Contract (`logs/release-check/sso-evidence.json`):**
    - Records schema `1`, `source_fingerprint`, `fixture`, `checked_at`, `identities_cleaned: true`, and sanitized boolean/status outcomes for `gitlab_sso` and `vault_oidc` (never storing tokens, passwords, cookies, or raw HTML/API secrets).
- **Release Runner Integration (`scripts/release-check.py`, `justfile`):**
  - Add `"gitlab-sso"` and `"vault-oidc"` to `GATES` in `scripts/release-check.py` (14 required experimental gates total; `raspberry-pi` remains `MISSING_TEST` and `physical_ready: false`).
  - Run `scripts/test-gitops-guest-sso.py` during `verify()` after `seed-source-binding`, collect its `RELEASE_EVIDENCE:` payload bound to current `source_fingerprint` and `fixture`, and validate both `gitlab-sso` and `vault-oidc` fail-closed in `evaluate_sso_evidence()` (both passing AND invalidation on fixture/source change).
  - Add `bin/python scripts/test-gitops-guest-sso-unit.py` to `justfile`'s `test-release-check` target.

### 2.4 Failure Modes & Blast Radius

- **Failure Modes (fail-closed):**
  - GitLab OmniAuth returns `/users/sign_in` with an error banner or TLS verification failure → `gitlab-sso` records `FAIL`, `ready` stays `false`.
  - Vault `/v1/auth/oidc/oidc/auth_url` returns HTTP 400 (`Invalid role` or `redirect_uri` mismatch) or `/v1/auth/oidc/oidc/callback` returns non-200 / missing `default` policy → `vault-oidc` records `FAIL`, `ready` stays `false`.
  - Denied non-`adults` user obtains either a GitLab session or a Vault callback `code` → gate fails closed with `FAIL`.
  - Any ephemeral Authentik user, GitLab user/project, or Vault token fails cleanup → `identities_cleaned: false` → `release-check.py` fails the gate.
- **Blast Radius:**
  - Allowed: `ansible/roles/gitlab_install/**`, `terraform/modules/vault-oidc/**`, `internal/stages/stage5_authentik.go`, `internal/stages/stage5_authentik_test.go`, `internal/gitops/**`, `scripts/**`, `justfile`, `docs/**`, `reports/evidence/**`, `reports/repository-review-2026-07-26.html` (max 8 files per slice).
  - Forbidden: `test/images/preserved-recovered-20261019T185126Z.qcow2`, `test/keys/test_id_ed25519`, `.env`, `vault-init.json`, `config.yaml`, and committing any `.trellis/handoffs/HND-2026-0002.yaml`, `.trellis/tickets/**`, or `.trellis/verdicts/**` files.

## 3. Decision Traceability Matrix

| Decision ID | Normalized Constraint | Verification Mechanism |
| :--- | :--- | :--- |
| `DEC-001` | Branch cleanly from merged `origin/main` as a follow-on PR; never commit `.trellis/` handoffs, tickets, or verdicts into git. | `git diff --name-only origin/main..HEAD` contains zero `.trellis/(handoffs|tickets|verdicts)/` paths |
| `DEC-002` | Keep least-privilege `token_policies = ["default"]` on Vault's OIDC `default` role while Authentik gates login to `adults`. | `terraform/modules/vault-oidc/main.tf` inspection + `vault-oidc` gate asserting `policies == ["default"]` and non-`adults` denial |
| `DEC-003` | Set Vault OIDC `default_role = "default"`, allow strictly the port-443 Nginx callback (`https://vault.<domain>/ui/vault/auth/oidc/oidc/callback`) in both Vault and Authentik (keeping `:8200` for internal API/JWT, no loopback `localhost:8250`), and sync custom ACME CAs into `/etc/gitlab/trusted-certs/`. | `bin/just lint-all` + Go/Python unit tests + fresh-guest `bin/just release-standup` + `bin/just release-verify` |
| `DEC-004` | Add deterministic, fail-closed `gitlab-sso` (login + repo/file create + cleanup + deny) and `vault-oidc` (login + token/policy + deny) checks as required gates in `scripts/release-check.py`. | `bin/just test-release-check` + `bin/just release-source` + `bin/just release-standup` + `bin/just release-verify` + `bin/just release-status` (exit `0`, `READY: YES`, 14/14 experimental gates `PASS`, `physical_ready: false`) |

## 4. Architecture Decision Record (Authentication Boundary Changes)

- **Context:** Live browser testing against the Milestone 1 ARM64 QEMU guest proved that while GitLab CI JWT auth and `whoami` OAuth2 Proxy SSO worked, human browser SSO failed on both GitLab (Omnibus Ruby ignores OS CA store for custom ACME CAs) and Vault (both Vault and Authentik registered port `:8200` instead of Nginx port `443`, and `default_role` was unset).
- **Decision:**
  1. Keep internal machine-to-machine Vault API/JWT endpoints on `https://vault.<domain>:8200`, while binding human Vault OIDC callbacks strictly to the Nginx port-443 origin (`https://vault.<domain>/ui/vault/auth/oidc/oidc/callback`), with `default_role = "default"` and least-privilege `token_policies = ["default"]` (omitting `http://localhost:8250/oidc/callback` for a tighter allowlist and simpler Authentik module schema).
  2. Trust custom ACME CAs in GitLab Omnibus via `/etc/gitlab/trusted-certs/` (never disabling TLS verification) and prove both GitLab and Vault human OIDC flows deterministically on every `release-verify` run using stdlib Python HTTP/OIDC clients with fail-closed positive and negative assertions.
- **Alternatives Considered:**
  1. *Disable TLS verification (`verify_ssl: false`) in GitLab OmniAuth for test environments:* Rejected because it weakens the exact TLS verification path under test and introduces test-only security divergence.
  2. *Expose Vault UI on `:8200` in browser URLs or migrate internal Vault API traffic off `:8200`:* Rejected because Nginx already terminates TLS for all human UIs on port `443`, and changing internal `:8200` API/JWT audiences unnecessarily widens blast radius across GitLab CI, Terraform, and host renewal scripts.
  3. *Rely on headless Chrome/Playwright inside `release-verify`:* Rejected because adding a browser runtime inside the ARM64 QEMU guest increases memory pressure and flakiness, whereas deterministic stdlib Python HTTP/OIDC flow verification exercises the exact same real HTTP endpoints, redirects, CSRF tokens, cookies, and APIs cleanly inside `release-check.py` (supplemented by an optional host Chrome visual spot-check).
- **Consequences & Recovery:**
  - Blast radius is isolated to GitLab CA trust sync, Vault/Authentik OIDC redirect URI configuration, and release-check verification scripts.
  - Rollback is a standard `git revert` on the follow-on PR branch; Terraform re-apply restores prior OIDC redirect URIs cleanly with zero data or state loss.
