"""Build single-machine installation media from a reviewed MAAS allocation.

Run with the locked development venv. The installer erases the selected disk.
The builder does not allocate, power on, change DHCP, or write to block devices.
"""
import argparse
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import tomllib

import yaml

# https://download.proxmox.com/iso/
IMAGE = "proxmox-ve_9.3-1.iso"
SHA256 = "cc4fc97b9ac3a5712ad5b665195753571923a18e11f5c2ebb113fdc29a50bd36"
FIELDS = {"version", "system_id", "fqdn", "mac", "disk_serial", "address",
          "gateway", "technitium", "email"}


class ReviewError(ValueError):
    """A fixed diagnostic safe to show without exposing input data."""


def require(ok, message):
    if not ok:
        raise ReviewError(message)


def profile(path):
    # A flat string map keeps implicit YAML types and duplicate keys out.
    text = path.read_text()
    require(not any(isinstance(token, (yaml.AliasToken, yaml.AnchorToken, yaml.TagToken))
                    for token in yaml.scan(text)), "expected literal profile fields")
    doc = yaml.compose(text, Loader=yaml.BaseLoader)
    require(isinstance(doc, yaml.MappingNode), "expected a flat profile")
    result = {}
    for k, v in doc.value:
        require(isinstance(k, yaml.ScalarNode) and isinstance(v, yaml.ScalarNode)
                and k.value not in result, "duplicate or non-scalar profile field")
        result[k.value] = v.value
    require(set(result) == FIELDS and result["version"] == "pve/1",
            "expected pve/1 profile with exactly " + ", ".join(sorted(FIELDS)))
    require(all(result.values()), "empty profile field")
    return result


def read_object(path):
    def unique(pairs):
        result = dict(pairs)
        require(len(result) == len(pairs), "duplicate JSON field")
        return result

    result = json.loads(path.read_text(), object_pairs_hook=unique)
    require(isinstance(result, dict), "expected a JSON object")
    return result


def check_disks(devices, target):
    require(isinstance(devices, list), "expected a block device list")
    physical = set()
    for device in devices:
        require(isinstance(device, dict) and device.get("type") in ("physical", "virtual"),
                "missing or unknown block device type")
        serial = device.get("serial")
        if device["type"] == "virtual":
            require(serial is None or (isinstance(serial, str) and serial.strip() != target),
                    "invalid or conflicting virtual device serial")
            continue
        require(isinstance(serial, str) and serial and serial == serial.strip(),
                "missing or malformed physical disk serial")
        require(serial not in physical, "duplicate physical disk serial")
        physical.add(serial)
    require(re.fullmatch(r"[A-Za-z0-9_.:-]+", target) and target in physical,
            "expected one physical disk with the exact reviewed serial")


def interface_mac(nic, system_id):
    require(isinstance(nic, dict) and type(nic.get("id")) is int and 0 < nic["id"] <= sys.maxsize
            and nic.get("type") in ("physical", "vlan", "bond", "bridge")
            and nic.get("system_id", system_id) == system_id, "invalid MAAS interface identity")
    mac = nic.get("mac_address")
    require(isinstance(mac, str) and re.fullmatch(
        r"(?:[0-9a-f]{2}:){5}[0-9a-f]{2}|"
        r"(?:[0-9a-f]{2}-){5}[0-9a-f]{2}|"
        r"(?:[0-9a-f]{4}\.){2}[0-9a-f]{4}", mac, re.I), "invalid MAAS interface MAC")
    return re.sub(r"[:.-]", "", mac).lower()


def check_links(links, reviewed):
    require(isinstance(links, list), "expected a MAAS boot interface link list")
    ipv4 = []
    for link in links:
        require(isinstance(link, dict) and link.get("mode") in ("static", "auto", "dhcp"),
                "invalid MAAS boot interface link")
        subnet = link.get("subnet")
        require(isinstance(subnet, dict) and isinstance(subnet.get("cidr"), str)
                and "/" in subnet["cidr"], "expected a MAAS link subnet and prefix")
        address = link.get("ip_address")
        require(isinstance(address, str) or (address is None and link["mode"] != "static"),
                "invalid MAAS link address")
        try:
            network = ipaddress.ip_network(subnet["cidr"])
            ip = ipaddress.ip_address(address) if address is not None else None
        except ValueError:
            raise ReviewError("invalid MAAS link address or subnet") from None
        require(ip is None or ip in network, "MAAS link outside its subnet")
        if network.version == 4:
            ipv4.append((link["mode"], address, subnet["cidr"]))
    require(ipv4 == [("static", str(reviewed.ip), str(reviewed.network))],
            "expected one static IPv4 address and matching subnet on the MAAS boot NIC")


def check_boot_interface(machine, target, reviewed):
    boot = machine.get("boot_interface")
    mac = interface_mac(boot, machine["system_id"])
    require(boot["type"] == "physical" and re.fullmatch(r"([0-9a-f]{2}:){5}[0-9a-f]{2}", target)
            and mac == target.replace(":", ""), "physical PXE MAC mismatch")
    interfaces = machine.get("interface_set")
    require(isinstance(interfaces, list), "expected a MAAS interface list")
    seen = set()
    owners = []
    for nic in interfaces:
        address = interface_mac(nic, machine["system_id"])
        require(nic["id"] not in seen, "duplicate MAAS interface ID")
        seen.add(nic["id"])
        if nic["type"] == "physical" and address == mac:
            owners.append(nic)
    require(len(owners) == 1 and owners[0]["id"] == boot["id"],
            "expected one matching physical MAAS boot interface")
    check_links(boot.get("links"), reviewed)
    # MAAS can abbreviate the inventory row. A supplied second view must agree.
    if "links" in owners[0]:
        check_links(owners[0]["links"], reviewed)


def check(p, machine, network):
    require(re.fullmatch(r"[a-zA-Z0-9-]+", p["system_id"])
            and machine["system_id"] == p["system_id"] and machine["status_name"] == "Allocated"
            and machine["architecture"] == "amd64/generic"
            and machine["commissioning_status_name"] == "Passed",
            "require the exact commissioned, allocated amd64 machine")
    labels = p["fqdn"].split(".")
    require(len(labels) >= 3 and len(p["fqdn"]) <= 253 and labels[0] == machine["hostname"]
            and all(re.fullmatch("[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", s) for s in labels),
            "FQDN must match the MAAS hostname")
    email = p["email"]
    require(email.isascii() and email.isprintable() and re.fullmatch(r"[^@\s]+@[^@\s]+\.[^@\s]+", email),
            "invalid contact address")
    check_disks(machine.get("blockdevice_set"), p["disk_serial"])
    ip = ipaddress.IPv4Interface(p["address"])
    gw = ipaddress.IPv4Address(p["gateway"])
    dns = ipaddress.IPv4Address(p["technitium"])
    require(str(ip) == p["address"] and network.get("lab_subnet") == str(ip.network)
            and network.get("lab_gateway") == str(gw) and network.get("dns_server") == str(dns),
            "management subnet, gateway and resolver must match bootstrap-maas variables")
    addresses = {ip.ip, gw, dns}
    require(len(addresses) == 3 and gw in ip.network
            and addresses.isdisjoint({ip.network.network_address, ip.network.broadcast_address})
            and all(0 < a.packed[0] < 224 and not a.is_loopback and not a.is_link_local for a in addresses),
            "invalid management IP, gateway or resolver")
    check_boot_interface(machine, p["mac"], ip)


def answer(p, pubkey, password_hash):
    require(re.fullmatch(r"\$6\$[./0-9A-Za-z]{1,16}\$[./0-9A-Za-z]{86}", password_hash),
            "supply a SHA-512 crypt root hash via stdin")
    require(re.fullmatch(r"ssh-ed25519 [A-Za-z0-9+/]+=*", pubkey), "expected one Ed25519 public key")
    q = json.dumps
    result = f"""[global]
country = "us"
keyboard = "en-us"
timezone = "UTC"
fqdn = {q(p['fqdn'])}
mailto = {q(p['email'])}
root-password-hashed = {q(password_hash)}
root-ssh-keys = [{q(pubkey)}]
reboot-on-error = false
reboot-mode = "power-off"

[network]
source = "from-answer"
cidr = {q(p['address'])}
gateway = {q(p['gateway'])}
dns = {q(p['technitium'])}
filter.ID_NET_NAME_MAC = {q('*' + p['mac'].replace(':', ''))}

[disk-setup]
filesystem = "ext4"
filter.ID_SERIAL_SHORT = {q(p['disk_serial'])}
"""
    tomllib.loads(result)
    return result


def warn(message):
    if sys.stderr is None:
        return
    try:
        sys.stderr.write(f"warning: {message}\n")
        sys.stderr.flush()
    except (OSError, ValueError):
        # A broken diagnostic stream must not change the publication result on exit.
        sys.stderr = None


def build(source, destination, content, console):
    # Follow the upstream assistant's ISO mode on ARM64, where the amd64
    # assistant binary is unavailable. Keep the hybrid boot metadata and UUID.
    require(destination.is_absolute() and not os.path.lexists(destination), "choose a new absolute ISO path")
    stage = Path(tempfile.mkdtemp(prefix=".pve-", dir=destination.parent))
    try:
        iso = stage / IMAGE
        iso.touch(mode=0o600, exist_ok=False)
        shutil.copyfile(source, iso)
        with iso.open("rb") as f:
            require(hashlib.file_digest(f, "sha256").hexdigest() == SHA256, "unexpected ISO digest")
        report = subprocess.check_output(["xorriso", "-indev", iso, "-report_system_area", "cmd"],
                                         text=True, stderr=subprocess.DEVNULL)
        uuid = re.search(r"^-volume_date uuid '?(\d+)'?", report, re.M)
        require(uuid, "missing ISO volume UUID")
        files = {"auto-installer-mode.toml": 'mode = "iso"\n', "answer.toml": content}
        if console:
            files["answer.toml"] += '\n[first-boot]\nsource = "from-iso"\n'
            files["proxmox-first-boot"] = (
                "#!/bin/sh\ncat /etc/ssh/ssh_host_ed25519_key.pub > /dev/ttyS0\n")
        cmd = ["xorriso", "-boot_image", "any", "keep", "-volume_date", "uuid", uuid[1], "-dev", iso]
        with tempfile.TemporaryDirectory(dir=stage) as work:
            for name, data in files.items():
                path = Path(work) / name
                path.touch(mode=0o600, exist_ok=False)
                path.write_text(data)
                cmd += ["-map", path, "/" + name]
            subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        # Commit only after removing the answer files. Never unlink the destination.
        iso.chmod(0o600)
        os.link(iso, destination)
    finally:
        try:
            shutil.rmtree(stage)
        except OSError:
            warn("private build files may remain in a .pve- directory beside the output")


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for name in ("profile", "machine", "public_key", "iso", "output"):
        parser.add_argument(name, type=Path)
    parser.add_argument("--network", type=Path, required=True, action="append", metavar="NETWORK_JSON",
                        help="reviewed platform/bootstrap-maas.tfvars.json")
    parser.add_argument("--lab-serial", action="store_true", help="emit public host key to VM serial console")
    args = parser.parse_args()
    os.umask(0o077)
    p = profile(args.profile)
    require(len(args.network) == 1 and not args.network[0].samefile(args.machine),
            "supply one independent bootstrap-maas variables file")
    check(p, read_object(args.machine), read_object(args.network[0]))
    lines = args.public_key.read_text().strip().splitlines()
    require(len(lines) == 1, "expected one public key")
    pubkey = " ".join(lines[0].split()[:2])
    subprocess.run(["ssh-keygen", "-lf", "-"], input=pubkey + "\n", text=True, check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    content = answer(p, pubkey, sys.stdin.read().strip())
    build(args.iso, args.output, content, args.lab_serial)
    try:
        print(f"Prepared {IMAGE} for {p['system_id']} on {p['disk_serial']}. Keep output private.", flush=True)
    except (OSError, ValueError):
        sys.stdout = None  # Prevent a second failed flush at interpreter shutdown.
        warn("private ISO published but status output failed")


if __name__ == "__main__":
    try:
        main()
    except ReviewError as exc:
        sys.exit(str(exc))
    except (ValueError, KeyError, TypeError, OSError, subprocess.CalledProcessError, yaml.YAMLError) as exc:
        sys.exit(f"media build failed ({type(exc).__name__})")
