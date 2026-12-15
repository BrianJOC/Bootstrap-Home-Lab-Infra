# AGENTS.md — Repository Working Agreement

Standing instructions for `bootstrap-home-infra`. Read with [constraints.md](constraints.md), [feature-map.md](feature-map.md), and [docs/implementation-working-agreement.md](docs/implementation-working-agreement.md).

## Repo Map

- `cmd/bootstrap/`, `cmd/gitops/`: CLI/TUI controller and GitOps reconciliation entrypoints.
- `internal/`: Layered Go packages (`config`, `ssh`, `adoption` → `runcontext`, `gitops`, `recovery`, `stage` → `ansible`, `terraform`, `logging`, `tui` → `stages`).
- `ansible/`: Host/runtime playbooks and roles (`production` ansible-lint clean).
- `terraform/`: Stage-aligned bootstrap roots and reusable API-object modules.
- `charts/`, `gitops/`: Seeded GitLab service Helm charts and manifests.
- `scripts/`, `test/`: Release runner, authorized helper, unit fixtures, and disposable QEMU/mock assets.
- `.trellis/`: Software Factory state (`garden.yaml`, `handoffs/`, `tickets/`, `verdicts/`, `postmortems/`, `observations/`).

## Authority Boundaries

**Autonomous (no re-approval needed):**
- Inspect/edit repo files, implement accepted behavior, fix defects, and add/update tests.
- Run non-destructive checks and manage repo-owned disposable VMs, containers, mocks, and caches.
- Update docs, `.trellis/` state, evidence, and `reports/repository-review-2026-07-26.html` (preserve its existing navy/cream/teal/serif theme; do not redesign).

**Explicit human authority required:**
- Mutating any real homelab host, UniFi, TrueNAS, Cloudflare, GitLab, Vault, or external system.
- Pushing, opening/merging PRs, publishing, or changing remote repo settings.
- Destructive recovery, credential rotation, data deletion, adoption, or changing accepted decisions.
- Using real secrets when mocks or synthetic credentials can test the behavior.

## Toolchain & Verification Commands

Use Hermit (`bin/`) for all CLIs and `bin/uv` + `requirements-dev.lock` into `.venv` for Python tools. Never use global Python/uv or Homebrew for setup. Use `/tmp` for Go/Ansible/Terraform caches when home writes are restricted.

For scoped disposable guest/log execution, prefer `docs/development-permissions.md`'s entry point over ad-hoc shell wrappers.

```sh
scripts/dev-doctor.sh source          # Verify local source prerequisites
bin/just lint-all                     # Conflict, gofmt, Go tests/build/vet, Ansible syntax/lint, Terraform validate
bin/just test-release-check           # Python release-runner, auth, merge & Authentik unit fixtures
bin/just release-source               # Full source + generated-project + gateway component suite
scripts/dev-doctor.sh integration     # Verify Docker/QEMU/Packer/image/key before VM tests
garden-init audit --target .          # Verify Software Factory garden readiness
```

Before claiming a workflow proven, run fresh-install, no-change rerun, and interrupted-resume cases and preserve redacted evidence without secrets.
