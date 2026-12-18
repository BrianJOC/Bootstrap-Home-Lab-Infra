# Bootstrap terminal setup and progress

HND-2026-0003 · Tier 2 standard · Reversible · Proposed for operator review

## Operator experience

Use one editable overview throughout setup. On a fresh run, focus the first missing
answer and guide the operator through incomplete sections. On a return visit,
open the review with saved values and the actual source file. Make any section
one shortcut away. A completed field should earn its place on screen by helping
someone verify the destination, spot a change or make a decision.

The current wizard repeats a derived address, changes its field count, can
carry confirmation across password fields and clips critical prompts even at
120 columns. The new layout must prevent those failures.

```text
  BOOTSTRAP     Setup                                 Connection check
  ─────────────────────────────────────────────────────────────────────
  1  Connection     Ready    │  Server           192.168.1.100
  2  Network        Ready    │  SSH user         ubuntu       [Edit]
  3  Access         Needed   │  Key              ~/.ssh/id_ed25519
  4  Review                  │  Host identity    Verify on connection
                             │
                             │  ▸ Advanced
  ─────────────────────────────────────────────────────────────────────
  1–4  Jump     Enter  Edit     Tab  Next field     R  Review     Esc  Back
```

Illustrative sample. Show the actual requested scope in the header. Use one
column with a compact section selector when the side panel would crowd the form.
Keep the current field, its error and the action row visible on resize.

### Setup and review

1. **Connection.** Require a destination. Reuse the saved username and key,
   otherwise suggest `ubuntu` and the detected key. Show the chosen filename
   once and allow correction. If no usable key exists, ask for a path. For an
   IPv4 address with or without a port, derive the server IP without a second
   question. For a hostname, offer an editable resolved IP or ask if unresolved.
   Discard stale suggestions when the target changes.
2. **Network and identity.** Keep subnet and gateway together. Suggest the
   existing calculated gateway, recompute suggestions when the subnet changes
   and retain explicit overrides subject to validation. Group domain, email
   and zone ID. Offer the zone lookup described below once a token is available.
   A missing zone can be filled manually or revisited after Access.
3. **Access and recovery.** Show status only for the DNS token, recovery
   password and admin password. Accept manually supplied values or retain saved
   ones. Never offer password generation. Keep password inputs masked. Keep
   confirmation local to the active edit. Escape cancels that edit and clears
   its temporary values before moving anywhere else. A mismatch restarts only
   that entry. Preserve an untouched saved credential. Suggest the expanded,
   absolute controller recovery path outside the checkout. Reject invalid paths
   inline and clear stale errors on edit.
4. **Review.** Show the target, effective settings, changes, file destinations,
   credential status, planned work and any approvals still required. Keep
   Advanced collapsed until deliberately opened. It includes optional expected
   fingerprint and existing override fields. Surface an invalid hidden value
   with a link to that section. Show consequential overrides in the summary.
   Preserve every unedited value including settings outside the form.

Navigation shortcuts operate outside text entry. Enter on a field edits or
commits that field. It never starts execution. The review offers Edit, Cancel
and an explicitly labeled action for the selected scope. An unchanged saved run
can start directly from review without rewriting either file. Before confirmation,
do not persist the draft, pin a host or start a stage. Validate again on submit.
Report partial file writes accurately if a later operation fails.

### Run scope and decisions

- Keep existing flags, config and environment formats and headless behavior.
  Show `--stage config-collection` as a connection check. A named stage includes
  its existing configuration preflight. A full run shows the registered stages
  in runner order. From an unrestricted invocation offer a check-only path
  using the existing config stage. An explicit CLI scope cannot be widened.
  State that a check may save local configuration and pin a key, and installs
  no services.
- Show a dedicated SSH decision with target, resolved address, algorithm,
  full SHA-256 fingerprint and a clear **Trust and remember? [y/N]** action.
  Let the operator compare independently. Keep the existing trust policy,
  including any configured fingerprint check, strict matching on subsequent
  connections and typed-target recovery for changed keys. Never pipe `yes`,
  accept by timeout or approve through an obscured prompt. If the terminal
  cannot show the decision, block acceptance and leave cancel available.
- Give approvals their own space. For Terraform, identify the component
  and protected saved plan. Offer a safe way to inspect it locally. Show
  change counts only from reliable plan data, otherwise state that the
  summary is unavailable. Keep raw sensitive plan content out of the display
  and logs. Decline must prevent apply. Preserve the exact saved-plan binding
  and every existing approval.
- Show the active task, elapsed time, recent event and scoped stage list.
  Distinguish already complete, running, completed and failed. Keep detailed
  logs behind a toggle. Use text labels alongside color. Wrap long lines
  and support scrolling while keeping decisions and controls visible.
- After exit, retain a short redacted result with scope, target, outcome,
  log path and a useful next step on failure. Distinguish cancellation and
  interruption from success. Keep the existing CLI exit contract, including
  pre-submit cancellation. Never report a full installation after a check.
  Pending prompts must unblock on exit without approving anything.

## Design decision · Optional Cloudflare zone suggestion

The configuration needs a zone ID. An internal domain may be a subdomain,
and an existing token may lack permission to list zones. A manual field alone
requires a dashboard visit. Automatic background queries would transmit input
while the user is editing and could select an unintended zone.

Use a deliberate **Find zone** action. The CLI supplies a bounded, cancellable
read-only lookup to the TUI using the existing token and configured API base.
Use the [Cloudflare List Zones API](https://developers.cloudflare.com/api/zones/methods/list/)
with `GET /client/v4/zones?name=<encoded-name>` and bearer authentication.
Query the displayed name. Accept a corrected zone name for a parent domain.
Suggest only a unique exact match from a successful complete response.
Show the name and ID for review. Never overwrite a saved or manually edited ID
silently. Ignore stale replies after an edit or cancellation.

Allow only the trusted Cloudflare HTTPS endpoint in production. Use an injected
local mock with synthetic credentials for tests. Never follow a redirect with
the token or fall back from a mock to production. On missing permission,
no match, ambiguity, malformed data, timeout, rate limit or server error,
keep manual entry available with a brief safe explanation. Do not log headers,
raw responses or tokens. No new scopes, dependencies, persistent cache or
zone mutations. The lookup can be removed without migrating any saved data.

## Boundaries and recovery

Keep UI state in `internal/tui`, existing derivation in `internal/config`
and composition in `cmd/bootstrap`. Only extend presentation of existing
events in the stage and Terraform adapters where necessary. Preserve layering,
trust decisions, credentials, storage policy and infrastructure ownership.
No new agent driver or automation protocol, infrastructure changes, live
credentials, physical Pi testing or publishing. Reassess scope before changing
a security boundary. Limit each implementation slice to eight files.

Revert the UI change to return to the existing wizard. Verify existing and
newly saved configurations remain readable, including advanced settings,
secrets and host pins. A code revert does not undo work already performed.
After an interruption, retain existing state and resume through normal checks
and approvals. Never clear pins or rerun an apply to make the UI appear clean.

## Acceptance and decision traceability

| Decision | Required evidence |
| --- | --- |
| DEC-001 | First-use, saved, custom file and `--wizard` tests show one overview. Direct jumps and guided focus work without duplicate IP prompts or counters. |
| DEC-002 | Exercise manual entry, mismatch, Escape at each confirmation, retry and reuse. Assert no generator, cross-field submission or secret in snapshots, output and logs. |
| DEC-003 | Advanced starts collapsed on first use and reload. Only explicit expansion reveals it. Saved overrides survive unrelated changes. |
| DEC-004 | Cover IP with port, hostname, missing keys, gateway override, invalid path and mocked zone success, error, redirect, timeout, ambiguity and stale responses. No production network. |
| DEC-005 | Render complete trust decisions at 80×24, 104×28 and 120×32. Shrink mid-question. Exercise accept, decline, prior pin, mismatch and changed-key recovery on disposable hosts. |
| DEC-006 | Drive a terminal through review, cancel, check, targeted stage, full progress, decline, failure and exit. Verify side effects, statuses, readable boundaries, log toggle and final shell output. |
| DEC-007 | Run the disposable workflow below and distinguish live observations from controlled event replays. |
| DEC-008 | Inspect the proposed diff for generated evidence, private HTML, PNGs, recordings, local factory state and sensitive data. Exclude them all. |
| DEC-009 (deferred) | Preserve existing headless flags and behavior. Agent control is future work. |

Run focused Go tests for the affected packages, `bin/just lint-all` and
`bin/just test-release-check`. Drive the real CLI from a pseudo-terminal on a
fresh disposable ARM64 QEMU overlay with synthetic credentials and service
mocks. Exercise setup, first trust and connection check, then the full run,
unchanged rerun and interruption at a safe checkpoint followed by resume.
Verify files and stage results independently of screen text. Keep redacted
evidence in ignored temporary storage. Record any unproven case explicitly.
No hardware readiness claim follows from VM tests.
