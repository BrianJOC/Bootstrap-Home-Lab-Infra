# Experimental ARM64 QEMU Release Verification — 2026-12-17

Milestone 1 (`HND-2026-0001`, ticket `tr-m104`) completed end-to-end verification on a brand-new ARM64 Ubuntu QEMU overlay created from `test/images/output/base-aarch64.qcow2` using `scripts/dev-authorized.py` and `scripts/release-check.py`.

No real homelab host, UniFi, TrueNAS, Cloudflare, GitLab, Vault, or production credential was touched. `test/images/preserved-recovered-20261019T185126Z.qcow2` remained untouched on disk (`40,252,538,880` bytes, mtime `Oct 19 14:38`).

## Verdict Summary

- **Source commit:** `2809ace` (`feat/tr-m104-qemu-verification`)
- **Source fingerprint:** `6450725317c05ff91ee93643838bc1c40c6ef7b8ad406fb143f72de587f5e6a5`
- **Fixture identity:** `8f79c5e43d234b109ed2128f7d2b346d:4a688ca7-6b2a-437b-a1d3-072057e288a9`
- **Scope:** `experimental-no-backup-qemu-gitlab-managed-web-service`
- **Experimental release verdict (`logs/release-check/result.json`):** `"ready": true` (`READY: YES`, `release-status` exit `0`)
- **Physical hardware verdict:** `"physical_ready": false` (`raspberry-pi`: `MISSING_TEST` — QEMU ARM64 is not physical Raspberry Pi hardware)
- **Checked at:** `2026-12-17T03:54:51Z`

## Gate Results & Timings

| Phase / Gate | Status | Duration / Notes |
| --- | --- | --- |
| `release-source` (`doctor`, `fixture-tests`, `source`, `generated`, `gateway`) | `PASS` | `32s` total across all 5 local source, unit, generated-project, and OAuth2 gateway checks |
| `release-standup` (`mocks`, `vm`, `identity`, `sync`, `toolchain-cache`, `bootstrap`, `guest`, `fresh-install`) | `PASS` | `21m12s` total on a newly created ARM64 overlay (`vm`: `12.4s`, warm SHA-256-verified host `toolchain-cache` restore: `8.4s`, full `bootstrap`: `20m45s`) |
| `seed-source-binding` | `PASS` | `367` seeded GitLab files matched synchronized source at `f9ff46136f2fdded406d5502c7f3faa28c4a43f9` |
| `merge-lifecycle` | `PASS` | `16m58s` total for full MR deploy, core DNS/host-timer change, installed Authentik E2E, no-change rerun, interrupted resume, reviewed removal MR, and post-removal rerun |
| `authentik-login` | `PASS` | Installed Authentik E2E matched active deploy pipeline (`pipeline 386`) |
| `full-resume` | `PASS` | Interrupted protected-main reconcile canceled and recovered cleanly across all `8` Terraform states |
| `release-status` | `PASS` | Exit `0`, `READY: YES`, `ready: true`, `physical_ready: false` |
| `raspberry-pi` | `MISSING_TEST` | Deferred to Milestone 2 physical Raspberry Pi verification (`DEC-002`) |

## GitLab Acceptance Lifecycle Telemetry

- **Deploy MR `!1`** (`test/gitops-acceptance-6a39dbda7008`, head `b636af5b9ba1e3c0d93c27ada354fa4c8854efe9`):
  - MR `plan`: `pipeline 384` (`success`)
  - Protected-main `reconcile`: `pipeline 386` (`success`, merge commit `78a7c24046e6829632e40e0693d11d06f9d1223a`)
  - Verified core DNS (`gitops-proof.lab.test`), host timer (`37m` randomized delay), trusted wildcard TLS + Authentik redirect, and internal `bootstrap-gitops-health` application probe.
- **Installed Authentik E2E (`authentik-login`)**:
  - Bound to `pipeline 386` / `78a7c24046e6829632e40e0693d11d06f9d1223a`
  - Allowed user (`adults` group): `allowed_http_status=200`, `allowed_reached_application=true`
  - Denied user (non-`adults`): `denied_http_status=200`, `denied_forbidden=true`, `denied_enforced_by=authentik-policy`, `denied_app_redirect_status=302`
  - Ephemeral test identities cleaned up (`identities_cleaned=true`).
- **No-Change Rerun (`no-change`)**:
  - `pipeline 387` (`success`, zero Terraform mutation summaries).
- **Interrupted Protected-Main Resume (`full-resume`)**:
  - Interrupted pipeline: `pipeline 388` (`canceled`, SHA `78a7c24046e6829632e40e0693d11d06f9d1223a`)
  - Recovery pipeline: `pipeline 389` (`success`, SHA `78a7c24046e6829632e40e0693d11d06f9d1223a`)
  - `states_compared=8`, `state_preserved=true`, `secrets_preserved=true`, `cancel_observed=true`.
- **Reviewed Removal MR `!2`** (`test/gitops-remove-whoami-5c4875c50e5a`, head `2c8748ac3b16cb0bc86bcd3a4b3e9149f8e8e4ba`):
  - MR `plan`: `pipeline 391` (`success`)
  - Protected-main `reconcile`: `pipeline 392` (`success`, merge commit `4ddee08d83e33b65ecd007578a59f515c603c012`)
  - Verified `whoami` DNS record, Authentik application/provider/policy teardown, `whoami` and `whoami-access` Helm release removal, nginx route removal, empty `gitops-services.json` health check, and retained core DNS/timer health.
- **Post-Removal No-Change Rerun (`post-removal`)**:
  - `pipeline 393` (`success`, zero Terraform mutation summaries) + post-removal verification passed.

## Guest Resource & Reliability Metrics

- **Toolchain cache (`ASSUMP-001`, `tr-m102`, `tr-m103`):** Warm SHA-256-verified host cache (`aarch64`, ~645 MiB compressed) restored `~/.cache/hermit`, `~/.cache/uv`, and `ansible/collections` in `8.4s` with zero external GitHub TLS/EOF errors.
- **Memory headroom (`tr-m124`):** `7920 MiB` total RAM, `1602 MiB` available after full lifecycle (`0B` swap, `0` OOM kills).
- **Disk usage:** `23G` used / `58G` total (`40%` used, `35G` free).
- **Technitium DNS (`tr-m127`):** `21,557` total queries, `0` dropped (QPM rate-limit bypass active for loopback and private RFC1918/ULA CIDRs).

## Defects Diagnosed & Resolved During `tr-m104`

All defects found during live fresh-guest convergence were tracked as narrow `discovered-from: tr-m104` tickets with red-green TDD tests and `verify-gate` checks (`tr-m105` through `tr-m129`):

- **Bootstrap & Terraform init/lockfile (`tr-m105`–`tr-m108`, `tr-m113`):** Added `TF_PLUGIN_CACHE_DIR`, 5m init timeouts, 3-attempt bounded retries, multi-platform `.terraform.lock.hcl` across all 7 roots, `-lockfile=readonly` where locked, and read-only `sys/audit` Vault policy for `gitlab-plan`.
- **Host package locks & cache isolation (`tr-m109`, `tr-m110`, `tr-m119`, `tr-m122`, `tr-m126`):** Added `lock_timeout: 300` to `nginx`, `postgresql_install`, and `gitlab_install` apt tasks; UID-scoped `/tmp` Go/Ansible cache paths; set `PYTHONDONTWRITEBYTECODE=1` in root `bootstrap-gitops-host` so `gitlab-runner`'s `.venv` is never poisoned with root-owned `.pyc` files.
- **Kubernetes, CoreDNS, OAuth2 Proxy, and ACME CA trust (`tr-m111`, `tr-m112`, `tr-m114`, `tr-m115`, `tr-m117`, `tr-m123`):** Passed absolute chart/postrender paths into `web-service`, retried `k3s` node readiness and `kubectl` health probes, deployed `kube-system/coredns-custom` forwarding internal domain queries to Technitium, propagated custom ACME CA bundle to `oauth2-proxy` (`--provider-ca-file`), and switched `cookieSecret` to URL-safe base64 (`b64_url`).
- **8 GiB single-host stability & DNS throughput (`tr-m124`, `tr-m127`):** Tuned GitLab Omnibus (`puma['worker_processes'] = 0`, `sidekiq['concurrency'] = 5`, disabled bundled Prometheus and KAS) freeing ~1.6 GiB RAM, and bypassed Technitium QPM rate limits for loopback and RFC1918/ULA private ranges (eliminating Docker bridge NAT `172.18.0.1` query drops).
- **Last-service deletion lifecycle (`tr-m125`, `tr-m128`):** Omitted empty `"module"` block in `ServiceRoot()` when zero services remain, and ensured `Load()` / `HostRuntime()` / `gitops_runtime` serialize empty `gitops_services` as JSON `[]` instead of `null`.
- **Authentik 2026 SPA flow & acceptance runner hardening (`tr-m116`, `tr-m118`, `tr-m120`, `tr-m121`, `tr-m126`, `tr-m129`):** Drove Authentik's multi-flow SPA (`default-authentication-flow` → `default-provider-authorization-implicit-consent`) and fail-closed IdP policy denial verification (`authentik-policy` + `302` unauthenticated redirect check), matched GitLab 19.7 timestamp-prefixed job traces in `MUTATION_SUMMARY` and `verify_authentik_removal`, converged `no-change` before `full-resume`, and added bounded retries for transient nginx reloads, MR pipeline/mergeability `405`s, and `502/503/504`/DNS blips.

## Explicitly Deferred Scope (Unwaived)

- **Milestone 2 (`DEC-002`):** Physical single ARM64 Raspberry Pi hardware verification (`raspberry-pi: MISSING_TEST`, `physical_ready: false`) covering real Pi OS/kernel, storage I/O, thermal/memory soak, and physical CI workload.
- **Milestone 3:** Backup artifact coverage & commit-bound GitLab checkpoints (`F2`/`F3`), blank-laptop controller adoption (`F4`), maintenance hooks & observability integrations (`F5`/`F6`), wizard backup/paging UX & automatic Vault certificate sync (`F7`/`F8`), and native-protocol/bare-metal adapters (`SC-4`, `SC-6`).

No credential values, API tokens, raw API response bodies, or private Terraform state contents are recorded in this report.
