# Install one Proxmox VE host from a MAAS allocation

Use this for a **blank x86-64 server** managed by an ARM64 or x86 controller.
The controller keeps running Ubuntu. The new server becomes a hypervisor.
The v1 profile supports one untagged management interface, a static IPv4
address, one ext4 target, US keyboard and UTC. Use an out-of-band console.
**Booting the prepared ISO automatically erases the selected disk.**

```mermaid
flowchart LR
  A[Blank server] -->|PXE| B[MAAS commissioning]
  B --> C{Choose one owner}
  C -->|Ubuntu| U[maas_instance in GitLab]
  C -->|Proxmox| P[MAAS Allocated]
  P -->|Reviewed profile and inventory| I[Private automated ISO]
  I -->|One-time virtual CD or USB| H[Proxmox on disk]
  T[Technitium] -->|Management A record| H
```

MAAS manages inventory, IP assignment and allocation. The Proxmox installer
owns the OS. Keep this server **Allocated** in MAAS. The external installer
does not send an Ubuntu deployment callback. Do not force a Deployed status,
release, recommission, or reuse this allocation while it hosts data.

## 1. Prepare the controller

- Set a stable Technitium IP. Confirm the private zone resolves directly over
  UDP and TCP. Keep one DHCP authority. [Network cutover](../network-cutover.md)
  describes the separate VLAN procedure. The bootstrap flag only prepares a range.
- Confirm the MAAS rack has an IP on the provisioning subnet, TFTP is running,
  proxy access is allowed, and the commissioning image has finished importing.
  Check clock synchronization. With external DHCP, direct the intended MAC to
  the MAAS rack and the correct boot filename for its firmware. The VM pilot
  used legacy BIOS and `pxelinux.0`. Verify UEFI separately on the target.
- Keep `maas_ssh_public_key` in the controller configuration for the **Ubuntu**
  path. The Proxmox builder takes a dedicated public key directly. Neither
  accepts a private key in YAML. Confirm the operator holds the matching private key.

## 2. Commission, reserve and allocate

Run MAAS commands on the controller using its existing administrator profile.
Find the MAC on the physical NIC or BMC. Check for an existing entry **before**
registering a machine. Example addresses and IDs below are placeholders.

```bash
mac=52:54:00:aa:19:02
sudo maas maas-admin machines read | jq --arg mac "$mac" \
  '.[] | select(any(.interface_set[]; .mac_address == $mac)) |
   {system_id,hostname,status_name,architecture}'
```

If it exists, reuse its verified ID and check its current state. If absent,
register the reviewed MAC, then commission the new record. The following
example assumes manual power. Turn the server on for PXE after requesting
commissioning. Leave hardware testing enabled for a physical machine.

```bash
# Only for a new, verified blank machine. Stop if the command fails.
id=$(sudo maas maas-admin machines create hostname=pve01 \
  architecture=amd64/generic mac_addresses="$mac" power_type=manual \
  commission=false | jq -er .system_id)
sudo maas maas-admin machine commission "$id" skip_bmc_config=1 |
  jq '{system_id,status_name}'
```

Wait for Ready. Check the inventory against the chassis, disk label and
intended network. Resolve any failed or missing hardware tests first.
Reserve exactly one **static IPv4** address on the boot NIC outside all dynamic pools.
Use the networking tab to review existing links before changing them.
Confirm the disk serial also appears as `ID_SERIAL_SHORT` in the installer
environment. Enclosures, RAID and NVMe can expose different identifiers.
Never broaden the filter to a wildcard to make an install proceed.

```bash
sudo maas maas-admin machine read "$id" | jq \
  '{system_id,hostname,status_name,commissioning_status_name,testing_status_name,
    mac:.boot_interface.mac_address,links:.boot_interface.links,
    disks:[.blockdevice_set[] | {name,model,serial,size}]}'
# Only once, after reviewing the Ready machine.
sudo maas maas-admin machines allocate system_id="$id" |
  jq '{system_id,status_name}'
```

## 3. Review the profile, network and DNS record

In the generated GitLab project, copy [the example](../../gitops/examples/proxmox-server.yaml)
to `infrastructure/proxmox/pve01.yaml`. Substitute the actual ID, serial,
address, DNS server, domain and contact. Keep exactly these nine fields in
one flat document. Use literal values without aliases, tags or duplicate keys.

```yaml
version: pve/1
system_id: abc123
fqdn: pve01.lab.example.com
mac: "52:54:00:aa:19:02"
disk_serial: EXAMPLE-001
address: 192.0.2.72/24
gateway: 192.0.2.1
technitium: 192.0.2.10
email: operator@example.com
```

Keep this file out of `infrastructure/nodes/`. That folder feeds the
Ubuntu Terraform path. The Proxmox profile is versioned input for the
explicit media build below. Merging the file alone cannot start an install.

Use the reviewed `platform/bootstrap-maas.tfvars.json` from that project
as the independent network reference. Compare the subnet containing the
reserved address to `lab_subnet`, the gateway to `lab_gateway` and the
Technitium IP to `dns_server`. Stop on disagreement. Never generate this
file from the profile or edit it just to pass the check.

For the zone `lab.example.com`, append this object to the existing `records`
array in `platform/bootstrap-dns.tfvars.json`. Keep all other records.
Review the GitLab plan and confirm the new A record resolves via Technitium.

```json
{"name":"pve01","type":"A","value":"192.0.2.72","ttl":300}
```

## 4. Build private media

Use a trusted Linux checkout with the locked Python environment
(`bin/just dev-setup`), xorriso, ssh-keygen, jq, OpenSSL and the verified
[Proxmox VE 9.3-1 ISO](https://download.proxmox.com/iso/).
Check the release signatures and fingerprints with the vendor instructions.
The builder pins the original digest and uses xorriso to preserve the volume
UUID and boot images, following the [upstream assistant’s ISO workflow](https://github.com/proxmox/pve-installer/blob/master/proxmox-auto-install-assistant/src/main.rs).
Allow about 4 GiB for input and output. Build outside CI. Do not upload the
ISO, machine JSON, keys or password hash to GitLab. Keep the working directory
outside every checkout and use a new absolute output path.

Start a fresh shell. Compare the Allocated system ID recorded in step 2
with `system_id` in the reviewed profile. Stop on any difference. Enter
that ID at the prompt below. The builder also compares the live snapshot
with the profile before creating media.

```bash
# Run from the repository root on the controller, in Bash.
set -euo pipefail
umask 077
work=$(mktemp -d)
project=/path/to/iac
profile="$project/infrastructure/proxmox/pve01.yaml"
network="$project/platform/bootstrap-maas.tfvars.json"
iso=/path/to/proxmox-ve_9.3-1.iso
pubkey="$HOME/.ssh/pve01.pub"
read -r -p 'Reviewed MAAS system ID from step 2: ' id
[[ "$id" =~ ^[a-zA-Z0-9][a-zA-Z0-9-]*$ ]] || exit 1
sudo maas maas-admin machine read "$id" > "$work/machine.json"
jq -e --arg id "$id" '.system_id == $id and .status_name == "Allocated"' "$work/machine.json" >/dev/null
# OpenSSL prompts without echo. Store the root password in your password manager.
openssl passwd -6 | .venv/bin/python scripts/build-proxmox.py \
  "$profile" "$work/machine.json" "$pubkey" "$iso" "$work/pve01-auto.iso" \
  --network "$network"
printf 'Private installer at %s\n' "$work/pve01-auto.iso"
```

The builder checks the Allocated ID, boot MAC, hostname, `amd64/generic`,
Passed commissioning, unique physical disk serial, static IP and CIDR,
gateway and Technitium. It requires one Ed25519 public key and a SHA-512
crypt hash on stdin. Take a fresh snapshot for every build. The builder
cannot tell how old a file is. It cannot prove the absence
of data on that disk, IP availability outside MAAS or the identity of the
machine that will boot the ISO. Keep the ISO private because it contains
a root password hash and an authorized public key. The optional `--lab-serial` flag is for the
disposable VM only. It emits the installed public host key on its trusted
serial console for the SSH check.

The builder removes the temporary answer files before linking the private
ISO to its final path. A failed build leaves any existing or concurrently
created output untouched. A successful link commits the build even if
removing the staging directory or printing status produces a warning.
If cleanup warns, keep the working directory private. Inspect the hidden
`.pve-` directories there for leftover answer files or installer images
and remove only confirmed leftovers from this build. Do not retry a
successful build just to clear a warning.

## 5. Boot once and verify

Immediately before booting, re-read `sudo maas maas-admin machine read "$id"`.
At the trusted console confirm the same chassis, Allocated ID, hostname,
boot MAC, network settings and exactly one blank target with the literal
`ID_SERIAL_SHORT`. Verify the other disks are excluded. Stop on any change.
Attach the ISO to that machine via BMC virtual media or a dedicated USB
device. Manually select it for **one boot only**. Watch the console until
the installer powers off. Eject the medium before powering on from disk.

If the build was interrupted, keep any partial workspace private and start
with fresh inputs and a new path. If boot or installation was interrupted,
keep the allocation, prevent another media boot, detach the ISO and inspect
the console, disk and MAAS state. Resume at disk verification if installation
completed. If uncertain, stop for operator review. Never replay the installer
automatically. Reverting Git cannot restore erased data.

A PXE-only server without remote media still needs a separate boot handoff.
Never replace the shared MAAS boot file with this installer.

Read the Ed25519 host fingerprint on the trusted local console using
`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`. Compare it during the
first SSH connection. Stop on any mismatch. Check these results after login.

```bash
hostname -f
pveversion
ip -br address show vmbr0
ip -4 route show default
cat /etc/resolv.conf
getent ahostsv4 pve01.lab.example.com
systemctl is-active pve-cluster pvedaemon pveproxy
pvesh get /nodes
pvesm status
test -c /dev/kvm
```

Verify the host and certificate before accessing
`https://pve01.lab.example.com:8006/`. Confirm the bridge, storage and
hardware virtualization before creating VMs. Retire the installer and
sensitive temporary inputs securely when the deployment is accepted.
A successful installation under software emulation cannot verify hardware
virtualization, Wake-on-LAN, BMC control, signed UEFI boot or physical disks.

## Ubuntu branch and recovery

Keep the Proxmox host Allocated and out of the Ubuntu path. For a separate
Ubuntu node, first review registration with `deploy: false`, manual power
and `distro_series: noble`. After commissioning, verify the unique Ready
machine, architecture and boot MAC. In a later review set `deploy: true`
and the exact string `system_id`. Check the saved allocation selector and
machine state match that ID before deployment. Never register and deploy
the same new target together. Existing PXE records need explicit ownership
review before any import into `maas-machines` state. Never import by hostname.
The GitOps runner refuses reversed deployment flags, deletion and replacement. Power operations stay separate.

A new controller selects AMD64 Noble alongside the existing commissioning
image. A GitOps deployment also requires the expected key registered to the
deploying MAAS user, a rack serving the lab subnet and a complete matching
image. Allow bootstrap image sync to finish before deploying. Existing
installations need a reviewed update of the generated project, its variables
and state. Inventory any existing keys and image selections first.
Adding a key to MAAS does not install it retroactively on a running OS.

### Before reusing a retired Proxmox host for Ubuntu

There is no automatic role change. Removing a profile or changing a deployment
flag cannot authorize reuse. Get administrator approval before changing a real
host. Keep it **Allocated** until the retirement review is complete.

1. **Freeze provisioning.** Follow the [existing controller checks](../../README.md#existing-maas-controllers)
   to preserve the protected states and record their versions. Compare the
   chassis, MAAS system ID, physical boot NIC ID and MAC, and OS disk serial
   and layout against inventory. Stop on any mismatch, uncertain ownership,
   storage role, extra disk, shared volume, active workload or retained data.
   Move workloads separately and verify a restore from backup before retiring
   a host that held data. Preserve a restorable disk copy, archive the profile,
   detach the installer and confirm shutdown.
2. **Review release and disk preparation separately.** Check the MAAS release
   policy for erasure before authorizing release. Any destructive preparation
   needs separate explicit approval for the single verified disk. A quick erase
   cannot prove sanitization. Require a completed MAAS release event and
   shutdown. If PXE stalls or release is interrupted, stop. Inspect the MAAS
   status, last event, console and disk. Do not repeat release or deploy.
3. **Inspect the disk before deployment.** Even a Ready machine can still have
   a Proxmox LVM thin pool. Check both ends of the disk for old signatures and
   inspect the partition and LVM layout read-only at a trusted console. Stop
   on conflicting metadata such as `pve/data` or any uncertainty. Refer disk
   preparation to the administrator. Never rely on Ubuntu to clear the layout.
4. **Recommission the same record** after verified preparation. Recheck Ready
   status, hardware tests, all identities above, subnet and sole DHCP authority.
   Keep the existing node key. If unmanaged, obtain separate approval for
   adoption by exact ID. Require a no-change `deploy: false` registration
   plan in the authoritative `maas-machines` state. Review Ubuntu deployment
   separately and recheck the saved selector against live inventory before
   apply. Verify the installed system, SSH fingerprint and DNS at the console,
   then confirm a no-change rerun.

If allocation or installation fails, including a curtin failure clearing
`/dev/pve/data`, **stop before retrying**. Preserve any allocation, current
state, MAAS events and installer logs privately. Compare live inventory and
disk contents with state. A tainted instance can cause a replacement plan.
Require a separately approved recovery plan. Never clear taint, switch to
empty state, import or force replacement to bypass the failure. Restoring
VMs and application data requires a separate, authorized recovery from backup.
