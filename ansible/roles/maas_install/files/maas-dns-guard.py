#!/usr/bin/python3 -I
"""Keep TCP/UDP 53 reserved for Technitium across MAAS supervisor restarts."""

import ctypes
import errno
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import socket
import stat
import struct
import subprocess
import sys
import tempfile

UNIT = "snap.maas.supervisor.service"
BLOCKER = "maas-dns-repair-blocked.target"
GUARD = Path("/usr/local/sbin/maas-dns-guard")
READY = Path("/usr/local/sbin/maas-dns-ready")
OVERRIDE = Path("/etc/systemd/system") / (UNIT + ".d") / "technitium.conf"
RECEIPT = Path("/run/maas-dns-guard.json")
CGROUP = Path("/sys/fs/cgroup")

# linux/bpf.h, little-endian arm64 and amd64. BPF_CGROUP_INET{4,6}_BIND
# receives struct bpf_sock_addr with the network-order user_port at +24.
BIND_HOOKS = (8, 9)
BPF_PROG_TYPE_CGROUP_SOCK_ADDR = 18
BPF_PROG_LOAD, BPF_PROG_ATTACH, BPF_PROG_QUERY = 5, 8, 16
BPF_F_QUERY_EFFECTIVE = 1
PROGRAM = b"".join(struct.pack("<BBhi", *insn) for insn in (
    (0xb7, 0, 0, 1),                 # r0 = allow
    (0x61, 0x12, 24, 0),             # r2 = *(u32 *)(r1 + 24)
    (0x55, 2, 1, socket.htons(53)),  # if r2 != DNS, jump to exit
    (0xb7, 0, 0, 0),                 # r0 = deny
    (0x95, 0, 0, 0),                 # exit
))


class GuardMismatch(RuntimeError):
    """A completed guard check found a mismatch, distinct from a failed probe."""


def require(condition, reason):
    if not condition:
        raise GuardMismatch(reason)


def bpf(command, layout, *fields):
    number = {"aarch64": 280, "x86_64": 321}.get(os.uname().machine)
    require(number and sys.byteorder == "little", "unsupported BPF syscall architecture")
    # Leave zeroed space for kernel output beyond the fields we supply.
    attr = ctypes.create_string_buffer(struct.pack("<" + layout, *fields), 256)
    libc = ctypes.CDLL(None, use_errno=True)
    result = libc.syscall(number, command, attr, len(attr))
    if result < 0:
        error = ctypes.get_errno()
        raise OSError(error, f"BPF command {command}: {os.strerror(error)}")
    return result


def program_ids(group, hook, flags=BPF_F_QUERY_EFFECTIVE):
    ids = (ctypes.c_uint32 * 64)()
    directory = os.open(group, os.O_DIRECTORY)
    try:
        bpf(BPF_PROG_QUERY, "IIIIQI", directory, hook, flags, 0,
            ctypes.addressof(ids), len(ids))
    finally:
        os.close(directory)
    return [i for i in ids if i]


def effective(group, ids):
    require(len(ids) == 2, "incomplete DNS guard receipt")
    for hook, program in zip(BIND_HOOKS, ids):
        require(program in program_ids(group, hook), f"missing effective bind hook {hook} on {group}")


def install(group):
    insns = ctypes.create_string_buffer(PROGRAM)
    license_text = ctypes.create_string_buffer(b"GPL")
    ids = []
    directory = os.open(group, os.O_DIRECTORY)
    try:
        for hook in BIND_HOOKS:
            program = bpf(BPF_PROG_LOAD, "IIQQIIQII16sII", BPF_PROG_TYPE_CGROUP_SOCK_ADDR,
                          len(PROGRAM) // 8, ctypes.addressof(insns), ctypes.addressof(license_text),
                          0, 0, 0, 0, 0, b"maas_dns", 0, hook)
            try:
                bpf(BPF_PROG_ATTACH, "IIII", directory, program, hook, 0)
            finally:
                os.close(program)
            ids.extend(program_ids(group, hook, flags=0))
    finally:
        os.close(directory)
    effective(group, ids)
    return ids


def ipv6():
    return Path("/proc/net/if_inet6").exists()


def probe():
    # Only run under unshare --net. EADDRINUSE is never evidence of protection.
    families = [(socket.AF_INET, "0.0.0.0")]
    if ipv6():
        families.append((socket.AF_INET6, "::"))
    for family, addr in families:
        for kind in (socket.SOCK_STREAM, socket.SOCK_DGRAM):
            with socket.socket(family, kind) as sock:
                try:
                    sock.bind((addr, 53))
                except OSError as exc:
                    if exc.errno != errno.EPERM:
                        raise
                else:
                    raise RuntimeError(f"DNS bind succeeded for {family.name} {kind.name}")
            with socket.socket(family, kind) as sock:
                sock.bind((addr, 5240))


def cgroup(pid):
    membership = Path(f"/proc/{pid}/cgroup").read_text().strip()
    require(membership.startswith("0::/") and "\n" not in membership, "cgroup v2 required")
    return CGROUP / membership[4:]


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def attach():
    group = cgroup("self")
    require(group.name == UNIT, "attach must run in the MAAS supervisor cgroup")
    ids = install(group)
    subprocess.run(["unshare", "--net", "--", GUARD, "probe"], check=True)
    data = {"programs": ids, "invocation": os.environ["INVOCATION_ID"], "files": fingerprints()}
    temp = tempfile.NamedTemporaryFile(mode="w", dir=RECEIPT.parent, delete=False)
    try:
        with temp:
            json.dump(data, temp)
        os.replace(temp.name, RECEIPT)
    finally:
        Path(temp.name).unlink(missing_ok=True)


def read_receipt():
    try:
        receipt = json.loads(RECEIPT.read_text(encoding="utf-8"))
        ids, files = receipt["programs"], receipt["files"]
        require(isinstance(ids, list) and len(ids) == 2 and ids[0] != ids[1] and
                all(type(i) is int and 0 < i < 2**32 for i in ids) and
                re.fullmatch("[0-9a-f]{32}", receipt["invocation"]) and
                isinstance(files, list) and len(files) == 3 and
                all(re.fullmatch("[0-9a-f]{64}", digest) for digest in files),
                "corrupt DNS guard receipt")
    except FileNotFoundError:
        raise GuardMismatch("missing DNS guard receipt") from None
    except (ValueError, KeyError, TypeError, RecursionError):
        raise GuardMismatch("corrupt DNS guard receipt") from None
    return receipt


def output(*args):
    return subprocess.check_output(args, text=True, timeout=10).strip()


def fingerprints():
    files = [GUARD, READY, OVERRIDE]
    for path, mode in zip(files, [0o755, 0o755, 0o644]):
        metadata = path.lstat()
        require(stat.S_ISREG(metadata.st_mode) and metadata.st_uid == 0 and
                stat.S_IMODE(metadata.st_mode) == mode, f"unsafe file permissions: {path}")
    return [digest(path) for path in files]


def reviewed(ready, override):
    # Ansible runs the reviewed source from a temporary file on every pass.
    require(not OVERRIDE.with_name("inhibit.conf").exists(), "MAAS transition interrupted")
    require(fingerprints() == [digest(Path(__file__)), ready, override],
            "installed DNS guard does not match reviewed source")


def children(pid):
    # A child can belong to any thread in this process.
    for thread in Path(f"/proc/{pid}/task").iterdir():
        try:
            yield from (thread / "children").read_text().split()
        except (FileNotFoundError, ProcessLookupError):
            if thread.name == pid:
                raise
            continue


def check_tree(main, root, ids):
    if not Path(f"/proc/{main}/task/{main}/children").is_file():
        raise OSError("cannot inspect supervisor children")

    # Reparented workers can no longer be reached through MainPID. Seed
    # the process walk from each subgroup too, without hiding read errors.
    pending = [main]
    groups = [root]
    verified = set()
    while groups:
        group = groups.pop()
        members = (group / "cgroup.procs").read_text().split()
        if members or group == root:
            effective(group, ids)
            verified.add(group)
            pending.extend(members)
        groups.extend(path for path in group.iterdir() if path.is_dir())

    seen = set()
    while pending:
        pid = pending.pop()
        if pid in seen:
            continue
        seen.add(pid)
        try:
            group = cgroup(pid)
            require(group.is_relative_to(root), f"MAAS PID {pid} outside guarded cgroup")
            pending.extend(children(pid))
        except (FileNotFoundError, ProcessLookupError):
            if pid == main:
                raise
            continue
        if group not in verified:
            effective(group, ids)
            verified.add(group)


def preinstall():
    # No unit exists to query yet. A later drop-in could clear all conditions,
    # including the inhibitor, before snapd's first systemctl start.
    paths = output("systemctl", "show", "-p", "UnitPath", "--value").split()
    require(str(OVERRIDE.parent.parent) in paths, "missing systemd override search path")
    inhibitor = OVERRIDE.with_name("inhibit.conf")
    require(inhibitor.is_file() and OVERRIDE.is_file(), "missing MAAS startup protection")
    for root in paths:
        for directory in (UNIT + ".d", "service.d"):
            try:
                files = list((Path(root) / directory).iterdir())
            except FileNotFoundError:
                continue
            for path in files:
                if path.suffix != ".conf" or path in (OVERRIDE, inhibitor):
                    continue
                conflict = r"^\s*(?:Condition\w+|ExecStartPre|SocketBindAllow|SocketBindDeny)\s*="
                require(not re.search(conflict, path.read_text(), re.M),
                        f"review conflicting MAAS startup drop-in before installation: {path}")


def inhibited_state():
    # Unit dependencies survive later condition and pre-start resets. Never
    # create this target. A required missing unit prevents the start transaction.
    unit = properties()
    inhibitor = OVERRIDE.with_name("inhibit.conf")
    require(unit.get("LoadState") == "loaded" and unit.get("NeedDaemonReload") == "no" and
            unit.get("ActiveState") in ("inactive", "failed") and unit.get("MainPID") == "0" and
            str(inhibitor) in unit.get("DropInPaths", "").split() and
            BLOCKER in unit.get("Requires", "").split(),
            "cannot confirm stopped MAAS supervisor and loaded repair inhibitor")
    target = output("systemctl", "show", "-p", "LoadState,ActiveState", BLOCKER)
    require(set(target.splitlines()) == {"LoadState=not-found", "ActiveState=inactive"},
            f"review unexpected systemd unit {BLOCKER} before MAAS repair")
    return unit["ActiveState"]


def blocked():
    # A stop can leave a failed unit in that state even with no main PID.
    if inhibited_state() == "failed":
        output("systemctl", "reset-failed", UNIT)
        require(inhibited_state() == "inactive", "MAAS supervisor still failed after reset")
        print("reset-failed")


def loaded(unit):
    # Check the effective unit after all drop-ins. A later reset can remove,
    # reorder or make either of the two mandatory prerequisites optional.
    commands = unit.get("ExecStartPre", "").splitlines()
    attach = f"{{ path={GUARD} ; argv[]={GUARD} attach ; ignore_errors=no ;"
    ready = f"{{ path={READY} ; argv[]={READY} ; ignore_errors=no ;"
    require(unit.get("NeedDaemonReload") == "no" and
            str(OVERRIDE) in unit.get("DropInPaths", "").split() and
            len(commands) == 2 and commands[0].startswith(attach) and commands[1].startswith(ready),
            "loaded MAAS unit requires guard attachment followed by Technitium readiness")


def running(unit, receipt):
    loaded(unit)
    require(unit["ActiveState"] == "active" and int(unit["MainPID"]) > 0,
            "MAAS supervisor inactive")
    require(unit["InvocationID"] == receipt["invocation"] and
            fingerprints() == receipt["files"], "MAAS guard changed since startup")
    root = CGROUP / unit["ControlGroup"].lstrip("/")
    require(root.name == UNIT, "unexpected MAAS control group")
    check_tree(unit["MainPID"], root, receipt["programs"])


def properties():
    names = "LoadState,ActiveState,MainPID,NeedDaemonReload,InvocationID,ControlGroup,DropInPaths,ExecStartPre,Requires"
    values = {}
    for line in output("systemctl", "show", "-p", names, UNIT).splitlines():
        key, value = line.split("=", 1)
        # systemctl show prints a separate property for each ExecStartPre.
        if key == "ExecStartPre" and key in values:
            value = values[key] + "\n" + value
        values[key] = value
    return values


def proxy_matches(command, proto, host, ips):
    def value(option):
        return command[command.index(option) + 1]
    try:
        return (Path(command[0]).name == "docker-proxy" and value("-proto") == proto and
                value("-host-ip") == host and value("-host-port") == "53" and
                value("-container-port") == "53" and value("-container-ip") in ips)
    except (IndexError, ValueError):
        return False


def listeners():
    records = json.loads(output("docker", "inspect", "--type", "container", "technitium"))
    require(isinstance(records, list) and len(records) == 1, "expected one Technitium container")
    info = records[0]
    require(info["State"]["Running"], "Technitium is stopped")
    networks = info["NetworkSettings"]["Networks"].values()
    ips = {n[k] for n in networks for k in ("IPAddress", "GlobalIPv6Address") if n.get(k)}
    for proto, flags in (("tcp", "-Hltnp"), ("udp", "-Hlunp")):
        rows = output("ss", flags, "sport = :53").splitlines()
        missing = {"0.0.0.0:53": "0.0.0.0"}
        if ipv6():
            missing["[::]:53"] = "::"
        for row in rows:
            fields = row.split()
            require(len(fields) == 6, f"invalid {proto} listener response")
            address = fields[3]
            owner = re.fullmatch(r'users:\(\("docker-proxy",pid=(\d+),fd=\d+\)\)', fields[-1])
            require(address in missing and owner, f"unexpected {proto} listener on port 53")
            command = Path(f"/proc/{owner[1]}/cmdline").read_text().split("\0")
            require(proxy_matches(command, proto, missing.pop(address), ips),
                    f"{proto} {address} does not forward to Technitium")
        require(not missing, f"missing Technitium {proto} listeners: {list(missing)}")


def answers(ip, domain):
    for mode in ("+notcp", "+tcp"):
        result = output("dig", "@" + ip, f"maas.{domain}.", "A", "+short", "+tries=1",
                        "+time=3", "+ignore", mode)
        require(result.splitlines() == [ip], f"unexpected MAAS A response via {mode}")


def api(port):
    client = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
    try:
        client.request("GET", "/MAAS/api/2.0/version/")
        status = client.getresponse().status
        require(status == 200, f"MAAS API returned HTTP {status}")
    except http.client.HTTPException:
        raise RuntimeError("invalid MAAS API response") from None
    finally:
        client.close()


def rack():
    # Supervisor reports 3 when another service (notably bind9) is down.
    status = subprocess.run(["/snap/bin/maas", "status"], stdout=subprocess.PIPE,
                            text=True, timeout=15, check=False)
    match = re.search(r"^rackd\s+RUNNING\s+pid (\d+),", status.stdout, re.M)
    require(status.returncode in (0, 3) and match, "MAAS rackd is not running")
    return match.group(1)


def tftp(pid):
    rows = output("ss", "-Hlunp", "sport = :69")
    require(f"pid={pid}," in rows, "rackd has no TFTP listener on UDP 69")


def verify():
    running(properties(), read_receipt())


def inspect(ready, override):
    # Only a known guard mismatch can request repair. A generic script
    # failure (including exit 1) is not evidence that inspection ran.
    try:
        try:
            reviewed(ready, override)
        except (FileNotFoundError, RuntimeError) as error:
            raise GuardMismatch("missing or stale DNS guard files") from error
        verify()
    except GuardMismatch:
        print("repair-required")
        sys.exit(1)


def health(ip, domain, port):
    check = "DNS guard"
    try:
        verify()
        check = "Technitium listeners"
        listeners()
        check = "Technitium A answers"
        answers(ip, domain)
        check = "MAAS API"
        api(int(port))
        check = "rackd"
        pid = rack()
        check = "TFTP"
        tftp(pid)
    except Exception:
        print(check)
        raise
    print("healthy")


if __name__ == "__main__":
    os.environ["PATH"] = "/usr/sbin:/usr/bin:/sbin:/bin"
    try:
        action, *args = sys.argv[1:]
        if action == "inspect":
            inspect(*args)
        elif action == "loaded":
            loaded(properties())
        else:
            {"attach": attach, "blocked": blocked, "preinstall": preinstall,
             "probe": probe, "listeners": listeners, "answers": answers,
             "verify": verify, "health": health}[action](*args)
    except (IndexError, TypeError, AttributeError, KeyError, ValueError):
        sys.exit("MAAS DNS guard: invalid input or probe response")
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(f"MAAS DNS guard: {error}")
