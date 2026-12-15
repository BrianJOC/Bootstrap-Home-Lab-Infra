---
id: SPEC-HND-2026-0001
type: spec
status: active
depends_on:
  - ASSUMP-001
code_refs:
  - scripts/release-check.py
  - scripts/test-gitops-guest-bootstrap.sh
  - scripts/test-release-check.py
  - Justfile
---
# Specification — HND-2026-0001 (Milestone 1: Experimental QEMU Release Convergence)

- **Handoff ID:** `HND-2026-0001`
- **Effort Tier:** `tier-2-standard`
- **Door Type:** `two-way`
- **Assumption Dependencies:** [ASSUMP-001](../assumptions/ASSUMP-001.md)

## 1. Objective & Non-Goals

- **Requested Outcome:** Bring the disposable ARM64 QEMU experimental web-service release to `READY: YES` (`logs/release-check/result.json` with `"ready": true`) from a clean fresh guest overlay, with deterministic guest toolchain setup and sanitized completion evidence.
- **Non-Goals:**
  - Mutating any real homelab host, UniFi router, TrueNAS system, Cloudflare zone, GitLab instance, or Vault instance.
  - Certifying physical Raspberry Pi hardware (`physical_ready` must remain `false` with `raspberry-pi: MISSING_TEST` until Milestone 2).
  - Enabling backups, controller recovery/adoption, scheduled upgrades, or observability/paging (deferred to Milestone 3).
  - Replacing QEMU + HVF with Lume or rebuilding `test/images/base-aarch64.qcow2` via Packer for routine tool updates.
  - Deleting `test/images/preserved-recovered-20261019T185126Z.qcow2` before fresh-install proof passes.

## 2. Interfaces & Invariants

### 2.1 Guest Toolchain Cache & Retry Contract (`DEC-003`)

- **Cache Key & Layout (host, gitignored):**
  - Directory: `logs/release-check/guest-toolchain-cache/` (mode `0700`).
  - Fingerprint: SHA-256 over the exact guest setup inputs already hashed by `scripts/test-gitops-guest-bootstrap.sh`: `requirements-dev.in`, `requirements-dev.lock`, `ansible/requirements.yml`, `bin/hermit.hcl`, `bin/.*.pkg`, and `Justfile`.
  - Artifact pair: `<guest_arch>-<setup_fingerprint>.tar.gz` (mode `0600`) + `<guest_arch>-<setup_fingerprint>.tar.gz.sha256` (atomic rename via `.tmp`).
- **Allowlisted Cached Paths (zero secrets/state):**
  - Strictly limited to: guest Hermit cache (`~/.cache/hermit`), guest `uv` cache (`~/.cache/uv`), and pinned collections (`<GUEST_ROOT>/ansible/collections`).
  - Must **never** archive `.env`, `test/keys/`, `vault-init.json`, Terraform state, `.venv` symlinks containing host-incompatible paths, or runtime logs.
- **Standup Cache Flow (`scripts/release-check.py`):**
  1. Compute `setup_fingerprint` on host and query guest architecture (`uname -m`) during `standup()`.
  2. **Cache hit:** Verify `.tar.gz` matches `.sha256` sidecar on host before transfer. Stream via SSH into guest using Python `tarfile.extractall(..., filter='data')` into strictly bounded targets (`~/.cache/hermit`, `~/.cache/uv`, `<GUEST_ROOT>/ansible/collections`).
  3. **Cache corrupt / hash mismatch:** Fail closed on the cache artifact (remove/ignore corrupt cache, log a fixed diagnostic category without exposing secrets, and fall back to upstream bounded-retry `dev-setup`).
  4. **Cache miss:** Allow guest `dev-setup` to download upstream with bounded retries. After `dev-setup` succeeds, export the allowlisted cache paths back from the guest into a temp file on the host, compute SHA-256, and atomically publish `<arch>-<fingerprint>.tar.gz` + `.sha256`.
- **Bounded Retry Contract (`scripts/test-gitops-guest-bootstrap.sh`):**
  - Wrap `bin/just dev-setup` in a bounded retry loop: max `4` attempts with backoff `5s`, `15s`, `30s` on transient download/EOF/TLS failure.
  - Never set `INSTALL_SCRIPT_SHA256=BYPASS`, never skip `requirements-dev.lock` hash verification, and never silently swallow exit codes after attempt 4.
  - When `~/.cache/uv` is pre-seeded, `uv pip sync` still validates every package hash against `requirements-dev.lock`.
- **Diagnostic Hinting (`scripts/release-check.py`):**
  - Extend `failure_hint()` to recognize `unexpected EOF` and `connection reset` as `"artifact download interrupted (TLS/EOF)"` without echoing provider payloads or secrets.

### 2.2 Baseline Evidence & Snapshot Preservation (`DEC-004`)

- Commit `reports/evidence/2026-10-19-fresh-release.md` verbatim as the sanitized pre-fix baseline evidence record.
- `test/images/preserved-recovered-20261019T185126Z.qcow2` is listed in `forbidden_paths` for all Milestone 1 slices and must remain present and unmodified until `fresh-install` passes.

### 2.3 Experimental Readiness Contract (`DEC-001`, `DEC-002`)

- **Required Passing Gates (`scripts/release-check.py`):**
  - Source/component: `doctor`, `fixture-tests`, `source`, `generated`, `gateway`.
  - Disposable ARM64 QEMU runtime: `guest`, `bootstrap`, `fresh-install`, `seed-source-binding`, `merge-lifecycle`, `authentik-login`, `full-resume`.
- **Mandatory Separation:**
  - `logs/release-check/result.json` must report `"ready": true` and `"physical_ready": false` with `checks["raspberry-pi"]["status"] == "MISSING_TEST"`.
  - Any localized defects discovered during fresh-guest bootstrap or GitLab lifecycle must be fixed in source with focused regression tests, never bypassed via manual pass flags or guest-only hotfixes.
- **Final Evidence:**
  - Preserve a sanitized completion evidence note under `reports/evidence/` recording commit SHA, source fingerprint, fixture identity, pipeline IDs/SHAs, timings, and remaining Milestone 2/3 scope.
  - Update `reports/repository-review-2026-07-26.html` in place without changing its navy/cream/teal/serif theme.

### 2.4 Failure Modes & Blast Radius

- **Failure Modes (fail-closed):**
  - Corrupt/tampered host cache `.sha256` mismatch → cache rejected, logged, fallback to upstream verified download.
  - Upstream download fails all 4 retry attempts → `dev-setup` exits non-zero, `bootstrap` gate records `FAIL` with fixed diagnostic category, `ready` stays `false`.
  - SSH host key mismatch → fails closed per `docs/ssh-host-trust.md`.
  - Source edited during a running release command → `release-check.py` marks passing gates `STALE` and exits `1`.
  - Any single experimental gate missing/stale/failed → `bin/just release-status` exits `1` and prints `READY: NO`.
- **Blast Radius:**
  - Allowed: `scripts/**`, `Justfile`, `internal/**`, `ansible/**`, `terraform/**`, `charts/**`, `gitops/**`, `docs/**`, `reports/**`, `.trellis/**` (max 8 files per slice).
  - Forbidden: `test/images/preserved-recovered-20261019T185126Z.qcow2`, `test/keys/test_id_ed25519`, `.env`, `vault-init.json`, `config.yaml`.

## 3. Decision Traceability Matrix

| Decision ID | Normalized Constraint | Verification Mechanism |
| :--- | :--- | :--- |
| `DEC-001` | Milestone 1 completes only when `scripts/release-check.py` reports experimental `ready=true` on a fresh ARM64 QEMU guest covering fresh-install bootstrap, seed-source binding, GitLab MR plan/protected-main reconcile, installed Authentik allow/deny (200/403), unchanged rerun, interrupted reconcile resume, and reviewed removal; physical hardware and backups/observability remain deferred and unwaived. | `bin/just release-source && bin/just release-standup && bin/just release-verify && bin/just release-status` (exit 0; `logs/release-check/result.json` has `ready: true`) |
| `DEC-002` | Preserve ARM64 / constrained Raspberry Pi compatibility, keep `raspberry-pi` separate from experimental readiness, and never claim physical readiness from QEMU. | `bin/just test-release-check` + assert `logs/release-check/result.json` has `physical_ready: false` and `checks["raspberry-pi"]["status"] == "MISSING_TEST"` |
| `DEC-003` | Guest `dev-setup` uses bounded download retries and a SHA-256-verified host-side cache served/synced to the disposable guest without Packer base-image rebuilds on routine tool updates, preserving all Hermit and lockfile hash checks. | Unit tests in `scripts/test-release-check.py` (cache hit, corrupt hash rejection, cache export allowlist, retry exhaustion) + fresh-guest `bin/just release-standup` |
| `DEC-004` | Keep `test/images/preserved-recovered-20261019T185126Z.qcow2` untouched until fresh-install passes, and commit `reports/evidence/2026-10-19-fresh-release.md` as sanitized baseline evidence. | `git log -n 1 -- reports/evidence/2026-10-19-fresh-release.md` and `test -f test/images/preserved-recovered-20261019T185126Z.qcow2` |

## 4. Architecture Decision Record (Guest Toolchain Cache Boundary)

- **Context:** Fresh ARM64 QEMU runs repeatedly failed in `bin/just dev-setup` when Hermit fetched CPython 3.12.3 ARM64 over TLS from GitHub (`unexpected EOF` / connection reset), while macOS hosts cache `darwin-arm64` binaries rather than `linux-arm64`.
- **Decision:** Keep the existing QEMU + HVF + Packer base image intact; add bounded retries in guest `dev-setup` plus a host-stored, SHA-256-verified, fingerprint-keyed guest cache (`logs/release-check/guest-toolchain-cache/<arch>-<fingerprint>.tar.gz`) populated from the first verified guest `dev-setup` and streamed into subsequent fresh guests via safe `tarfile` extraction.
- **Alternatives Rejected:**
  - *Pre-baking tools into `test/images/base.pkr.hcl`:* Forces a slow full Packer rebuild on every `requirements-dev.lock`, Ansible collection, or Hermit pin change.
  - *Retry loop only (no host cache):* Still hits GitHub on every fresh guest and fails whenever upstream TLS resets persist.
  - *Switching to Lume on macOS:* Uninstalled, macOS-only (breaks Linux/KVM parity), and requires rewriting working QEMU network/port-forwarding harnesses without fixing the upstream download flake.
- **Recovery / Rollback Path:** Pure `git revert` of the cache/retry commits and `rm -rf logs/release-check/guest-toolchain-cache/`; zero persistent host or base-image mutations.
