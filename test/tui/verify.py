"""Real terminal smoke test. Only the repository's disposable ARM64 guest."""

import argparse
import base64
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import secrets
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = Path(__file__).resolve().parents[2]
BOOTSTRAP = ROOT / "bin/bootstrap"
TARGET = "127.0.0.1:2222"
PIN = Path(".local/share/bootstrap-home-infra/ssh/known_hosts")
CHECK = "config-collection"


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def fingerprint(key):
    digest = hashlib.sha256(base64.b64decode(key.split()[1], validate=True)).digest()
    return "SHA256:" + base64.b64encode(digest).decode().rstrip("=")


def guest_key():
    # dev-authorized also enforces the pinned SSH identity, user and hostname.
    key = subprocess.check_output([
        sys.executable, ROOT / "scripts/dev-authorized.py", "guest",
        'test "$(uname -m)" = aarch64 && test "$(findmnt -n -o SOURCE /)" = /dev/vda1 '
        '&& cat /etc/ssh/ssh_host_ecdsa_key.pub',
    ], text=True, timeout=20)
    require(key.startswith("ecdsa-sha2-nistp256 "), "unexpected guest key")
    return " ".join(key.split()[:2])


def check_first(screen, expected):
    rows = [" ".join(line.split()) for line in screen.splitlines()]
    for field in (f'Target "{TARGET}"', f"Address {TARGET}", "Algorithm ecdsa-sha2-nistp256",
                  "Fingerprint " + expected, "Trust and remember? [y/N]"):
        require(rows.count(field) == 1, "incomplete or unexpected SSH decision: " + field)
    require(any(row.startswith("Y Accept N / Enter Decline Esc Cancel") for row in rows),
            "missing decision controls")


def check_stages(events, outcome):
    last = "stage complete" if outcome == "succeeded" else "stage failed"
    wanted = [] if outcome == "cancelled" else [("stage started", CHECK), (last, CHECK)]
    actual = [(e["msg"], e["stage"]) for e in events if "stage" in e]
    require(actual == wanted, "unexpected stage history")


class Terminal:
    def __init__(self, work, home, credentials):
        self.work = work
        self.credentials = credentials
        self.env = dict(HOME=str(home), SHELL="/bin/sh", PATH="/usr/bin:/bin",
                        TERM="xterm-256color", LANG="en_US.UTF-8",
                        CLOUDFLARE_API_BASE_URL="http://127.0.0.1:8080",
                        ACME_SERVER_URL="https://127.0.0.1:14000/dir")
        self.server = [shutil.which("tmux"), "-u", "-f", "/dev/null", "-S", str(work / "socket")]

    def tmux(self, *args):
        return subprocess.check_output([*self.server, *args], env=self.env, text=True, timeout=5)

    def send(self, *keys):
        self.tmux("send-keys", *keys)

    def redacted(self, text):
        require(not any(s in text for s in self.credentials), "synthetic credential leaked")

    def wait(self, *labels):
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            screen = self.tmux("capture-pane", "-p", "-J")
            self.redacted(screen)
            if all(label in screen for label in labels):
                return screen
            if "[exit " in screen:
                break
            time.sleep(0.05)
        raise AssertionError(f"missing terminal text {labels}")

    def edit(self, label, value, confirm=False):
        self.wait("› " + label, "Enter  Edit")
        self.send("Enter", "C-u")
        self.wait("Save field")
        self.send("-l", value)
        if value in self.credentials:
            self.wait("*" * len(value))
        self.send("Enter")
        if confirm:
            self.wait("Confirm " + label)
            self.send("-l", value)
            self.send("Enter")

    def decisions(self):
        self.wait("[y/N]")
        self.tmux("resize-window", "-x", "70", "-y", "20")
        small = self.wait("Enlarge terminal", "Esc  Cancel")
        require("Y  Accept" not in small, "approval offered while obscured")
        for width, height in [(80, 24), (104, 28), (120, 32)]:
            self.tmux("resize-window", "-x", str(width), "-y", str(height))
            yield self.wait("[y/N]", "N / Enter  Decline", "─" * (width - 4))

    def finish(self, scope, outcome):
        ok = outcome in ("succeeded", "cancelled")
        screen = self.wait(f"[exit {0 if ok else 1}]")
        target = "(target unset)" if outcome == "cancelled" else TARGET
        require(f"{scope} · {target} · {outcome}" in screen, "wrong shell result")
        if not ok:
            require("at config-collection" in screen and "Verify the SSH" in screen, "missing advice")
        log, = self.work.glob("logs/*/bootstrap.log")
        require(str(log) in screen, "missing log path")
        data = log.read_text()
        self.redacted(data)
        check_stages([json.loads(line) for line in data.splitlines()], outcome)
        manifest = log.with_name("manifest.json")
        if outcome == "succeeded":
            doc = json.loads(manifest.read_text())
            require(doc["target_host"] == TARGET and doc["arch"] == "aarch64", "wrong guest")
        else:
            require(not manifest.exists(), "unexpected completed preflight")
        print(f"{scope} · {outcome} · shell, log and manifest checked")


@contextmanager
def terminal(base, home, credentials, *flags):
    # Separate working directories avoid sharing a log when two runs start in one second.
    work = Path(tempfile.mkdtemp(dir=base))
    term = Terminal(work, home, credentials)
    command = shlex.join([str(BOOTSTRAP), "--config", str(base / "lab.yaml"),
                          "--env", str(base / "lab.env"), *flags])
    term.tmux("new-session", "-d", "-c", str(work), "-x", "120", "-y", "32",
              command + '; printf "\\n[exit %s]\\n" "$?"; sleep 60')
    try:
        yield term
        require(not (work / "config.yaml").exists() and not (work / ".env").exists(),
                "wrote default files instead of custom paths")
    finally:
        term.tmux("kill-server")


def verify(base):
    require(BOOTSTRAP.is_file(), "run bin/just build first")
    require(shutil.which("tmux"), "tmux required for terminal verification")
    key = ROOT / "test/keys/test_id_ed25519"
    require(key.is_file() and not key.is_symlink(), "missing disposable test key")
    host = guest_key()
    expected = fingerprint(host)
    home = base / "home"
    home.mkdir()
    pin = home / PIN
    config, env = base / "lab.yaml", base / "lab.env"
    credentials = [secrets.token_hex(16) for _ in range(3)]

    with terminal(base, home, credentials, "--wizard") as t:
        t.edit("Server", TARGET)
        t.wait("› SSH key")
        t.send("q")
        t.finish("Full bootstrap", "cancelled")
    require(not any(p.exists() for p in (config, env, pin)), "cancel persisted draft or trust")

    with terminal(base, home, credentials) as t:
        t.edit("Server", TARGET)
        t.wait("› SSH key")
        t.send("Up")
        t.edit("SSH user", "ansible")
        t.edit("SSH key", str(key))
        t.edit("Lab subnet", "10.99.0.0/24")
        t.edit("Domain", "lab.test")
        t.edit("Admin email", "test@lab.test")
        t.edit("Zone ID", "test-zone-id-placeholder")
        t.edit("DNS token", credentials[0])
        t.edit("Recovery password", credentials[1], confirm=True)
        t.edit("Admin password", credentials[2], confirm=True)
        t.wait("C  Check only", f"ansible@{TARGET}", str(config), str(env), "Installs no services")
        require(not any(p.exists() for p in (config, env, pin)), "premature write")
        t.send("c")
        check_first(t.wait("[y/N]"), expected)
        t.send("n")
        t.finish("Connection check", "declined")
        t.redacted(config.read_text())
    require(not pin.exists(), "pinned rejected identity")
    fields = ["CF_DNS_API_TOKEN", "CONTROLLER_RECOVERY_PASSWORD", "BOOTSTRAP_ADMIN_PASSWORD"]
    values = dict(row.split("=", 1) for row in env.read_text().splitlines())
    for name, value in zip(fields, credentials):
        require(values[name].strip('"') == value, "wrong protected value for " + name)

    def saved():
        for path in (config, env):
            require(path.stat().st_mode & 0o777 == 0o600, "unprotected settings")
        return [(p.read_bytes(), p.stat().st_ino, p.stat().st_mtime_ns) for p in (config, env)]

    initial = saved()
    with terminal(base, home, credentials, "--stage", "dns") as t:
        t.wait("S  Start Stage · dns", "config-collection → dns", f"ansible@{TARGET}")
        t.send("s")
        check_first(t.wait("[y/N]"), expected)
        t.send("Enter")
        t.finish("Stage dns", "declined")
    require(not pin.exists(), "default approval pinned unknown key")

    with terminal(base, home, credentials, "--stage", CHECK) as t:
        t.wait("S  Start Connection check", "Unchanged", f"ansible@{TARGET}")
        t.send("s")
        for screen in t.decisions():
            check_first(screen, expected)
            require(not pin.exists(), "pinned during resize")
        t.send("y")
        t.finish("Connection check", "succeeded")
    line = f"[127.0.0.1]:2222 {host}\n"
    require(pin.read_text() == line and pin.stat().st_mode & 0o777 == 0o600, "wrong pin")
    before = pin.stat().st_mtime_ns
    with terminal(base, home, credentials, "--stage", CHECK, "--wizard") as t:
        t.wait("S  Start Connection check", "Unchanged", f"ansible@{TARGET}")
        t.send("s")
        t.finish("Connection check", "succeeded")
    require(pin.read_text() == line and pin.stat().st_mtime_ns == before, "matching pin changed")

    # Seed a *different* home with a stale public key. Never change the guest or prior pin.
    other = base / "other"
    stale = other / PIN
    stale.parent.mkdir(parents=True, mode=0o700)
    old = key.with_suffix(".pub").read_text().strip()
    original = f"[127.0.0.1]:2222 {old}\n"
    stale.write_text(original)
    stale.chmod(0o600)
    for typed, outcome in [("wrong", "failed"), (TARGET, "succeeded")]:
        with terminal(base, other, credentials, "--stage", CHECK) as t:
            t.wait("S  Start Connection check", f"ansible@{TARGET}")
            t.send("s")
            question = (f"SSH HOST KEY CHANGED from {fingerprint(old)} to {expected}. "
                        f"Did you intentionally reinstall or replace {TARGET}? [y/N]")
            for screen in t.decisions():
                require("".join(question.split()) in "".join(screen.split()), "incomplete warning")
            t.send("y")
            t.wait("Type the target exactly to replace its pinned SSH key: " + TARGET)
            require(stale.read_text() == original, "replaced without typed confirmation")
            t.send("-l", typed)
            t.send("Enter")
            t.finish("Connection check", outcome)
        require(stale.read_text() == (line if typed == TARGET else original), "wrong replacement")
    require(saved() == initial, "saved settings rewritten")
    print("Verified first and changed keys at 80×24, 104×28 and 120×32. Saved files unchanged.")


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--disposable", action="store_true", required=True)
    parser.parse_args()
    with tempfile.TemporaryDirectory(dir="/tmp") as directory:
        verify(Path(directory).resolve())


if __name__ == "__main__":
    main()
