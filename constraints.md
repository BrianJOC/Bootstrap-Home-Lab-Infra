# constraints.md — Repository Quality Bar

Non-negotiable architectural boundaries, infrastructure invariants, and CI hygiene rules for `bootstrap-home-infra`.

## 1. Domain Ownership Boundaries (`docs/resource-ownership.md`)

Every managed resource has exactly one lifecycle owner across bootstrap and day-2 operations:

- **Go (`cmd/`, `internal/`):** Orchestration, input validation, stage ordering, health/precondition checks, Terraform/Ansible invocation, and completion evidence. Must not reimplement long-lived declarative API resource CRUD when Terraform owns that resource class.
- **Ansible (`ansible/`):** Host packages, OS users/mounts, systemd, Docker, k3s installation/joins, PostgreSQL/service runtimes, protected local runtime secrets, and imperative host tasks (cert issuance, MAAS image import, backup/restore execution).
- **Terraform (`terraform/`):** Declarative API objects from the moment each service API is reachable (DNS zones/records, Vault mounts/policies/auth, Authentik groups/apps/OIDC, GitLab groups/projects/CI/branch rules, MAAS objects, Kubernetes/Helm releases). Must not provision host packages, systemd units, or DB migrations via `remote-exec`.

## 2. Go Package Layering (Enforced by `internal/arch_test.go`)

Imports inside `internal/` must stay strictly acyclic and forward-only:

| Layer | Packages | Allowed internal imports |
| :--- | :--- | :--- |
| **L0 Leaf** | `internal/config`, `internal/ssh`, `internal/adoption` | None |
| **L1 Core** | `internal/runcontext`, `internal/gitops`, `internal/recovery`, `internal/stage` | L0 only (`internal/stage` may also import `internal/runcontext`) |
| **L2 Adapters & UI** | `internal/ansible`, `internal/terraform`, `internal/logging`, `internal/tui` | L0–L1 only (never `internal/stages` or sibling L2 adapters) |
| **L3 Orchestration** | `internal/stages` | L0–L2 (`ansible`, `config`, `gitops`, `recovery`, `runcontext`, `ssh`, `stage`, `terraform`; never `tui` or `logging`) |
| **L4 Entrypoints** | `cmd/bootstrap`, `cmd/gitops` | Any `internal/` package; no `internal/` package may import `cmd/` |

## 3. Infrastructure, Security & Trust Invariants

- **Explicit human authority required** before mutating any real homelab host, UniFi network, TrueNAS, Cloudflare zone, GitLab, Vault, or publishing/pushing/merging (`docs/implementation-working-agreement.md`).
- **Fail-closed SSH host trust** (`docs/ssh-host-trust.md`): never disable host-key verification or silently replace host keys on mismatch.
- **Manual Vault unseal** is the v1 default; never commit `.env`, `vault-init.json`, private keys, controller recovery bundles, `*.tfstate*`, or `*.tfplan`.
- **Honest verification** (`docs/experimental-release-check.md`): never add manual pass flags, substitute mock OIDC for installed Authentik identity, or claim physical Raspberry Pi readiness from QEMU runs.

## 4. Toolchain, CI & Code Hygiene

- **Pinned toolchain:** Hermit (`bin/`) owns all CLI binaries; `bin/uv` syncs pinned Python dev tools from hashed `requirements-dev.lock` into `.venv`. Never use global Python, global `uv`, or Homebrew for repository setup.
- **Root context discipline:** Keep `AGENTS.md` strictly `< 80` lines (repo map, authority boundaries, exact commands only).
- **CI integrity:** Pin all GitHub Actions in `.github/workflows/` to 40-character commit SHAs.
- **Zero silent suppressions:** Never add blanket `nolint`, `noqa`, `nosemgrep`, or test skips to turn CI green, and never allow zero-test exit-0 runs to count as verification.
