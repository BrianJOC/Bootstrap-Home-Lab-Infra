# MAAS provisioning with Technitium and a separate Proxmox installer

HND-2026-0004 · Tier 3 heavy · One-way · PR 7 · Proposed for architecture review

## Objective and limits

Keep Technitium in control of DNS through controller restarts and outages.
Install Ubuntu only on the reviewed MAAS machine. For Proxmox, produce
private media for one reviewed machine and disk. A wrong allocation can
erase another OS. A successful startup check cannot protect port 53 once
Technitium stops.

**Ready** means the commissioned machine is available for allocation.
**Allocated** reserves it in MAAS. A Proxmox host stays Allocated while the
external installer owns the OS. **Deployed** is the Ubuntu completion state.
The **boot MAC** belongs to the MAAS boot interface.

Keep changes within the approved handoff paths, at most eight files per
slice. Limit them to adoption, configuration, Stage 7, GitOps, the Technitium
and MAAS roles, MAAS Terraform roots, module and machine template, Proxmox
builder, examples, operator docs and associated checks. Only the Terraform
retry test is in scope in that adapter. Exclude changes to trust, recovery,
architecture checks, CI, permissions, base images and keys. No live systems,
real secrets, DHCP cutover, cluster creation or joins, workload deployment,
new remote power or boot mechanism, publication or merge.

## Architecture decision record

Go validates and orchestrates. Terraform owns declarative API objects and
keeps separate `bootstrap-maas` and `maas-machines` state. Ansible owns host
services, snap initialization and image import. Keep the existing serialized
GitOps job, freeze guard and saved-plan apply. A failed check stops the
affected operation with a redacted diagnostic and nonzero exit.

### Controller and network

Install a root-owned pre-start guard before the snap can start. For an
existing unprotected supervisor, stop it and block automatic starts during
the transition. Attach cgroup bind4 and bind6 BPF programs to the supervisor's
service cgroup on each start. Deny TCP and UDP 53 to all descendants and keep
other ports usable. Verify effective attachment for the running processes.
If unsupported, missing or ineffective, keep MAAS stopped, report the failed
check and leave Technitium available. Do not depend on a new systemd build.

**Prove the mechanism before integration.** On the disposable kernel without working
`SocketBindDeny`, show that TCP and UDP 53 binds succeed in an unguarded
isolated network namespace. Repeat under the service guard with the ports
free. Require permission denial on each enabled address family and a
successful unrelated bind. Confirm the snap's actual process tree is covered.
Test guard failure and reboot. A busy port, a configured directive and
startup ordering alone cannot exclude later BIND retries. Masking a binary
in the host mount namespace also leaves snap namespace coverage uncertain.

On bootstrap and day two, reconcile the installed override, loaded unit and
running supervisor. Recover an interruption after copying the override,
after daemon reload or before restart, even with an unchanged file on disk.
Restart only when needed. Check actual Technitium ownership on IPv4 and
enabled IPv6, TCP and UDP 53. Query `maas.<internal_domain>.` directly over
both transports for the single expected server A record. Check MAAS
`GET /MAAS/api/2.0/version/` for HTTP 200, rack service and TFTP separately.
After handoff, report drift or outage and use host reconciliation. Never
replay bootstrap initialization or credential creation to repair services.

Keep `maas_dhcp_enabled` boolean, default false. True validates the intended
interface, subnet, gateway and bounded IPv4 range and prepares only the
dynamic range. Neither value transfers DHCP authority. Keep the lab subnet
on Technitium alone with `allow_dns = false`, `rdns_mode = 0` and proxy access.

### Ubuntu registration and deployment

1. Render adoption YAML and matching review text for manual power,
   `deploy: false` and `distro_series: noble`. Review the PXE NIC before
   commissioning. Registration can change hardware state. Reject a duplicate
   hostname or MAC in the plan or inventory. An existing machine requires
   explicit ownership review. Never import by name.
2. A later review sets `deploy: true` and a nonempty string `system_id`
   for a known machine. Require a YAML boolean for `deploy` in each node
   file. Match each new instance to its existing
   machine by node key in the generated saved plan. Require one unchanged
   machine with a known nonempty system ID, hostname, architecture and
   `pxe_mac_address`. Reject unknown values, conflicting or repeated identities,
   and same-target register-and-deploy. Never infer consent from a filename.
3. For plan and again before apply, verify exactly one Ready inventory
   match on that ID, hostname, architecture and `boot_interface.mac_address`.
   Reject a match only in `interface_set`. Check the same local controller
   used by the provider. Preserve bounded loopback OAuth GETs under
   `/MAAS/api/2.0/` without proxies or redirects. Require HTTP 200 and complete,
   well-formed JSON from `machines/`, `rackcontrollers/`,
   `account/prefs/sshkeys/`, `boot-resources/` and `boot-resources/<id>/`.
   Require a lab-addressed rack running rackd and TFTP, the deploying account's
   exact Ed25519 key material, and a complete matching Ubuntu image set
   (Noble GA for the target architecture). A pending import blocks deployment.
4. Set `maas_instance.allocate_params.system_id` to the reviewed ID. Require
   equality across YAML, saved allocation selector, machine state and inventory.
   A hostname and architecture can select a different machine after preflight.
   Before integrating this path, observe the allocation request from
   `canonical/maas` 2.8.0 against a fixture. Change the target after validation
   and make a second machine eligible by name. Require refusal or allocation
   of the reviewed ID only, and no deploy call on another ID. If the provider
   cannot enforce this, block creation and reopen architecture review.
5. Keep `prevent_destroy` on machines and instances. Refuse release, removal,
   forget, replacement, retargeting and reversal of an installed node to false.
   A deployed no-op needs no new allocation or Ready transition. Verify the OS
   and identity via console and strict SSH before accepting installation.
   Stop on a host-key mismatch.

### Proxmox media

Pass the reviewed project's `bootstrap-maas` variables to the builder as
an independent network reference.

```text
.venv/bin/python scripts/build-proxmox.py PROFILE MACHINE PUBLIC_KEY ISO OUTPUT --network NETWORK_JSON [--lab-serial]
```

Keep the exact flat, single-document `pve/1` profile fields `version`,
`system_id`, `fqdn`, `mac`, `disk_serial`, `address`, `gateway`, `technitium`
and `email`. Reject duplicate keys. Compare a fresh MAAS JSON snapshot with
the exact Allocated ID, Passed commissioning, `amd64/generic`, hostname,
boot MAC, one matching static IPv4 link and CIDR, and one physical disk with
the literal serial. Match the network, gateway and resolver to `lab_subnet`,
`lab_gateway` and `dns_server` in the independent JSON. Reject missing data,
wrong addresses even within the subnet, and ambiguous selections before
building. A profile under `infrastructure/proxmox/` never enters the Ubuntu
node set. A merge cannot start the installer.

Require the pinned Proxmox VE 9.3-1 source digest, a validated Ed25519 public
key, SHA-512 crypt hash via stdin and a new absolute output path. Keep private
files owner-only. Publish no output ISO on failure and never overwrite a file.
Reserve `--lab-serial` for the disposable guest's public host key. Recheck
allocation, console identity, disk serial as `ID_SERIAL_SHORT`, and network
before the one operator-controlled boot. The snapshot alone cannot establish
which machine received the media. Eject after power-off, then boot from disk.

### Migration, reversal cost and recovery

Freeze provisioning and inventory the current generated project, state
lineage, machine IDs, allocations, selections, source IDs and account keys.
Keep protected copies. Rehearse the reviewed project update on copies first.

- Resolve missing `deploy` from reviewed state and inventory. Retain true for
  installed instances and false for registration only. Stop on disagreement.
  The [pinned provider](https://github.com/canonical/terraform-provider-maas/blob/v2.8.0/maas/resource_maas_instance.go#L41-L85)
  marks the allocation ID as `ForceNew`. Preserve the old
  unset selector only for an already-managed instance verified as a no-op.
  Reject creation without a selector and any migration that would replace it.
- Preserve commissioning selections. Verify the intended Ubuntu source ID
  before selecting Noble amd64. Carry an optional positive integer
  `maas_boot_source_id` through configuration, Stage 7 and generated variables.
  Use the default 1 only after verifying the intended source.
  Identify matching unmanaged selections for separate ownership review.
  Block conflicts, ambiguous sources and duplicate creation.
- Keep `maas_ssh_public_key` optional for bootstrap and required for deployment.
  Accept one comment-free Ed25519 public key. Preserve other account keys and
  destroy protection. Stop on proposed removal or replacement, including
  clearing a managed key. Key retirement needs separate access and recovery
  review. No implicit import, rotation, removal or retroactive OS key change.

Before any apply, discard a rejected plan and restore reviewed inputs.
After changes, retain state and inspect actual resources before replanning.
Verify a no-change plan before resuming automation. Keep MAAS stopped if DNS
protection cannot be maintained. Restore Technitium and verify the guard
before restarting. Never revert to an unsafe supervisor configuration.
On interrupted provisioning, preserve the allocation, detach media, inspect
the console, disk and MAAS state and resume from the last safe checkpoint.
An uncertain install requires operator review. Reverting code cannot recover
an erased disk. Restoration from backup requires separate authorization.

## Acceptance and decision traceability

Use synthetic credentials, mocks and disposable guests only. Preserve older
guest disks and allocations. Use separate fresh overlays, unique MACs and
serials, isolated bridge and TAP with forwarding blocked, one fixture DHCP
authority and no connection to the home LAN. Keep private redacted observations
by candidate SHA, including commands, exit status, before and after identities,
protected file modes and fingerprints. Distinguish mocks from guest results.
No VM evidence certifies Pi hardware, physical disks, UEFI, BMC or KVM.

| Decision | Required check |
| --- | --- |
| DEC-001 | On a controller with ineffective bind denial, exercise startup, interrupted override installation, loss and return of Technitium, supervisor restart and reboot. Verify no MAAS bind, the effective running guard, both A queries, API and TFTP. Repeat with zero unintended changes. |
| DEC-002 | Inspect generated plans for omitted, false and true DHCP configuration. Reject invalid ranges. Capture isolated lease traffic and verify only the designated fixture server offers. |
| DEC-003 | Exercise rendered adoption YAML through the pinned provider and generated plan. Reject missing ID, combined create, duplicate hostname, wrong boot NIC, changed target, absent key, unhealthy rack and incomplete image before deployment. Verify one intended Ubuntu install and unchanged rerun. Test removal and reversal on copied state. |
| DEC-004 | Run `bin/just test-proxmox` with positive and mismatched inputs. Install once on a two-disk guest. Compare the second disk's full digest before and after. With ISO detached verify disk boot, Allocated ID, bridge, gateway, Technitium, pinned SSH, trusted hostname TLS on 8006 and startup of a blank VM. |
| DEC-005 | Use copied state with legacy flags, matching and conflicting Noble selections, a nondefault source and managed keys. Require safe diagnostics, unchanged protected objects and a reviewed zero-change plan after migration. Rehearse rollback. |
| DEC-006 | Run `bin/just release-source`. For both paths record fresh success, unchanged repeat and interruption at a safe checkpoint followed by resume. Check existing guest data and protected files. Count destructive actions to exclude a second install. |
| DEC-007 | Diagnose `TestTerraformInitRetriesTransientFailureAndTimeout` under repetition and load. Preserve counts, bounded hang termination, exhaustion and no plan retries. Require garden audit, approved spec digest, G1–G5 receipts, fresh North Star, Principles and Skeptic verdicts over the full PR against main, expert gate, resolved blocks and challenges and green CI for the final SHA. Recheck every change. |
| DEC-008 | Record model identity, SHA, verdict and disposition for a separate tool-free Claude Code Opus 5.5 review of the scanned change and constraints. |
| DEC-009 | Inspect the full file list against main. Require `verify-gate diff-integrity` and `secret-guard`. Exclude factory state, private evidence, screenshots, HTML reports, logs, media, plans, state and credentials. |
