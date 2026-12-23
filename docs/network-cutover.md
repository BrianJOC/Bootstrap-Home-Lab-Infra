# DNS and DHCP Cutover

> Status: Accepted target state — 2026-07-26
> Router implementation guide: [UniFi network guide](unifi-network-guide.md)

## Decision

Bootstrap owns only the homelab-side preparation:

- Stage 1 installs and validates Technitium on a stable server IP.
- Bootstrap does not change the router, gateway, or DHCP settings for existing
  home networks.
- UniFi supplies DHCP to the Raspberry Pi and clients on the lab subnet
  during bootstrap. Technitium on the Pi provides DNS throughout.
- Stage 7 installs and configures MAAS, but MAAS DHCP is disabled by default.
- Enabling MAAS DHCP is a separate, explicit cutover for one dedicated lab VLAN.
- After bootstrap is stable, the operator may use the UniFi guide to advertise
  Technitium as the DNS resolver to each home network, one network at a time.

The intended final state is that clients on all selected home networks send DNS
queries to Technitium. The default bootstrap remains lab-only because changing
whole-home DNS during service installation creates an unnecessary outage domain.

## Target topology

```mermaid
flowchart LR
    C[Home clients] -->|DNS from UniFi DHCP| T[Technitium DNS]
    L[Lab clients and PXE nodes] -->|DNS| T
    U[UniFi gateway] -->|Routes networks and supplies DHCP<br/>except dedicated MAAS VLAN| C
    M[MAAS DHCP<br/>future manual cutover] -->|DHCP only on dedicated lab VLAN| L
    T -->|Private zone answers| S[Homelab services]
    T -->|Recursive or forwarded queries| X[Configured upstream resolvers]
```

UniFi remains the router and the DHCP authority for ordinary home networks.
MAAS may become the DHCP authority only for the dedicated provisioning VLAN.
There must never be two active DHCP authorities on that VLAN.

## Required network inputs

Review these fields in `config.yaml` before Stage 7.

| Field | Purpose |
|---|---|
| `bootstrap_server_ip` | Stable address used by Technitium and service records |
| `lab_vlan_id` | Dedicated lab VLAN tag (1–4094) or 0 for an untagged segment |
| `lab_vlan_interface` | For range preparation, the target interface addressed on the lab subnet |
| `lab_vlan_subnet` | Lab network CIDR |
| `lab_gateway` | UniFi gateway address on the lab network |
| `dhcp_range_low` / `dhcp_range_high` | Inclusive first and last dynamic addresses. Required only for range preparation |
| `maas_dhcp_enabled` | Boolean, defaults to `false`. Only `true` prepares a range |
| `maas_boot_source_id` | Positive integer for the Ubuntu source on this MAAS controller. Verify 1 before accepting the default |
| `maas_ssh_public_key` | Optional for bootstrap, required for Ubuntu deployment. One Ed25519 public key without a comment |

Keep Technitium reachable from the lab. Its stable address may be on a
separate network. Exclude it from dynamic pools. Preserve existing boot
selections and account keys. Stop on a conflicting source, unmanaged
selection or proposed key replacement or removal. Keep the private key
outside configuration and Git.

## Phase 1: Technitium for the homelab

Before making changes, Stage 1:

1. Confirms the server address is assigned to the expected interface.
2. Checks TCP and UDP port 53 and TCP port 5380 for conflicts.
3. Captures the current resolver configuration and upstream DNS addresses in the
   run manifest, without recording secrets.
4. Confirms that the selected upstream resolvers are reachable.

Stage 1 then installs Technitium, waits for API and DNS health, and has Terraform
create the private zone and bootstrap records. Only after direct queries to
Technitium resolve both a private service name and an external name may the
target server start using the local resolver.

Changing the target resolver is atomic. If the post-change query fails, bootstrap
restores the captured resolver configuration and leaves existing home networks
untouched. A Stage 1 retry must distinguish a healthy existing Technitium
instance from an unrelated process occupying a required port.

## Phase 2: Guard MAAS and prepare the lab

### Keep TCP and UDP 53 with Technitium

The MAAS subnet uses Technitium alone with `allow_dns = false`,
`rdns_mode = 0` and `allow_proxy = true`. The snap can still start BIND and
retry after a failure. Before starting the supervisor, the root-owned
pre-start guard attaches cgroup BPF bind restrictions to its service tree
and tests denial on port 53. This protects DNS during a Technitium outage.
A busy socket, a startup dependency or `SocketBindDeny` alone cannot prove
that protection. BIND can show BACKOFF or FATAL while the other services run.

On a fresh installation the role writes a persistent startup inhibitor before
snapd creates the supervisor unit. It refuses conflicting systemd conditions
or pre-start commands in existing drop-ins. If installation or verification
fails, leave the inhibitor in place. Review the reported drop-in and resolve
the conflict before retrying Stage 7. The role checks that systemd loaded both
mandatory pre-start commands in order before releasing the inhibitor.

For an installed supervisor, repair also adds a hard dependency on the
intentionally absent `maas-dns-repair-blocked.target` in `inhibit.conf`.
The role stops MAAS and verifies the loaded dependency and absent target
before replacing either helper. If stopping leaves the supervisor in
`failed` with `MainPID=0`, the role clears the failure for that unit alone
under the verified inhibitor. It then verifies the dependency and absent
target again and requires `inactive` with `MainPID=0` before proceeding.
A later drop-in can clear both
`ConditionPathExists=` and `ExecStartPre=`. The dependency still blocks
explicit starts and boot. If snap inventory or guard inspection fails while
the unit exists, the role stops MAAS and leaves the block in place. Only an
explicit repair request from the reviewed inspection helper permits guard
replacement. If the script could not run, check execution permissions on the
Ansible temporary directory before retrying.

On refusal, leave `inhibit.conf` in place and never create the missing
target. Review `snap list maas` and `systemctl cat snap.maas.supervisor.service`,
including later drop-ins. During blocked repair, expect `ActiveState=inactive`,
`MainPID=0`, the target in `Requires` and `LoadState=not-found` for the target.

```sh
systemctl show -p ActiveState,MainPID,Requires,DropInPaths,ExecStartPre snap.maas.supervisor.service
systemctl show -p LoadState maas-dns-repair-blocked.target
sudo ss -lntup 'sport = :53'
```

Resolve conflicting overrides with their owner and restore Technitium.
Rerun Stage 7 or, after handoff, day-two host reconciliation. Only let
reconciliation release the block once systemd requires guard attachment
followed by Technitium readiness. Repeat the run and check that the
supervisor invocation ID stays unchanged.

For an authorized check on the controller, substitute the configured server
address and domain. Expect `healthy` and exit zero.

```sh
sudo /usr/local/sbin/maas-dns-guard health 192.168.1.100 home.example.com 5240
```

Check each result independently when diagnosing a failure.

- Match the loaded unit, startup receipt and active supervisor invocation.
  Verify effective bind hooks for the running process tree.
- Confirm Technitium owns both TCP and UDP 53 on IPv4 and enabled IPv6.
  Query `maas.<internal_domain>.` directly at Technitium over UDP and TCP.
  Each response must have exactly one A record equal to `bootstrap_server_ip`.
- Require HTTP 200 from `GET /MAAS/api/2.0/version/` on loopback port 5240,
  a running rackd and its TFTP listener on UDP 69. Check lease and PXE
  traffic separately on an isolated fixture.

**Blocked or interrupted startup.** Freeze provisioning. If protection is
unsupported, stale or ineffective, keep the supervisor stopped. Restore
Technitium and check listeners and answers first. Repair kernel or cgroup
support as needed. Resume the host reconciliation so it compares the reviewed
files, loaded unit and running guard even if the override was already copied.
Leave the startup inhibitor in place for reconciliation to release after
loading the guard. Never bypass a failed check or restore an unprotected
unit. After GitLab handoff use day-two host reconciliation. Do not replay
bootstrap initialization or create new credentials. Repeat the independent
checks after recovery and reboot.

**After a Docker outage.** A separate Docker stop and start can leave the
MAAS supervisor down even after the Technitium container returns. Freeze
provisioning. Leave UniFi in charge of DHCP until manual cutover and keep
Technitium as the sole DNS service. Verify its listeners and direct A answers
over both transports first. Check `systemctl is-active snap.maas.supervisor.service`
and run the health command above. If MAAS is down after GitLab handoff,
run day-two host reconciliation to restore the guarded supervisor. Never
remove the inhibitor by hand or rerun bootstrap after handoff. Require
`healthy` with exit zero, then repeat reconciliation and confirm zero changes
and the same supervisor invocation ID before resuming provisioning.

### When MAAS already lists the Pi's subnet

During initialization the rack can discover the directly connected subnet.
Stage 7 checks the MAAS inventory before running Terraform, even with DHCP
off. A fresh plan that tries to create the same CIDR will fail. Leave UniFi
DHCP running. Never delete the discovered subnet to let bootstrap proceed.

1. On the controller, inspect `sudo maas maas-admin subnets read`,
   `sudo maas maas-admin fabrics read` and `sudo maas maas-admin rack-controllers read`.
   For one unambiguous match on fresh state, compare the IDs and tag in
   the Stage 7 refusal with the actual Pi interface, prefix, rack, subnet
   ID, fabric ID, VLAN resource ID and VLAN tag.
   An untagged interface has tag 0 even when its VLAN resource ID is 9.
2. Freeze provisioning and review ownership of the entire fabric and its
   other users. Stop on a shared fabric, ambiguous ownership, overlap or
   any mismatch. No automatic import or takeover is authorized. Keep
   protected copies of existing state. After GitLab handoff, use the
   GitLab state owner exclusively. Check the current names against the
   module's intended names `homelab-fabric` and `lab-subnet`. If another
   object already has either name, stop and preserve the prior state.
   Never select a different ID, rename or delete an object to free a name.
3. For a dedicated **untagged** network, the following is a rehearsal
   in an isolated copy of the bootstrap root with private local state.
   Use the pinned provider, the same reviewed inputs and the matching
   controller. Supply credentials privately. Set `fabric_id` and `subnet_id`
   to the independently reviewed IDs. Neither takes a VLAN ID or tag.
   From the repository root, set `root` to the absolute path of the
   initialized disposable copy of `terraform/environments/bootstrap/maas`.
   Check that it has no remote backend or shared state.

   ```sh
   bin/terraform -chdir="${root:?set the isolated root first}" import module.maas.maas_fabric.homelab "${fabric_id:?review fabric ID}" &&
     bin/terraform -chdir="$root" import module.maas.maas_subnet.lab "${subnet_id:?review subnet ID}" &&
     bin/terraform -chdir="$root" plan
   ```

   The untagged VLAN is read from the fabric. A tagged network also
   requires a reviewed binding for `module.maas.maas_vlan.lab[0]`.
   An in-place rename of the reviewed IDs to the agreed names can be an
   intentional metadata change. Review gateway, reservations and Technitium
   DNS settings separately. Stop on any unexpected modification, duplicate
   subnet, replacement, deletion, CIDR change, fabric or VLAN move, or
   change of DHCP authority. Never apply from the rehearsal copy.
4. Only after explicit approval may the state owner repeat the reviewed
   imports against the authoritative state. Before handoff that is
   `~/.local/share/bootstrap-home-infra/terraform-state/bootstrap-maas.tfstate`
   on the bootstrap workstation. Keep the state private. Do not copy a
   rehearsal state over it. Require the same IDs and plan as the rehearsal
   before resuming Stage 7. After the approved changes, require a fresh plan
   with no changes before proceeding with DHCP.

### Existing ranges and migration hold

Before resuming Stage 7 or approving a GitOps plan, inspect the private
`bootstrap-maas` state and read the controller's ranges with
`sudo maas maas-admin ipranges read`. Match each range ID, subnet ID, type,
endpoints and comment. Record other reservations and the current DHCP
authority. Keep the gateway at `module.maas.maas_subnet_ip_range.reserved`
with its existing ID. A previously imported subnet may still need that
reservation created. Stop if another owner already reserves the gateway.

**Stop on any inline range in `module.maas.maas_subnet.lab.ip_ranges`.**
Never mix inline and standalone ranges. The [pinned MAAS provider's subnet
update](https://github.com/canonical/terraform-provider-maas/blob/v2.8.0/maas/resource_maas_subnet.go#L234-L273)
can delete standalone reservations when the inline set changes, even when
the gateway reservation has a no-op plan. Stage 7 blocks populated inline
state before Terraform runs. Leave the current ranges and DHCP service in
place. Freeze applies, preserve private copies of the authoritative state
and inventory, and request a separate ownership and migration review.
Do not clear the inline block, edit state or import a second owner to
force a retry. Require a rehearsal on disposable copies that preserves
every range ID and a no-change repeat before approving any migration.

### Range preparation

On a new installation, omitted or false `maas_dhcp_enabled` leaves the
dynamic pool absent. With `true`, verify
the exact IPv4 network CIDR, gateway and lab interface. The host checks that
the interface has an address on that network and reaches the gateway over
that interface. Use strictly increasing endpoints inside the subnet. Exclude
the network, broadcast, gateway and Technitium addresses. Bootstrap rejects
a pool or gateway that overlaps any IPv4 address on the controller, including
secondary addresses and addresses on other interfaces.
Check all other reservations, static addresses, active leases and existing
pools manually. A client can keep using its lease after UniFi stops serving.

After handoff, review `platform/bootstrap-maas.tfvars.json` in GitOps. Older
projects must add `lab_vlan_interface` before requesting a range. Use a JSON
boolean for `maas_dhcp_enabled`. The plan and pre-apply checks compare the
actual saved range with these settings. With preparation enabled, the
controller needs a single usable address with the exact subnet prefix on
that live interface. The checks exclude all local IPv4 addresses from the
pool and ping the gateway through the selected interface. A changed address
or interface blocks apply. Resolve the cause and review a fresh plan.

On an existing network, the first opt-in should create only
`module.maas.maas_subnet_ip_range.pool[0]` once the gateway is reserved.
Review the saved plan. Both standalone resources have destruction protection.
Stage 7 checks retained range IDs and settings against MAAS before planning.
Keep the flag true and the same bounds, subnet and gateway on reruns.
Disabling, resizing or moving an existing pool is blocked and requires a
separate review. Neither flag value changes DHCP authority. The interactive
prompt approves range preparation only.

**Rollback after a rejected plan or interruption.** Discard the rejected
plan and restore the last reviewed inputs. If apply started, freeze changes
and compare actual ranges, active leases, reservations, DHCP authority and
saved state with the pre-apply record. If a range was created, keep its
matching inputs. A source revert or flag change cannot undo the allocation.
Stop on a missing, changed or untracked range. Require an explicitly approved
manual recovery and a no-change plan before resuming. There is no automatic
router rollback or DHCP offer probe.

### Manual DHCP handoff from UniFi to MAAS

Rehearse on an isolated network first. Use a separately authorized window
and keep console access to the Pi. Neither bootstrap nor GitOps switches
the DHCP servers.

1. Record UniFi's lab subnet settings, leases, reservations, gateway and
   pool. Keep UniFi DHCP running. **Before disabling it**, configure a
   persistent static address on the Pi outside both pools, matching the
   reviewed server address. A UniFi reservation depends on UniFi DHCP.
   Verify the Pi keeps its address and route after reboot without a DHCP
   lease. Check rack, TFTP and Technitium health.
2. Prepare and review the MAAS range. Exclude all unexpired UniFi leases,
   reservations, fixed addresses and the gateway. Wait for conflicting
   leases to expire or choose a disjoint pool. Verify clients will receive
   the UniFi gateway and only Technitium for DNS.
3. Disable UniFi DHCP **only on the dedicated lab subnet**. Leave routing
   and all other subnets alone. Confirm a test client receives no offers.
   Stop if another server responds.
4. Only then enable DHCP manually in MAAS for that VLAN on the Pi's rack
   controller. Confirm a single offer from the Pi, a successful renewal,
   the expected gateway, PXE boot and private and public name resolution
   through Technitium alone.

**Rollback.** Stop MAAS DHCP on that VLAN first and confirm its offers
have ceased. Account for any outstanding MAAS leases before restoring
UniFi's pool. Restore UniFi DHCP on that subnet with Technitium as the
sole DNS server. Confirm one UniFi offer, renewal, routing and DNS.
Keep the Pi's static address. Never run both servers together. A source
revert cannot restore network state.

## Phase 3: Whole-home DNS through UniFi

Whole-home DNS is a post-bootstrap operation, not a bootstrap success condition.
The operator follows [the UniFi guide](unifi-network-guide.md) and changes one
network at a time. Each network must pass these checks before continuing:

1. a renewed client lease advertises only the intended internal resolver set;
2. private homelab names resolve to private addresses;
3. ordinary internet names resolve;
4. DNS works after a Technitium restart; and
5. restoring the prior UniFi DNS setting returns the client to its former state.

Do not advertise a public resolver as a client-side “secondary” alongside a
single Technitium instance. Clients do not consistently treat the first address
as primary; they may bypass Technitium, causing intermittent private-name
failures and DNS-policy leakage. The v1 single Technitium server is therefore an
accepted DNS availability risk. The resilience upgrade is a second internal
resolver with the same private zones, after which UniFi can advertise both
internal addresses.

## Ownership and GitOps handoff

- Ansible owns the Technitium and MAAS software, host networking files, services,
  and health checks.
- Terraform owns Technitium zones/records and MAAS fabrics, VLANs, subnets, and
  ranges from their first creation.
- Go owns validation, the saved plan, approval, sequencing, and rollback evidence.
- UniFi settings are operator-owned in v1 and are documented rather than changed
  by the bootstrap tool.

After the GitLab handoff, zone, record, and MAAS network-object changes flow
through GitOps. UniFi network DNS and DHCP changes continue to follow the
operator guide until a separately reviewed UniFi provider/API integration is
introduced.

## Required evidence

Implementation is not complete until tests demonstrate:

- port-conflict detection for TCP and UDP DNS;
- target resolver rollback after a forced Technitium failure;
- no transfer of DHCP authority for any flag value and exactly one intended
  dynamic range when requested;
- on an isolated network, offers only from the designated fixture server;
- a second run that produces no unintended network changes; and
- a documented UniFi network-by-network rollout and rollback drill.
