# feature-map.md — User & Operator-POV Verification Map

Maps every verifiable system capability to its operator-facing entrypoint, expected observable state, verification command, artifact output, and reset procedure. Keep entries decoupled from internal source paths so refactors do not break runtime verification.

## Verification Tiers

| Feature ID | Scope / Entrypoint | Driver Kind | Verification Command | Expected State / Evidence | Reset Step |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `source-gates` | Static quality, Go layering, Ansible production lint, Terraform validation | `cli-contract` | `bin/just lint-all` | Exit 0; zero conflict markers, zero formatting diffs, all unit & architecture tests pass (`> 0` assertions), `ansible-lint` production clean, all Terraform roots/modules valid | None (read-only) |
| `release-fixtures` | Release verdict fail-closed behavior, scoped auth wrapper, MR/pipeline & Authentik unit contracts | `cli-contract` | `bin/just test-release-check` | Exit 0; rejects missing/stale/wrong-SHA evidence and verifies pipeline recovery & Authentik contract assertions | None (read-only) |
| `generated-gitops-project` | Rendered GitLab management repo, Helm service charts, Terraform HTTP state fresh/rerun/interrupted lifecycle | `component-runtime` | `bin/just test-gitops-generated` | Exit 0; charts lint/template cleanly and Terraform state survives clean apply, no-change rerun, and interrupted resume | Automatic temp dir cleanup |
| `gateway-access-enforcement` | Shipped OAuth2 Proxy group allow/deny enforcement against synthetic OIDC provider | `container-runtime` | `bin/just test-gitops-access` | Exit 0; allowed group receives HTTP 200, denied group receives HTTP 403 | Container auto-removed after test |
| `disposable-guest-status` | Read-only probe of disposable ARM64 QEMU guest (k3s API, GitOps marker/helper, overall experimental readiness) | `ops-probe` | `bin/just release-status` | Updates `logs/release-check/result.json`; exits 0 **only** when all required experimental gates pass (`ready: true`), exits 1 otherwise | Read-only on guest |
| `disposable-bootstrap-standup` | End-to-end bootstrap on disposable ARM64 QEMU guest with mock ACME/Cloudflare | `vm-lifecycle` | `bin/just release-standup` | All bootstrap stages converge idempotently; SSH host trust verified fail-closed; Vault unsealed with synthetic recovery material; `logs/release-check/result.json` records passing `bootstrap` + `guest` gates | For clean-install proof, archive prior overlay if needed and boot a fresh overlay from the base image (never mutate real hosts) |
| `disposable-gitops-lifecycle` | Full post-handoff GitLab MR plan → protected-main reconcile → DNS/TLS/app health → Authentik allow/deny → no-change rerun → interrupted reconcile → reviewed removal | `vm-lifecycle` | `bin/just release-verify` | Current-SHA MR plan succeeds, protected-main applies cleanly, deployed service resolves with trusted TLS and enforces Authentik allow/deny (200/403), unchanged rerun is a no-op, interrupted reconcile converges, removal cleans up | Unfinished lifecycle resumes saved MR/pipeline checkpoint; new run starts after clean completion |

For `source-gates`, `bin/just test-maas-host` checks the loaded unit, DNS and
images. Run `bin/just test-proxmox` for the private installer builder and
`bin/just syntax-check-all` for the stage chain and separate Stage 7 image play.
Run `bin/go test -count=1 ./internal/stages ./internal/gitops` and
`bin/just tf-validate`. Require refusal on an unverified source, conflicting
selection, managed key replacement or lost identity. After GitLab handoff,
Stage 7 must report failed health checks and refuse bootstrap.

For `generated-gitops-project`, `bin/just test-maas-provider` requires 12
subtest passes and a package pass. Four checks cover DHCP plans and two
cover allocation. The six migration checks include all four top-level cases
(`bootstrap-maas`, `key-create`, `protected-pool`, `maas-machines`) and both
selection orders under `bootstrap-maas` (`focal-first`, `noble-first`).
A plain Go test run can omit provider exercises. Count only the generated-project
gate as provider evidence. Require unchanged copied state and no-op actions on the protected
bootstrap resources and installed machine and instance. Record the SHA, exits and
allocation counts privately. Automatic cleanup removes local fixtures. Follow the
[controller migration procedure](README.md#existing-maas-controllers) for full plan
review and rollback. These fixtures do not prove guest boot or hardware identity.

For interactive coverage of `disposable-bootstrap-standup`, build with `bin/just build`
and run `bin/python test/tui/verify.py --disposable`. Seven terminal checks verify
shell outcomes, stage events, protected files and SSH trust in temporary homes.
Follow the [manual install and recovery drill](test/tui/README.md) separately
to verify interruption, resume and unchanged rerun on a fresh overlay.

## Explicit Non-Claims

- **Physical hardware gate (deferred to Milestone 2):** QEMU ARM64 passes never certify physical Raspberry Pi kernel, cgroups, storage, or memory capacity. Physical validation requires explicit operator authorization against real hardware.
- **Day-2 disaster recovery & observability (deferred to Milestone 3):** Backups, controller recovery/adoption, scheduled upgrades, and observability alerting are tracked separately and excluded from the no-backup experimental release profile.
