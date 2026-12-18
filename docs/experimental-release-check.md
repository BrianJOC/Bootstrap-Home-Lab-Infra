# Repeatable experimental release check

Run this no-backup GitLab web-service check only on the repository's disposable
ARM64 Ubuntu QEMU guest with synthetic credentials. **READY: YES** requires
all 14 experimental gates to pass. The separate `raspberry-pi` gate stays
`MISSING_TEST` and `physical_ready` stays false. QEMU cannot certify physical
hardware or disaster recovery.

## Run the checks

From the repository root, run these Hermit commands in order. Finish source
edits first, including changes under `docs/`. For fresh-install evidence,
let standup create the guest as described [below](#standup-and-retries).

```sh
bin/just release-source     # local prerequisites and tests
bin/just release-standup    # start mocks, create or resume the VM, sync and bootstrap
bin/just release-verify     # check the seed, SSO and GitLab lifecycle
bin/just release-status     # probe the guest and report overall readiness
```

Codex can use the [scoped helper](development-permissions.md#scoped-execution)
with each task name.

Read `logs/release-check/result.json`. Each action exits 0 if its own steps
passed (`command_passed`). Only `release-status` exits 0 based on overall
`ready`. It runs a read-only guest probe and uses saved results for other
gates. Missing evidence blocks readiness. There is no manual override.
A failed action or negative status exits 1. A runner error exits 2.
Inspect the first failing step in the local mode-0600 logs under
`logs/release-check/`. Redact before sharing and keep raw logs out of Git.

## Required gates

| Gate | Command | Pass condition |
| --- | --- | --- |
| `doctor` | source | Local source prerequisites are available. |
| `fixture-tests` | source | Runner, authorization, merge and identity regression tests pass. |
| `source` | source | Formatting, conflicts, Go tests/build/vet, Ansible syntax/lint and Terraform validation pass. |
| `generated` | source | Generated project and charts validate. Terraform completes fresh, unchanged and interrupted runs. |
| `gateway` | source | OAuth2 Proxy admits and denies the expected synthetic OIDC groups. |
| `guest` | standup, verify, status | ARM64 Ubuntu has backups and controller recovery disabled, k3s ready and the GitOps marker and helper installed. |
| `bootstrap` | standup | Full bootstrap succeeds on this guest. |
| `fresh-install` | standup | Bootstrap and the guest probe succeed on a fresh overlay created by standup from the base image. |
| `seed-source-binding` | verify | Seeded GitLab files match the synchronized source at the recorded main commit. |
| `gitlab-sso` | verify | The allowed user signs in via OmniAuth, creates a disposable project, commits and reads back a file. The denied user gets no session. Cleanup removes the project. |
| `vault-oidc` | verify | The allowed user gets a token via the default role and port 443 callback. Policies equal `["default"]`, `lookup-self` returns 200 and the verifier revokes the token. The denied user gets no code or token. |
| `merge-lifecycle` | verify | Current-SHA MR plan, merge, protected-main deploy, DNS/TLS/app and core-host checks, unchanged rerun, reviewed removal and final unchanged rerun succeed. |
| `authentik-login` | verify | For the deployed commit, the allowed user reaches the app (200), the denied user is blocked and test identities are removed. |
| `full-resume` | verify | After an observed interruption, a different pipeline reconciles the same commit with Terraform state and private values preserved. |

Both SSO gates require the installed Authentik to admit a temporary `adults`
member and explicitly deny a non-member. If the guest SSO command fails,
both gates fail and verification stops before the merge. On success the
runner checks the guest's `logs/release-check/sso-evidence.json` for schema 1,
`status` of `PASS`, `identities_cleaned: true` and the outcomes above.
The `source_fingerprint`, `fixture` (machine and boot IDs) and runner-generated
`attempt_id` must match this attempt. Mock logins and prior evidence cannot
satisfy these checks.

## Standup and retries

The integration doctor checks Docker, QEMU, the base image and the test SSH
key. It never replaces keys or rebuilds the image. Changed SSH host keys fail
closed. Follow the
[SSH trust contract](ssh-host-trust.md) before retrying. Standup starts mock
ACME/Cloudflare services and syncs declared source and the fixed test key.
It excludes real `.env`, controller and Terraform state, and user keys.

- **Fresh install.** With the VM stopped, preserve any existing
  `test/images/run-snapshot.qcow2` by archiving it outside the active path
  before standup. Otherwise standup resumes the snapshot. It never invokes
  `vm-down` or deletes the snapshot. Syncing files to an existing installation
  cannot establish a fresh install.
- **Source change.** The runner fingerprints declared paths, file modes and
  contents, including eligible untracked files. Changes during a command mark
  passes `STALE`. A different fingerprint on the next run clears saved passes
  and the checkpoint. Repeat the full sequence with a fresh overlay.
- **Guest replacement or reboot.** A changed machine or boot ID invalidates
  prior bootstrap, fresh-install and verification evidence and the checkpoint.
  Repeat standup on a fresh overlay, then verify and status.
- **Interrupted run with unchanged source and guest.** Retry the failed
  command. Standup checks completed stages. GitLab jobs may continue after
  timeout, so inspect saved job IDs. Verify repeats seed and SSO checks with
  a new SSO attempt ID and resumes the unfinished MR/pipeline checkpoint.
  After a successful lifecycle, verify starts a new one.

For a targeted diagnostic retry on the same guest, use the scoped helper.

```sh
/Users/brian/src/bootstrap-home-infra/bin/python /Users/brian/src/bootstrap-home-infra/scripts/dev-authorized.py guest 'cd /home/ansible/bootstrap-gitops-test && bash scripts/test-gitops-guest-bootstrap.sh --stage k3s'
```

Run the full `release-standup` afterward. A single stage cannot establish
bootstrap completion.
