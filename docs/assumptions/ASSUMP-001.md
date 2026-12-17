---
id: ASSUMP-001
type: assumption
status: active
depends_on: []
code_refs:
  - scripts/release-check.py
  - scripts/test-gitops-guest-bootstrap.sh
  - Justfile
---
# ASSUMP-001 — Host-Cached Guest Toolchain Enables Deterministic Fresh-Guest Convergence

## Claim

Pre-seeding a fresh ARM64 Ubuntu QEMU guest with a SHA-256-verified host-side cache of Hermit packages (`~/.cache/hermit`), `uv` wheel cache (`~/.cache/uv`), and pinned Ansible collections (`ansible/collections`)—backed by bounded download retries on cache miss—eliminates transient GitHub TLS/EOF failures during `bin/just dev-setup`, and the subsequent full fresh-guest bootstrap plus GitLab/Authentik/interrupted-resume/removal lifecycle completes within the existing guest disk (60 GiB), memory (8 GiB), and runner timeout budgets (3h standup / 4h verify).

## Falsification Condition

This assumption is falsified if any of the following occur during Milestone 1 execution:
1. Hermit or `uv pip sync` still requires external GitHub downloads on a cache hit and fails with TLS/EOF errors.
2. Unpacking or verifying the host cache exceeds guest disk/memory limits or breaks Hermit/lockfile hash verification.
3. Full fresh-guest bootstrap or GitLab lifecycle exceeds the 60 GiB disk, 8 GiB RAM, or 3h/4h runner budgets on Apple Silicon QEMU + HVF despite toolchain caching.

## Verification Plan

Validate during Milestone 1 via:
- Unit tests in `scripts/test-release-check.py` (cache hit, corrupt hash rejection, cache miss + export).
- Two consecutive fresh-guest `bin/just release-standup` toolchain setup checks (cold cache population followed by warm cache hit) and full `bin/just release-standup && bin/just release-verify && bin/just release-status`.

## Validation Evidence

- **Toolchain cache unit tests (`tr-m103`):** `scripts/test-release-check.py` verifies cache hit restoration, corrupt SHA-256 rejection, cache miss export, and exclusion of forbidden secret/state filenames.
- **Live ARM64 QEMU cold + warm cache hits:** Fresh-guest standups populated the host-side `aarch64` toolchain cache (`~/.cache/hermit`, `~/.cache/uv`, `ansible/collections`) and subsequently restored it with SHA-256 verification in ~8s with zero GitHub TLS/EOF failures during `bin/just dev-setup`.
- **8 GiB RAM budget refinement (`tr-m124`):** Default GitLab Omnibus workers exhausted free memory on the 8 GiB no-swap guest; tuning `ansible/roles/gitlab_install/templates/gitlab.rb.j2` (`puma['worker_processes'] = 0`, `sidekiq['concurrency'] = 5`, disabling bundled Prometheus and KAS) freed ~1.6 GiB RAM (~1.8 GiB available, 0 OOM kills) and brought full fresh-guest standup to ~17–21 minutes and reconcile pipelines to ~2 minutes within the 60 GiB disk and 3h/4h budgets.
- **Milestone 1 release receipt:** Final fresh-guest `READY: YES` verification telemetry is recorded in `reports/evidence/2026-12-17-experimental-qemu-release.md`.
