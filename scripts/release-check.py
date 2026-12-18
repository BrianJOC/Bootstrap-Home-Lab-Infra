"""Repeatable experimental-release checks, confined to the disposable QEMU fixture.

status is read-only on the guest. standup and verify mutate only the test guest.
The JSON verdict fails closed on absent, stale, failed or missing coverage.
"""
import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
import fcntl
import hashlib
import hmac
import importlib.util
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import secrets
import shlex
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import time

ROOT = Path(__file__).resolve().parents[1]
OUT = ROOT / "logs/release-check"
spec = importlib.util.spec_from_file_location("dev_authorized", ROOT / "scripts/dev-authorized.py")
dev = importlib.util.module_from_spec(spec)
spec.loader.exec_module(dev)

# These are requirements, not manually editable pass flags. Implement an actual
# executable check before moving an entry into the measured gates below.
MISSING = {
    "raspberry-pi": "No physical Pi OS/kernel, storage, memory and full CI workload verification yet; QEMU ARM64 is not Pi hardware.",
}
GATES = {
    "doctor": "Local source prerequisites",
    "source": "Go/Ansible/Terraform source checks",
    "fixture-tests": "Release runner and acceptance regression tests",
    "generated": "Generated project, charts and real Terraform state lifecycle",
    "gateway": "Real access proxy with synthetic OIDC groups",
    "guest": "ARM64 Ubuntu guest, no-backup profile, k3s and GitOps runtime",
    "bootstrap": "Completed bootstrap command on this fixture",
    "fresh-install": "The complete bootstrap ran on a newly created guest from the base image",
    "merge-lifecycle": "GitLab MR deploy, core change, no-change rerun and deletion",
    "authentik-login": "Installed Authentik permits an allowed user and denies another",
    "full-resume": "Interrupted protected-main reconcile resumes with Terraform state and private values preserved",
    "seed-source-binding": "GitLab seed matches source files synchronized for this bootstrap",
    "gitlab-sso": "Human GitLab OmniAuth login via Authentik completes repo/file creation and denies unauthorized users",
    "vault-oidc": "Human Vault OIDC login via Authentik issues a least-privilege default token on port 443 and denies unauthorized users",
}
HARDWARE_GATE = "raspberry-pi"
EVIDENCE_PREFIX = "RELEASE_EVIDENCE:"
TOOLCHAIN_ARCH_PREFIX = "TOOLCHAIN_ARCH:"
TOOLCHAIN_CACHE_PREFIXES = (
    (".cache", "hermit"),
    (".cache", "uv"),
    ("ansible", "collections"),
)
TOOLCHAIN_CACHE_FORBIDDEN_NAMES = frozenset({
    ".env",
    "vault-init.json",
    "test_id_ed25519",
    "test_id_ed25519.pub",
})
TOOLCHAIN_CACHE_FORBIDDEN_SUFFIXES = (".tfstate", ".tfplan", ".tfvars")


def _guest_timeout_command(command, timeout):
    # GNU timeout runs inside Linux too: losing SSH must not leave an
    # unlimited remote process running while another invocation starts.
    return f"timeout --signal=TERM --kill-after=15s {max(1, timeout - 20)}s sh -c {shlex.quote(command)}"


def _is_valid_arch(arch):
    return isinstance(arch, str) and arch not in {".", ".."} and bool(re.fullmatch(r"[A-Za-z0-9_.-]{1,32}", arch))


def source_paths():
    result = subprocess.run(["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
                            cwd=ROOT, check=True, capture_output=True)
    roots = {"ansible", "bin", "charts", "cmd", "docs", "gitops", "internal", "scripts", "terraform"}
    names = {"go.mod", "go.sum", "Justfile", "requirements-dev.in", "requirements-dev.lock", ".gitlab-ci.yml"}
    files = []
    for name in sorted(set(result.stdout.decode().split("\0")) - {""}):
        path = Path(name)
        workflow = path.parts[:2] == (".github", "workflows") and path.suffix in {".yml", ".yaml"}
        if path.parts[0] not in roots and name not in names and not workflow:
            continue
        if any(p in {"collections", ".terraform", "__pycache__"} for p in path.parts):
            continue
        pin = len(path.parts) == 2 and path.parts[0] == "bin" and path.name.startswith(".") and path.name.endswith(".pkg")
        if any(p.startswith(".") for p in path.parts) and not (
                pin or workflow or name == ".gitlab-ci.yml" or path.name == ".terraform.lock.hcl"):
            continue
        if path.suffix in {".tfstate", ".tfplan", ".tfvars", ".pem", ".key", ".pyc"} or ".tfstate" in name or ".tfvars.json" in name:
            continue
        if name == "bin/bootstrap" or not (ROOT / path).exists():
            continue
        if (ROOT / path).is_symlink():
            target = os.readlink(ROOT / path)
            if path.parts[0] != "bin" or Path(target).name != target or target in {".", ".."}:
                raise RuntimeError("source contains an unsafe symlink")
        elif not (ROOT / path).is_file():
            continue
        files.append(name)
    return files


def fingerprint(files):
    digest = hashlib.sha256()
    for name in files:
        path = ROOT / name
        data = os.readlink(path).encode() if path.is_symlink() else path.read_bytes()
        kind = b"link" if path.is_symlink() else str(path.stat().st_mode & 0o777).encode()
        digest.update(name.encode() + b"\0" + kind + b"\0" + hashlib.sha256(data).digest())
    return digest.hexdigest()


def now():
    return datetime.now(timezone.utc).isoformat()


def failure_hint(log):
    """Extract fixed error categories, never echo provider output or secrets."""
    with log.open("rb") as handle:
        handle.seek(max(0, log.stat().st_size - 131072))
        tail = handle.read().decode(errors="replace")
    labels = []
    for text, label in (
        ("read operation timed out", "artifact download timed out"),
        ("unexpected EOF", "artifact download interrupted (TLS/EOF)"),
        ("connection reset", "artifact download interrupted (TLS/EOF)"),
        ("Host key verification failed", "test SSH identity not trusted"),
        ("REMOTE HOST IDENTIFICATION HAS CHANGED", "test SSH identity changed"),
        ("Connection refused", "test guest or service is not listening"),
        ("HTTP 401", "synthetic API credential rejected/expired"),
        ("HTTP 403", "test API authorization denied"),
        ("No space left on device", "test disk is full"),
        ("Cannot connect to the Docker daemon", "Docker daemon unavailable"),
    ):
        if text.lower() in tail.lower():
            labels.append(label)
    for line in tail.splitlines():
        try:
            item = json.loads(line)
        except ValueError:
            continue
        if isinstance(item, dict) and item.get("msg") == "stage failed" and re.fullmatch(r"[a-z0-9-]{1,40}", str(item.get("stage", ""))):
            labels.append("bootstrap stage: " + item["stage"])
    return "; ".join(dict.fromkeys(labels))


def write_json(path, value):
    temporary = path.with_suffix(".tmp")
    temporary.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n")
    temporary.chmod(0o600)
    temporary.replace(path)


def load_state(path, digest):
    if not path.exists():
        return {"schema": 1, "source": digest, "gates": {}}
    state = json.loads(path.read_text())
    if state.get("schema") != 1:
        raise RuntimeError("unsupported release-check state schema")
    if state.get("source") != digest:
        return {"schema": 1, "source": digest, "gates": {}, "previous_source": state.get("source")}
    return state


def verdict(state):
    checks = {name: state["gates"].get(name, {"status": "NOT_RUN", "detail": label})
              for name, label in GATES.items()}
    checks.update({name: {"status": "MISSING_TEST", "detail": reason}
                   for name, reason in MISSING.items() if name != HARDWARE_GATE})
    checks[HARDWARE_GATE] = {"status": "MISSING_TEST", "detail": MISSING[HARDWARE_GATE]}
    return {"schema": 1, "checked_at": now(), "source": state["source"],
            "ready": all(checks[name]["status"] == "PASS" for name in GATES),
            "physical_ready": all(checks[name]["status"] == "PASS" for name in (*GATES, HARDWARE_GATE)),
            "scope": "experimental-no-backup-qemu-gitlab-managed-web-service",
            "hardware_scope": "Raspberry Pi remains unverified until the physical gate passes",
            "checks": checks}


@contextmanager
def locked():
    OUT.mkdir(parents=True, mode=0o700, exist_ok=True)
    with (OUT / "lock").open("w") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError("another release-check command is running") from None
        yield


def _run_bounded(argv, stdout_file, stderr_file, timeout, stdin=None):
    env = os.environ.copy()
    env["PATH"] = f"{ROOT / '.venv/bin'}:{ROOT / 'bin'}:{env.get('PATH', '')}"
    with subprocess.Popen(argv, cwd=ROOT, env=env, stdin=stdin, stdout=stdout_file,
                          stderr=stderr_file, start_new_session=True) as proc:
        try:
            return proc.wait(timeout=timeout)
        except (subprocess.TimeoutExpired, KeyboardInterrupt):
            os.killpg(proc.pid, signal.SIGTERM)
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                os.killpg(proc.pid, signal.SIGKILL)
                proc.wait()
            return 124


def execute(argv, log, timeout, stdin=None):
    """Bound each local process group; remote operations also use guest timeout."""
    with log.open("wb") as output:
        log.chmod(0o600)
        return _run_bounded(argv, output, subprocess.STDOUT, timeout, stdin)


def execute_capture_file(argv, stdout_path, stderr_log, timeout):
    """Run a bounded subprocess writing binary stdout and text stderr to private files."""
    with stdout_path.open("wb") as output, stderr_log.open("wb") as errput:
        stdout_path.chmod(0o600)
        stderr_log.chmod(0o600)
        return _run_bounded(argv, output, errput, timeout)


class Runner:
    def __init__(self, state):
        self.state = state

    def record(self, name, status, detail, log=None):
        self.state["gates"][name] = {"status": status, "detail": detail, "at": now()}
        if log:
            self.state["gates"][name]["log"] = str(log.relative_to(ROOT))
        write_json(OUT / "state.json", self.state)
        print(f"{status:12} {name}: {detail}", flush=True)

    def run(self, name, argv, timeout, hint, stdin=None):
        log = OUT / f"{time.time_ns()}-{name}.log"
        self.record(name, "RUNNING", "command in progress", log)
        print(f"RUN          {name} (budget {timeout}s); log: {log.relative_to(ROOT)}", flush=True)
        code = execute(argv, log, timeout, stdin)
        failure = failure_hint(log) if code else ""
        self.record(name, "PASS" if code == 0 else "FAIL",
                    "command completed" if code == 0 else f"exit {code}; {failure + '; ' if failure else ''}{hint}", log)
        return code == 0

    def task(self, name, recipe, timeout=1800):
        return self.run(name, [str(ROOT / "bin/just"), recipe], timeout,
                        f"inspect log; retry bin/just {recipe}")

    def guest(self, name, command, timeout=120):
        remote = _guest_timeout_command(command, timeout)
        return self.run(name, dev.ssh_command(remote), timeout,
                        "inspect guest log; fix the first failing stage, then retry")


PROBE = r'''
import json,pathlib,platform,subprocess
root=pathlib.Path('/home/ansible/bootstrap-gitops-test')
def ok(args):
    try:
        return subprocess.run(args,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=15).returncode==0
    except (OSError,subprocess.TimeoutExpired):
        return False
checks={
 'arm64':platform.machine()=='aarch64',
 'ubuntu': 'ID=ubuntu' in pathlib.Path('/etc/os-release').read_text(),
 'k3s_ready':ok(['sudo','-n','/usr/local/bin/k3s','kubectl','get','--raw=/readyz']),
 'gitops_runtime':ok(['sudo','-n','grep','-Fxq','gitops-runtime=1','/var/lib/bootstrap-home-infra/gitops-runtime-configured']),
 'gitops_executor':ok(['sudo','-n','test','-x','/usr/local/sbin/bootstrap-gitops-host']),
}
try:
 import yaml
 cfg=yaml.safe_load((root/'test/gitops-config.yaml').read_text())
 checks['no_backup_profile']=cfg.get('backup_enabled') is False and cfg.get('controller_recovery_enabled') is False and cfg.get('k3s_enabled') is True
except Exception:
 checks['no_backup_profile']=False
identity=pathlib.Path('/etc/machine-id').read_text().strip()+':'+pathlib.Path('/proc/sys/kernel/random/boot_id').read_text().strip()
print(json.dumps({'checks':checks,'failed':[k for k,v in checks.items() if not v],'fixture':identity},sort_keys=True))
raise SystemExit(0 if all(checks.values()) else 1)
'''


def probe(runner, completed_bootstrap=False):
    command = f"cd {dev.GUEST_ROOT} && .venv/bin/python -c " + shlex.quote(PROBE)
    passed = runner.guest("guest", command, 120)
    log = ROOT / runner.state["gates"]["guest"]["log"]
    for line in log.read_text(errors="replace").splitlines():
        try:
            result = json.loads(line)
        except ValueError:
            continue
        if isinstance(result, dict) and isinstance(result.get("failed"), list):
            identity = result.get("fixture")
            if identity != runner.state.get("fixture"):
                runner.state["gates"].pop("merge-lifecycle", None)
                runner.state["gates"].pop("authentik-login", None)
                runner.state["gates"].pop("full-resume", None)
                runner.state["gates"].pop("seed-source-binding", None)
                runner.state["gates"].pop("gitlab-sso", None)
                runner.state["gates"].pop("vault-oidc", None)
                runner.state.pop("acceptance_checkpoint", None)
                runner.state["fresh_install_candidate"] = False
                if not completed_bootstrap:
                    runner.state["gates"].pop("bootstrap", None)
                    runner.state["gates"].pop("fresh-install", None)
                runner.state["fixture"] = identity
                write_json(OUT / "state.json", runner.state)
            # Only names from our fixed probe; never echo arbitrary command logs.
            failed = [s for s in result["failed"] if s in
                      {"arm64", "ubuntu", "k3s_ready", "gitops_runtime", "gitops_executor", "no_backup_profile"}]
            if failed:
                runner.record("guest", "FAIL", "missing/failed: " + ", ".join(failed), log)
    return passed


def sync_source(runner, files):
    # Archive declared sources only, never controller state, .env or user keys.
    # The sole private key is the existing, fixed disposable-VM test key.
    key = ROOT / "test/keys/test_id_ed25519"
    if not key.is_file() or key.is_symlink():
        runner.record("sync", "FAIL", "fixed disposable test key is missing or is a symlink")
        return False
    source_manifest = {"schema": 1, "source": fingerprint(files),
                       "files": {name: hashlib.sha256((ROOT / name).read_bytes()).hexdigest()
                                 for name in files}}
    manifest_bytes = (json.dumps(source_manifest, sort_keys=True, separators=(",", ":")) + "\n").encode()
    with tempfile.TemporaryFile() as archive:
        with tarfile.open(fileobj=archive, mode="w") as tar:
            for name in [*files, "test/keys/test_id_ed25519", "test/keys/test_id_ed25519.pub"]:
                tar.add(ROOT / name, arcname=name, recursive=False)
            item = tarfile.TarInfo("test/release-source.json")
            item.mode, item.size = 0o600, len(manifest_bytes)
            tar.addfile(item, io.BytesIO(manifest_bytes))
        archive.seek(0)
        extract = "import sys,tarfile; a=tarfile.open(fileobj=sys.stdin.buffer,mode='r|'); a.extractall(" + repr(dev.GUEST_ROOT) + ",filter='data')"
        command = "umask 077; python3 -c " + shlex.quote(extract)
        return runner.run("sync", dev.ssh_command("sh -c " + shlex.quote(command)), 180,
                          "source transfer failed; SSH identity must already be trusted", archive)


def toolchain_setup_fingerprint(root=None):
    """Match the exact sha256sum pipeline in scripts/test-gitops-guest-bootstrap.sh."""
    base = ROOT if root is None else Path(root)
    bin_dir = base / "bin"
    pkg_inputs = sorted(
        f"bin/{entry.name}"
        for entry in (bin_dir.iterdir() if bin_dir.is_dir() else ())
        if entry.name.startswith(".") and entry.name.endswith(".pkg")
    )
    if not pkg_inputs:
        raise RuntimeError("missing Hermit package pins under bin/.*.pkg")
    inputs = (
        "requirements-dev.in",
        "requirements-dev.lock",
        "ansible/requirements.yml",
        "bin/hermit.hcl",
        *pkg_inputs,
        "Justfile",
    )
    lines = []
    for rel in inputs:
        path = base / rel
        if path.is_symlink():
            target = os.readlink(path)
            if PurePosixPath(rel).parts[0] != "bin" or Path(target).name != target or target in {".", ".."}:
                raise RuntimeError("toolchain setup input contains an unsafe symlink")
        if not path.is_file():
            raise RuntimeError(f"missing toolchain setup input: {rel}")
        file_digest = hashlib.sha256(path.read_bytes()).hexdigest()
        lines.append(f"{file_digest}  {rel}\n")
    return hashlib.sha256("".join(lines).encode()).hexdigest()


def _normalize_cache_member_path(raw_name):
    if not raw_name or "\x00" in raw_name or "\\" in raw_name or raw_name.startswith("/"):
        return None
    parts = []
    for part in raw_name.split("/"):
        if part in ("", "."):
            continue
        if part == "..":
            return None
        parts.append(part)
    return tuple(parts) if parts else None


def _match_cache_prefix(parts):
    for prefix in TOOLCHAIN_CACHE_PREFIXES:
        if parts[:len(prefix)] == prefix:
            return prefix
    return None


def _resolve_cache_link(member_parts, linkname, is_symlink):
    if not linkname or "\x00" in linkname or "\\" in linkname or linkname.startswith("/"):
        return None
    stack = list(member_parts[:-1]) if is_symlink else []
    for part in linkname.split("/"):
        if part in ("", "."):
            continue
        if part == "..":
            if not stack:
                return None
            stack.pop()
        else:
            stack.append(part)
    return tuple(stack) if stack else None


def _is_forbidden_cache_parts(parts):
    joined = "/".join(parts)
    if ".tfstate" in joined or ".tfvars.json" in joined:
        return True
    for part in parts:
        if part in TOOLCHAIN_CACHE_FORBIDDEN_NAMES:
            return True
        if any(part.endswith(suffix) for suffix in TOOLCHAIN_CACHE_FORBIDDEN_SUFFIXES):
            return True
    return False


def _validate_cache_member(member):
    if not (member.isreg() or member.isdir() or member.issym() or member.islnk()):
        return None, "unsupported_member_type"
    parts = _normalize_cache_member_path(member.name)
    if parts is None:
        return None, "invalid_member_path"
    prefix = _match_cache_prefix(parts)
    if prefix is None or _is_forbidden_cache_parts(parts):
        return None, "non_allowlisted_member"
    if member.issym() or member.islnk():
        target = _resolve_cache_link(parts, member.linkname, member.issym())
        if target is None or _match_cache_prefix(target) != prefix or _is_forbidden_cache_parts(target):
            return None, "unsafe_link_target"
    return prefix, "valid"


def validate_toolchain_archive(archive_path):
    """Validate that a gzip tar contains only safe members inside allowlisted prefixes."""
    try:
        with tarfile.open(archive_path, mode="r:gz") as tar:
            members = tar.getmembers()
    except (tarfile.TarError, EOFError, OSError, ValueError):
        return False, "corrupt_archive"
    if not members:
        return False, "empty_archive"
    for member in members:
        prefix, reason = _validate_cache_member(member)
        if prefix is None:
            return False, reason
    return True, "valid"


def extract_toolchain_cache_stream(guest_root, stream, home=None):
    """Extract a verified gzip toolchain cache stream strictly into allowlisted guest paths."""
    guest_path = Path(guest_root)
    home_path = Path.home() if home is None else Path(home)
    with tempfile.TemporaryFile() as buf:
        shutil.copyfileobj(stream, buf)
        buf.seek(0)
        with tarfile.open(fileobj=buf, mode="r:gz") as tar:
            members = tar.getmembers()
            if not members:
                raise ValueError("empty toolchain cache archive")
            home_members = []
            repo_members = []
            for member in members:
                prefix, reason = _validate_cache_member(member)
                if prefix is None:
                    raise ValueError(f"rejected toolchain cache member: {reason}")
                if prefix[0] == ".cache":
                    home_members.append(member)
                else:
                    repo_members.append(member)
            if home_members:
                (home_path / ".cache").mkdir(parents=True, exist_ok=True)
                tar.extractall(home_path, members=home_members, filter="data")
            if repo_members:
                (guest_path / "ansible").mkdir(parents=True, exist_ok=True)
                tar.extractall(guest_path, members=repo_members, filter="data")


def _add_cache_symlink(tar, full, parts, root_resolved, prefix):
    """Export an intra-root symlink (relativizing safe absolute targets) or drop escapes fail-closed."""
    raw_target = os.readlink(full)
    if not raw_target or "\x00" in raw_target or "\\" in raw_target:
        return
    if raw_target.startswith("/"):
        try:
            target_resolved = Path(raw_target).resolve(strict=False)
            target_resolved.relative_to(root_resolved)
        except (OSError, ValueError):
            return
        rel_link = PurePosixPath(os.path.relpath(target_resolved, Path(full).parent.resolve())).as_posix()
    else:
        rel_link = raw_target
    resolved = _resolve_cache_link(parts, rel_link, is_symlink=True)
    if resolved is None or _match_cache_prefix(resolved) != prefix or _is_forbidden_cache_parts(resolved):
        return
    info = tar.gettarinfo(full, arcname="/".join(parts))
    info.linkname = rel_link
    tar.addfile(info)


def export_toolchain_cache_stream(guest_root, stream, home=None):
    """Stream strictly allowlisted guest toolchain caches as a gzip tar archive."""
    guest_path = Path(guest_root)
    home_path = Path.home() if home is None else Path(home)
    roots = tuple(
        ((home_path.joinpath(*prefix) if prefix[0] == ".cache" else guest_path.joinpath(*prefix)), prefix)
        for prefix in TOOLCHAIN_CACHE_PREFIXES
    )
    with tarfile.open(fileobj=stream, mode="w|gz") as tar:
        for root, prefix in roots:
            if not root.exists() or root.is_symlink() or not root.is_dir():
                continue
            root_resolved = root.resolve()
            tar.add(root, arcname="/".join(prefix), recursive=False)
            for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
                dirnames.sort()
                filenames.sort()
                rel_dir = Path(dirpath).relative_to(root)
                base_parts = prefix + (rel_dir.parts if rel_dir.parts != (".",) else ())
                kept_dirs = []
                for name in dirnames:
                    full = os.path.join(dirpath, name)
                    parts = base_parts + (name,)
                    if _is_forbidden_cache_parts(parts):
                        continue
                    if os.path.islink(full):
                        _add_cache_symlink(tar, full, parts, root_resolved, prefix)
                    elif os.path.isdir(full):
                        tar.add(full, arcname="/".join(parts), recursive=False)
                        kept_dirs.append(name)
                dirnames[:] = kept_dirs
                for name in filenames:
                    full = os.path.join(dirpath, name)
                    parts = base_parts + (name,)
                    if _is_forbidden_cache_parts(parts):
                        continue
                    if os.path.islink(full):
                        _add_cache_symlink(tar, full, parts, root_resolved, prefix)
                    elif os.path.isfile(full):
                        tar.add(full, arcname="/".join(parts), recursive=False)


def _file_sha256(path):
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(65536), b""):
            digest.update(chunk)
    return digest.hexdigest()


def toolchain_cache_dir():
    return OUT / "guest-toolchain-cache"


def toolchain_cache_paths(arch, setup_fp):
    if not _is_valid_arch(arch):
        raise ValueError("invalid guest architecture identifier")
    if not isinstance(setup_fp, str) or not re.fullmatch(r"[0-9a-f]{64}", setup_fp):
        raise ValueError("invalid toolchain setup fingerprint")
    cache_dir = toolchain_cache_dir()
    archive = cache_dir / f"{arch}-{setup_fp}.tar.gz"
    sidecar = cache_dir / f"{arch}-{setup_fp}.tar.gz.sha256"
    return archive, sidecar


def verify_toolchain_cache(archive_path, sidecar_path):
    archive_exists = archive_path.exists() or archive_path.is_symlink()
    sidecar_exists = sidecar_path.exists() or sidecar_path.is_symlink()
    if not archive_exists and not sidecar_exists:
        return False, "missing"
    if (not archive_exists or not sidecar_exists
            or archive_path.is_symlink() or sidecar_path.is_symlink()
            or not archive_path.is_file() or not sidecar_path.is_file()):
        return False, "corrupt_sidecar"
    try:
        lines = [line for line in sidecar_path.read_text(encoding="ascii").splitlines() if line]
    except (OSError, UnicodeDecodeError):
        return False, "corrupt_sidecar"
    if len(lines) != 1:
        return False, "corrupt_sidecar"
    parts = lines[0].split("  ")
    if len(parts) != 2 or parts[1] != archive_path.name or not re.fullmatch(r"[0-9a-f]{64}", parts[0]):
        return False, "corrupt_sidecar"
    try:
        actual = _file_sha256(archive_path)
    except OSError:
        return False, "corrupt_archive"
    if not hmac.compare_digest(actual, parts[0]):
        return False, "hash_mismatch"
    return validate_toolchain_archive(archive_path)


def _remove_cache_pair(archive_path, sidecar_path):
    cache_root = toolchain_cache_dir().resolve()
    for path in (archive_path, sidecar_path):
        try:
            if path.parent.resolve() == cache_root:
                path.unlink(missing_ok=True)
        except OSError:
            pass


def guest_arch(runner):
    """Query guest CPU architecture over SSH and validate against a strict identifier pattern."""
    command = f"printf '{TOOLCHAIN_ARCH_PREFIX}%s\\n' \"$(uname -m)\""
    if not runner.guest("toolchain-arch", command, 40):
        return None
    log_rel = runner.state["gates"].get("toolchain-arch", {}).get("log")
    if not log_rel:
        return None
    log = ROOT / log_rel
    if not log.is_file():
        return None
    for line in log.read_text(errors="replace").splitlines():
        if line.startswith(TOOLCHAIN_ARCH_PREFIX):
            arch = line[len(TOOLCHAIN_ARCH_PREFIX):].strip()
            if _is_valid_arch(arch):
                return arch
    return None


def restore_toolchain_cache(runner, arch, setup_fp):
    """Verify host cache integrity and stream allowlisted toolchain caches to the guest."""
    try:
        archive_path, sidecar_path = toolchain_cache_paths(arch, setup_fp)
    except ValueError:
        runner.record("toolchain-cache", "SKIP", "invalid guest architecture or fingerprint; using upstream dev-setup")
        return False
    ok, reason = verify_toolchain_cache(archive_path, sidecar_path)
    if not ok:
        if reason == "missing":
            runner.record("toolchain-cache", "MISS", "host toolchain cache absent; using upstream dev-setup")
        else:
            _remove_cache_pair(archive_path, sidecar_path)
            runner.record("toolchain-cache", "CORRUPT",
                          f"host toolchain cache rejected ({reason}); removed and falling back to upstream dev-setup")
        return False
    guest_script = str(PurePosixPath(dev.GUEST_ROOT) / "scripts/release-check.py")
    command = (
        f"umask 077; python3 {shlex.quote(guest_script)} cache-extract"
        f" --guest-root {shlex.quote(dev.GUEST_ROOT)}"
    )
    remote = _guest_timeout_command(command, 300)
    with archive_path.open("rb") as handle:
        return runner.run(
            "toolchain-cache",
            dev.ssh_command(remote),
            300,
            "host toolchain cache restore failed; falling back to upstream dev-setup",
            handle,
        )


def export_toolchain_cache(runner, arch, setup_fp):
    """Export allowlisted guest toolchain caches and publish atomically with a .sha256 sidecar."""
    try:
        archive_path, sidecar_path = toolchain_cache_paths(arch, setup_fp)
    except ValueError:
        runner.record("toolchain-cache-export", "SKIP", "invalid guest architecture or fingerprint")
        return False
    cache_dir = toolchain_cache_dir()
    cache_dir.mkdir(parents=True, mode=0o700, exist_ok=True)
    cache_dir.chmod(0o700)
    tmp_archive = archive_path.with_name(archive_path.name + ".tmp")
    tmp_sidecar = sidecar_path.with_name(sidecar_path.name + ".tmp")
    log = OUT / f"{time.time_ns()}-toolchain-cache-export.log"
    guest_script = str(PurePosixPath(dev.GUEST_ROOT) / "scripts/release-check.py")
    command = (
        f"umask 077; python3 {shlex.quote(guest_script)} cache-export"
        f" --guest-root {shlex.quote(dev.GUEST_ROOT)}"
    )
    remote = _guest_timeout_command(command, 300)
    try:
        code = execute_capture_file(dev.ssh_command(remote), tmp_archive, log, 300)
        if code != 0:
            runner.record("toolchain-cache-export", "FAIL", f"guest cache export failed (exit {code})", log)
            return False
        valid, reason = validate_toolchain_archive(tmp_archive)
        if not valid:
            runner.record("toolchain-cache-export", "FAIL",
                          f"exported toolchain cache rejected ({reason}); not published", log)
            return False
        digest = _file_sha256(tmp_archive)
        tmp_sidecar.write_text(f"{digest}  {archive_path.name}\n", encoding="ascii")
        tmp_sidecar.chmod(0o600)
        tmp_archive.chmod(0o600)
        tmp_archive.replace(archive_path)
        tmp_sidecar.replace(sidecar_path)
        runner.record("toolchain-cache-export", "PASS", "verified host toolchain cache published", log)
        return True
    except OSError:
        runner.record("toolchain-cache-export", "FAIL", "host toolchain cache publish failed", log)
        return False
    finally:
        tmp_archive.unlink(missing_ok=True)
        tmp_sidecar.unlink(missing_ok=True)


def guest_json(runner, name, code):
    """Run a fixed guest-side evidence reader and return its sanitized JSON record."""
    command = f"cd {dev.GUEST_ROOT} && .venv/bin/python -c " + shlex.quote(code)
    if not runner.guest(name, command, 120):
        return None
    log = ROOT / runner.state["gates"][name]["log"]
    for line in log.read_text(errors="replace").splitlines():
        if line.startswith(EVIDENCE_PREFIX):
            try:
                value = json.loads(line[len(EVIDENCE_PREFIX):])
            except json.JSONDecodeError:
                return None
            return value if isinstance(value, dict) else None
    return None


SEED_EVIDENCE_READER = r'''import json,pathlib,socket
root=pathlib.Path('/home/ansible/bootstrap-gitops-test')
evidence=json.loads((root/'logs/release-check/seed-source-binding.json').read_text())
manifest=json.loads((root/'test/release-source.json').read_text())
identity=pathlib.Path('/etc/machine-id').read_text().strip()+':'+pathlib.Path('/proc/sys/kernel/random/boot_id').read_text().strip()
print('RELEASE_EVIDENCE:'+json.dumps({'evidence':evidence,'manifest_source':manifest.get('source'),'fixture':identity},sort_keys=True))
'''


LIFECYCLE_EVIDENCE_READER = r'''import json,pathlib
root=pathlib.Path('/home/ansible/bootstrap-gitops-test')
checkpoint=json.loads(pathlib.Path(CHECKPOINT_PATH).read_text())
auth=json.loads((root/'logs/release-check/authentik-login.json').read_text())
resume=json.loads((root/'logs/release-check/full-resume.json').read_text())
identity=pathlib.Path('/etc/machine-id').read_text().strip()+':'+pathlib.Path('/proc/sys/kernel/random/boot_id').read_text().strip()
print('RELEASE_EVIDENCE:'+json.dumps({'checkpoint':checkpoint,'authentik':auth,'resume':resume,'fixture':identity},sort_keys=True))
'''


SSO_EVIDENCE_READER = r'''import json,pathlib
root=pathlib.Path('/home/ansible/bootstrap-gitops-test')
sso=json.loads((root/'logs/release-check/sso-evidence.json').read_text())
identity=pathlib.Path('/etc/machine-id').read_text().strip()+':'+pathlib.Path('/proc/sys/kernel/random/boot_id').read_text().strip()
print('RELEASE_EVIDENCE:'+json.dumps({'sso':sso,'fixture':identity},sort_keys=True))
'''


def verify_sso_evidence(value, source, fixture, attempt_id):
    if not isinstance(value, dict):
        return {
            "gitlab-sso": (False, "GitLab SSO evidence is absent or unreadable"),
            "vault-oidc": (False, "Vault OIDC evidence is absent or unreadable"),
        }
    sso = value.get("sso")
    current = (
        isinstance(fixture, str) and bool(fixture)
        and value.get("fixture") == fixture
        and isinstance(sso, dict)
        and sso.get("schema") == 1
        and sso.get("status") == "PASS"
        and sso.get("fixture") == fixture
        and isinstance(attempt_id, str) and re.fullmatch(r"[0-9a-f]{32}", attempt_id) is not None
        and sso.get("attempt_id") == attempt_id
        and isinstance(source, str) and re.fullmatch(r"[0-9a-f]{64}", source) is not None
        and sso.get("source_fingerprint") == source
        and sso.get("identities_cleaned") is True
    )
    g = sso.get("gitlab_sso") if isinstance(sso, dict) else None
    v = sso.get("vault_oidc") if isinstance(sso, dict) else None
    gitlab_ok = (
        current
        and isinstance(g, dict)
        and all(g.get(k) is True for k in (
            "allowed_logged_in",
            "repo_created",
            "file_committed",
            "file_verified",
            "denied_blocked",
            "denied_unauthenticated",
            "project_cleaned",
        ))
    )
    vault_ok = (
        current
        and isinstance(v, dict)
        and all(v.get(k) is True for k in (
            "default_role_used",
            "port_443_callback_used",
            "token_issued",
            "token_revoked",
            "denied_blocked",
        ))
        and v.get("lookup_self_status") == 200
        and isinstance(v.get("policies"), list)
        and v.get("policies") == ["default"]
    )
    return {
        "gitlab-sso": (
            gitlab_ok,
            "GitLab Authentik OmniAuth login, repo/file creation, and denial verified"
            if gitlab_ok else "GitLab SSO evidence is failed, stale, or bound to another source/fixture",
        ),
        "vault-oidc": (
            vault_ok,
            "Vault port-443 OIDC default-role login, least-privilege default policy, and denial verified"
            if vault_ok else "Vault OIDC evidence is failed, stale, or bound to another source/fixture",
        ),
    }


def verify_seed_evidence(value, source, fixture):
    if not isinstance(value, dict):
        return False, "seed source evidence is absent or unreadable"
    evidence = value.get("evidence")
    commit = evidence.get("main_sha") if isinstance(evidence, dict) else None
    passed = (
        isinstance(evidence, dict) and evidence.get("schema") == 1
        and evidence.get("status") == "PASS"
        and evidence.get("source_fingerprint") == source
        and value.get("manifest_source") == source
        and value.get("fixture") == fixture
        and isinstance(commit, str) and re.fullmatch(r"[0-9a-f]{40,64}", commit)
        and isinstance(evidence.get("matched_files"), int) and evidence["matched_files"] >= 25
    )
    return passed, f"seed files compared against synchronized source at {commit}" if passed else "seed source evidence is failed, stale, or bound to another source/fixture"


def verify_lifecycle_evidence(value, source, fixture):
    if not isinstance(value, dict):
        return {"authentik-login": (False, "installed Authentik evidence is absent or unreadable"),
                "full-resume": (False, "full-resume evidence is absent or unreadable")}
    checkpoint = value.get("checkpoint")
    auth, resume = value.get("authentik"), value.get("resume")
    outcomes = auth.get("outcomes") if isinstance(auth, dict) else None
    auth_outcomes_valid = isinstance(outcomes, dict)
    current_fixture = value.get("fixture") == fixture
    checkpoint_bound = (isinstance(checkpoint, dict)
                        and type(checkpoint.get("deploy_pipeline")) is int and checkpoint["deploy_pipeline"] > 0
                        and isinstance(checkpoint.get("deploy_pipeline_sha"), str)
                        and re.fullmatch(r"[0-9a-f]{7,64}", checkpoint["deploy_pipeline_sha"])
                        and isinstance(checkpoint.get("deploy_head_sha"), str)
                        and re.fullmatch(r"[0-9a-f]{7,64}", checkpoint["deploy_head_sha"])
                        and type(checkpoint.get("removal_pipeline")) is int and checkpoint["removal_pipeline"] > 0
                        and isinstance(checkpoint.get("removal_pipeline_sha"), str)
                        and re.fullmatch(r"[0-9a-f]{7,64}", checkpoint["removal_pipeline_sha"])
                        and checkpoint.get("deploy_verified") is True
                        and checkpoint.get("no_change_verified") is True
                        and checkpoint.get("removal_verified") is True
                        and checkpoint.get("removal_rerun_verified") is True)
    auth_ok = (current_fixture and checkpoint_bound and isinstance(auth, dict)
               and auth.get("schema") == 1 and auth.get("test") == "installed-authentik-allowed-denied-login"
               and auth.get("status") == "PASS" and auth.get("source_fingerprint") == source
               and auth.get("pipeline_id") == checkpoint.get("deploy_pipeline")
               and auth.get("pipeline_sha") == checkpoint.get("deploy_pipeline_sha")
               and auth.get("source_sha") == checkpoint.get("deploy_pipeline_sha")
               and auth.get("merge_head_sha") == checkpoint.get("deploy_head_sha")
               and checkpoint.get("authentik_login_verified") is True
               and checkpoint.get("authentik_login_source_fingerprint") == source
               and checkpoint.get("authentik_login_pipeline_id") == checkpoint.get("deploy_pipeline")
               and checkpoint.get("authentik_login_pipeline_sha") == checkpoint.get("deploy_pipeline_sha")
               and checkpoint.get("authentik_login_head_sha") == checkpoint.get("deploy_head_sha")
               and auth.get("identities_cleaned") is True
               and auth_outcomes_valid
               and outcomes.get("allowed_http_status") == 200
               and outcomes.get("allowed_reached_application") is True
               and outcomes.get("denied_forbidden") is True
               and (
                   outcomes.get("denied_http_status") == 403
                   or (
                       outcomes.get("denied_enforced_by") == "authentik-policy"
                       and outcomes.get("denied_http_status") in (200, 403)
                       and outcomes.get("denied_app_redirect_status") == 302
                   )
               ))
    resume_ok = (current_fixture and checkpoint_bound and isinstance(resume, dict)
                 and resume.get("schema") == 1 and resume.get("status") == "PASS"
                 and resume.get("source_fingerprint") == source
                 and resume.get("deploy_sha") == checkpoint.get("deploy_pipeline_sha")
                 and checkpoint.get("full_resume_verified") is True
                 and checkpoint.get("full_resume_source_fingerprint") == source
                 and checkpoint.get("full_resume_pipeline_sha") == checkpoint.get("deploy_pipeline_sha")
                 and resume.get("interrupted_pipeline_sha") == checkpoint.get("deploy_pipeline_sha")
                 and resume.get("retry_pipeline_sha") == checkpoint.get("deploy_pipeline_sha")
                 and resume.get("state_preserved") is True and resume.get("secrets_preserved") is True
                 and resume.get("cancel_observed") is True
                 and type(resume.get("interrupted_pipeline_id")) is int and resume["interrupted_pipeline_id"] > 0
                 and type(resume.get("retry_pipeline_id")) is int and resume["retry_pipeline_id"] > 0
                 and resume.get("retry_pipeline_id") != resume.get("interrupted_pipeline_id")
                 and resume.get("interrupted_pipeline_status") in {"canceled", "failed"}
                 and isinstance(resume.get("states_compared"), int) and resume["states_compared"] > 0)
    return {
        "authentik-login": (auth_ok, "installed Authentik allowed/denied evidence matches the active deploy pipeline" if auth_ok else "installed Authentik evidence is failed, stale, or bound to another source/fixture/deploy"),
        "full-resume": (resume_ok, "interruption and recovery evidence matches the active deploy commit" if resume_ok else "full-resume evidence is failed, stale, or bound to another source/fixture/deploy"),
    }


def standup(runner, files):
    if not runner.task("integration-prerequisites", "doctor-integration", 120):
        return False
    if not runner.task("mocks", "mocks-up", 900):
        return False
    # Never call vm-down here: it deletes the snapshot. Refuse to overwrite it.
    pid = Path(tempfile.gettempdir()) / "bootstrap-home-infra-test-vm.pid"
    if pid.exists():
        value = int(pid.read_text().strip())
        if value <= 1:
            raise RuntimeError("invalid disposable VM PID file")
        try:
            os.kill(value, 0)
        except ProcessLookupError:
            pid.unlink()  # Only a positively dead PID; never kill an unknown process.
    fresh_install_candidate = bool(runner.state.get("fresh_install_candidate"))
    if not pid.exists():
        recipe = "vm-resume" if (ROOT / "test/images/run-snapshot.qcow2").exists() else "vm-up"
        if not runner.task("vm", recipe, 180):
            return False
        if recipe == "vm-up":
            fresh_install_candidate = True
            runner.state["fresh_install_candidate"] = True
            write_json(OUT / "state.json", runner.state)
    if not runner.guest("identity", "true", 40) or not sync_source(runner, files):
        return False
    setup_fp = toolchain_setup_fingerprint()
    arch = guest_arch(runner)
    cache_restored = restore_toolchain_cache(runner, arch, setup_fp) if arch else False
    command = f"cd {dev.GUEST_ROOT} && bash scripts/test-gitops-guest-bootstrap.sh"
    if not runner.guest("bootstrap", command, 10820):
        return False
    if arch and not cache_restored:
        export_toolchain_cache(runner, arch, setup_fp)
    if not probe(runner, completed_bootstrap=True):
        return False
    if fresh_install_candidate:
        runner.record("fresh-install", "PASS", "full bootstrap completed on the guest created from the ARM64 base image")
    return True


def verify(runner):
    # Capture the prior result before invalidating acceptance gates. A completed
    # run starts a new lifecycle; an unfinished checkpoint remains resumable.
    previous_lifecycle_pass = runner.state["gates"].get("merge-lifecycle", {}).get("status") == "PASS"
    new_lifecycle = not runner.state.get("acceptance_checkpoint") or previous_lifecycle_pass
    if new_lifecycle:
        runner.state["acceptance_checkpoint"] = f"logs/release-acceptance-{time.time_ns()}.json"
        write_json(OUT / "state.json", runner.state)
    for name in ("seed-source-binding", "gitlab-sso", "vault-oidc", "merge-lifecycle", "authentik-login", "full-resume"):
        runner.record(name, "NOT_RUN", "verification attempt has not collected current evidence")

    if not probe(runner):
        return False
    if not sync_source(runner, source_paths()):
        return False

    # A changed fixture clears the checkpoint in probe(). Start with fresh guest
    # state if that happened; otherwise retain an interrupted lifecycle's path.
    checkpoint = runner.state.get("acceptance_checkpoint")
    if not checkpoint:
        new_lifecycle = True
        runner.state["acceptance_checkpoint"] = f"logs/release-acceptance-{time.time_ns()}.json"
        write_json(OUT / "state.json", runner.state)
        checkpoint = runner.state["acceptance_checkpoint"]
    if new_lifecycle:
        for name in ("authentik-login", "full-resume"):
            if runner.state["gates"].get(name, {}).get("status") != "NOT_RUN":
                runner.record(name, "NOT_RUN", "awaiting evidence from the new acceptance lifecycle")
    fixture = runner.state.get("fixture")
    if not isinstance(fixture, str) or not fixture:
        runner.record("seed-source-binding", "FAIL", "guest fixture identity is missing")
        return False

    # This comparison must run before the acceptance fixture edits main. It
    # proves the GitLab seed matches the source synchronized for this guest.
    runner.record("seed-source-binding", "RUNNING", "comparing seeded GitLab files with synchronized source")
    seed_command = f"cd {dev.GUEST_ROOT} && .venv/bin/python scripts/test-gitops-seed-source.py"
    seed_ran = runner.guest("seed-source-test", seed_command, 180)
    seed_value = guest_json(runner, "seed-source-evidence", SEED_EVIDENCE_READER) if seed_ran else None
    seed_ok, seed_detail = verify_seed_evidence(seed_value, runner.state["source"], fixture)
    runner.record("seed-source-binding", "PASS" if seed_ok else "FAIL",
                  f"{seed_detail}; checkpoint {Path(checkpoint).name}")
    if not seed_ok:
        return False

    runner.record("gitlab-sso", "RUNNING", "verifying live GitLab OmniAuth SSO and repo/file flow")
    runner.record("vault-oidc", "RUNNING", "verifying live Vault port-443 OIDC default-role flow")
    attempt_id = secrets.token_hex(16)
    sso_command = (
        f"cd {dev.GUEST_ROOT} && .venv/bin/python scripts/test-gitops-guest-sso.py"
        " --source-fingerprint " + shlex.quote(runner.state["source"])
        + " --attempt-id " + shlex.quote(attempt_id)
    )
    if not runner.guest("sso-test", sso_command, 300):
        for name in ("gitlab-sso", "vault-oidc"):
            runner.record(name, "FAIL", "SSO verification command failed")
        return False
    sso_value = guest_json(runner, "sso-evidence", SSO_EVIDENCE_READER)
    sso_results = verify_sso_evidence(sso_value, runner.state["source"], fixture, attempt_id)
    for name, (passed, detail) in sso_results.items():
        runner.record(name, "PASS" if passed else "FAIL", detail)
    if not all(passed for passed, _ in sso_results.values()):
        return False

    command = (f"cd {dev.GUEST_ROOT} && .venv/bin/python scripts/test-gitops-guest-merge.py"
               " --source-fingerprint " + shlex.quote(runner.state["source"])
               + " --checkpoint " + shlex.quote(checkpoint))
    lifecycle_ok = runner.guest("merge-lifecycle", command, 14420)
    if not lifecycle_ok:
        for name in ("authentik-login", "full-resume"):
            runner.record(name, "FAIL", "acceptance lifecycle did not complete; no passing evidence collected")
        return False

    # Merge exit status is necessary but not sufficient. Read and bind each
    # generated record to the current fixture, source, and saved checkpoint.
    code = LIFECYCLE_EVIDENCE_READER.replace("CHECKPOINT_PATH", repr(str(Path(dev.GUEST_ROOT) / checkpoint)))
    lifecycle_value = guest_json(runner, "lifecycle-evidence", code)
    evidence_results = verify_lifecycle_evidence(lifecycle_value, runner.state["source"], fixture)
    for name, (passed, detail) in evidence_results.items():
        runner.record(name, "PASS" if passed else "FAIL", detail)
    return all(passed for passed, _ in evidence_results.values())


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)
    for host_cmd in ("status", "source", "standup", "verify"):
        subparsers.add_parser(host_cmd)
    for guest_cmd in ("cache-extract", "cache-export"):
        sub = subparsers.add_parser(guest_cmd)
        sub.add_argument("--guest-root", default=dev.GUEST_ROOT)
    args = parser.parse_args(argv)
    os.umask(0o077)
    if args.command == "cache-extract":
        extract_toolchain_cache_stream(args.guest_root, sys.stdin.buffer)
        return 0
    if args.command == "cache-export":
        export_toolchain_cache_stream(args.guest_root, sys.stdout.buffer)
        return 0
    with locked():
        files = source_paths()
        state = load_state(OUT / "state.json", fingerprint(files))
        runner = Runner(state)
        pending = verdict(state)
        pending.update(ready=False, command=args.command, command_passed=False, running=True)
        write_json(OUT / "result.json", pending)
        action_ok = True
        if args.command == "source":
            for name, task, budget in (("doctor", "doctor", 120),
                                       ("fixture-tests", "test-release-check", 120),
                                       ("source", "lint-all", 3600),
                                       ("generated", "test-gitops-generated", 1800),
                                       ("gateway", "test-gitops-access", 360)):
                if not runner.task(name, task, budget):
                    action_ok = False
                    break
        elif args.command == "standup":
            action_ok = standup(runner, files)
        elif args.command == "verify":
            action_ok = verify(runner)
        else:
            action_ok = probe(runner)
        if fingerprint(source_paths()) != state["source"]:
            for check in state["gates"].values():
                if check["status"] == "PASS":
                    check.update(status="STALE", detail="source changed while this command was running; rerun")
            write_json(OUT / "state.json", state)
            action_ok = False
        report = verdict(state)
        report["command"] = args.command
        report["command_passed"] = action_ok
        write_json(OUT / "result.json", report)
        print("\nREADY: " + ("YES" if report["ready"] else "NO"))
        for name, check in report["checks"].items():
            print(f"{check['status']:12} {name}: {check['detail']}")
        print("Result: logs/release-check/result.json")
        # status answers overall readiness; actions answer whether that action
        # passed. JSON always exposes both so CI cannot mistake a partial pass.
        return 0 if (report["ready"] if args.command == "status" else action_ok) else 1


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        print(f"ERROR: release runner could not complete ({type(error).__name__}); no readiness claim")
        raise SystemExit(2) from None
