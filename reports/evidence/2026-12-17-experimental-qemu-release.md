# Experimental ARM64 QEMU Release Verification — 2026-12-17

Milestone 1 (`HND-2026-0001`, ticket `tr-m104`) completed end-to-end verification on a brand-new ARM64 Ubuntu QEMU overlay created from `test/images/output/base-aarch64.qcow2` using `scripts/dev-authorized.py` and `scripts/release-check.py`.

No real homelab host, UniFi, TrueNAS, Cloudflare, GitLab, Vault, or production credential was touched. `test/images/preserved-recovered-20261019T185126Z.qcow2` remained untouched on disk (`40,252,538,880` bytes, mtime `Oct 19 14:38`).

## Verdict Summary

- **Source commit:** `c687b2c` (`feat/tr-m104-qemu-verification`)
- **Source fingerprint:** `e1576fbdeb63022f44f6896bcffdd69338b87d40be2ef70a287e8893874b2712`
- **Fixture identity:** `8f79c5e43d234b109ed2128f7d2b346d:9a16da99-d66a-4b6c-a257-1a58a721d3a9`
- **Scope:** `experimental-no-backup-qemu-gitlab-managed-web-service`
- **Experimental release verdict (`logs/release-check/result.json`):** `"ready": true` (`READY: YES`, `release-status` exit `0`)
- **Physical hardware verdict:** `"physical_ready": false` (`raspberry-pi`: `MISSING_TEST` — QEMU ARM64 is not physical Raspberry Pi hardware)
- **Checked at:** `2026-12-17T06:38:22Z`

## Gate Results & Timings

| Phase / Gate | Status | Duration / Notes |
| --- | --- | --- |
| `release-source` (`doctor`, `fixture-tests`, `source`, `generated`, `gateway`) | `PASS` | `33s` total across all 5 local source, unit (75 Python fixtures), generated-project, and OAuth2 gateway checks |
| `release-standup` (`mocks`, `vm`, `identity`, `sync`, `toolchain-cache`, `bootstrap`, `guest`, `fresh-install`) | `PASS` | `18m49s` total on a newly created ARM64 overlay (`vm`: `12.5s`, warm SHA-256-verified host `toolchain-cache` restore: `8.6s`, full `bootstrap`: `18m21s`) |
| `seed-source-binding` | `PASS` | `367` seeded GitLab files matched synchronized source at `7ff1ac8b4543bbdfe6cfce1076f0bb5dc6759978` |
| `merge-lifecycle` | `PASS` | `15m22s` total (`release-verify`) for full MR deploy, core DNS/host-timer change, installed Authentik E2E, no-change rerun, interrupted resume, reviewed removal MR, and post-removal rerun |
| `authentik-login` | `PASS` | Installed Authentik E2E matched active deploy pipeline (`pipeline 387`) |
| `full-resume` | `PASS` | Interrupted protected-main reconcile canceled and recovered cleanly across all `8` Terraform states |
| `release-status` | `PASS` | Exit `0`, `READY: YES`, `ready: true`, `physical_ready: false` |
| `raspberry-pi` | `MISSING_TEST` | Deferred to Milestone 2 physical Raspberry Pi verification (`DEC-002`) |

## GitLab Acceptance Lifecycle Telemetry

- **Deploy MR `!1`** (`test/gitops-acceptance-7af0cf7c33b1`, head `2253bd7bf8bb932c46aec0e15880ebd0c2be6a13`):
  - MR `plan`: `pipeline 386` (`success`, after first-boot `apt-daily-upgrade` settled)
  - Protected-main `reconcile`: `pipeline 387` (`success`, merge commit `e5e3e7989a0f1e45f7882fddc1ae4693c1c2d844`)
  - Verified core DNS (`gitops-proof.lab.test`), host timer (`37m` randomized delay), trusted wildcard TLS + Authentik redirect, and internal `bootstrap-gitops-health` application probe.
- **Installed Authentik E2E (`authentik-login`)**:
  - Bound to `pipeline 387` / `e5e3e7989a0f1e45f7882fddc1ae4693c1c2d844`
  - Allowed user (`adults` group): `allowed_http_status=200`, `allowed_reached_application=true`
  - Denied user (non-`adults`): `denied_http_status=200`, `denied_forbidden=true`, `denied_enforced_by=authentik-policy`, `denied_app_redirect_status=302`
  - Ephemeral test identities cleaned up (`identities_cleaned=true`).
- **No-Change Rerun (`no-change`)**:
  - `pipeline 388` (`success`, zero Terraform mutation summaries).
- **Interrupted Protected-Main Resume (`full-resume`)**:
  - Interrupted pipeline: `pipeline 389` (`canceled`, SHA `e5e3e7989a0f1e45f7882fddc1ae4693c1c2d844`)
  - Recovery pipeline: `pipeline 390` (`success`, SHA `e5e3e7989a0f1e45f7882fddc1ae4693c1c2d844`)
  - `states_compared=8`, `state_preserved=true`, `secrets_preserved=true`, `cancel_observed=true`.
- **Reviewed Removal MR `!2`** (`test/gitops-remove-whoami-6ad65429c8d2`, head `6d899f5e645d9a024817fa14e9964b15e18350a3`):
  - MR `plan`: `pipeline 391` (`success`)
  - Protected-main `reconcile`: `pipeline 393` (`success`, merge commit `8a283b4468fffd624e9a322a0445f7fdc613a64d`)
  - Verified `whoami` DNS record, Authentik application/provider/policy teardown, `whoami` and `whoami-access` Helm release removal, nginx route removal, empty `gitops-services.json` health check, and retained core DNS/timer health.
- **Post-Removal No-Change Rerun (`post-removal`)**:
  - `pipeline 394` (`success`, zero Terraform mutation summaries) + post-removal verification passed.

## Guest Resource & Reliability Metrics

- **Toolchain cache (`ASSUMP-001`, `tr-m102`, `tr-m103`):** Warm SHA-256-verified host cache (`aarch64`, ~645 MiB compressed) restored `~/.cache/hermit`, `~/.cache/uv`, and `ansible/collections` in `8.6s` with zero external GitHub TLS/EOF errors.
- **Memory headroom (`tr-m124`):** `7920 MiB` total RAM, `1816 MiB` available after full lifecycle (`0B` swap, `0` OOM kills).
- **Disk usage:** `23G` used / `58G` total (`40%` used, `35G` free).
- **Technitium DNS (`tr-m127`):** `19,476` total queries, `0` dropped (QPM rate-limit bypass active for loopback and private RFC1918/ULA CIDRs).

## Defects Diagnosed & Resolved During `tr-m104`

All defects found during live fresh-guest convergence and Round-1 principles review were tracked as narrow `discovered-from: tr-m104` tickets with red-green TDD tests and `verify-gate` checks (`tr-m105` through `tr-m130`):

- **Bootstrap & Terraform init/lockfile (`tr-m105`–`tr-m108`, `tr-m113`):** Added `TF_PLUGIN_CACHE_DIR`, 5m init timeouts, 3-attempt bounded retries, multi-platform `.terraform.lock.hcl` across all 7 roots, `-lockfile=readonly` where locked, and read-only `sys/audit` Vault policy for `gitlab-plan`.
- **Host package locks & cache isolation (`tr-m109`, `tr-m110`, `tr-m119`, `tr-m122`, `tr-m126`):** Added `lock_timeout: 300` to `nginx`, `postgresql_install`, and `gitlab_install` apt tasks; UID-scoped `/tmp` Go/Ansible cache paths; set `PYTHONDONTWRITEBYTECODE=1` in root `bootstrap-gitops-host` so `gitlab-runner`'s `.venv` is never poisoned with root-owned `.pyc` files.
- **Kubernetes, CoreDNS, OAuth2 Proxy, and ACME CA trust (`tr-m111`, `tr-m112`, `tr-m114`, `tr-m115`, `tr-m117`, `tr-m123`):** Passed absolute chart/postrender paths into `web-service`, retried `k3s` node readiness and `kubectl` health probes, deployed `kube-system/coredns-custom` forwarding internal domain queries to Technitium, propagated custom ACME CA bundle to `oauth2-proxy` (`--provider-ca-file`), and switched `cookieSecret` to URL-safe base64 (`b64_url`).
- **8 GiB single-host stability & DNS throughput (`tr-m124`, `tr-m127`):** Tuned GitLab Omnibus (`puma['worker_processes'] = 0`, `sidekiq['concurrency'] = 5`, disabled bundled Prometheus and KAS) freeing ~1.6–1.8 GiB RAM, and bypassed Technitium QPM rate limits for loopback and RFC1918/ULA private ranges (eliminating Docker bridge NAT `172.18.0.1` query drops).
- **Last-service deletion lifecycle (`tr-m125`, `tr-m128`):** Omitted empty `"module"` block in `ServiceRoot()` when zero services remain, and ensured `Load()` / `HostRuntime()` / `gitops_runtime` serialize empty `gitops_services` as JSON `[]` instead of `null`.
- **Authentik 2026 SPA flow, acceptance runner & review hardening (`tr-m116`, `tr-m118`, `tr-m120`, `tr-m121`, `tr-m126`, `tr-m129`, `tr-m130`):** Drove Authentik's multi-flow SPA (`default-authentication-flow` → `default-provider-authorization-implicit-consent`) and fail-closed IdP policy denial verification (`authentik-policy` + strict `https://authentik.lab.test/application/o/` `302` redirect assertion with explicit session `CookieJar`), matched GitLab 19.7 timestamp-prefixed job traces in `MUTATION_SUMMARY` and `verify_authentik_removal`, converged `no-change` before `full-resume`, guarded Technitium `/api/settings/get` JSON status and null lists, and added bounded retries for transient nginx reloads, MR pipeline/mergeability `405`/`422`s, and `502/503/504`/DNS blips.

## Explicitly Deferred Scope (Unwaived)

- **Milestone 2 (`DEC-002`):** Physical single ARM64 Raspberry Pi hardware verification (`raspberry-pi: MISSING_TEST`, `physical_ready: false`) covering real Pi OS/kernel, storage I/O, thermal/memory soak, and physical CI workload.
- **Milestone 3:** Backup artifact coverage & commit-bound GitLab checkpoints (`F2`/`F3`), blank-laptop controller adoption (`F4`), maintenance hooks & observability integrations (`F5`/`F6`), wizard backup/paging UX & automatic Vault certificate sync (`F7`/`F8`), and native-protocol/bare-metal adapters (`SC-4`, `SC-6`).

No credential values, API tokens, raw API response bodies, or private Terraform state contents are recorded in this report.
