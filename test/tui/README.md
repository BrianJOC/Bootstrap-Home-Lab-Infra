# Disposable terminal verification

Use a clean build, the repository's test key, a running ARM64 QEMU fixture
and the local Pebble and Cloudflare mocks. Require the source gates to pass
before accepting results. Keep any evidence redacted and private under
`/tmp`. Neither these checks nor replayed Go events certify hardware.

```sh
bin/python -m unittest discover -s test/tui -p 'test_*.py'
bin/just lint-all
bin/just test-release-check
scripts/dev-doctor.sh integration
bin/just build
bin/just mocks-up
```

## Host smoke test

Use an existing disposable guest or start a fresh one as described below.
First verify that the [scoped helper](../../docs/development-permissions.md)
can reach the guest with strict OpenSSH trust. Resolve any discrepancy
independently. Preserve existing pins.

```sh
bin/python scripts/dev-authorized.py guest 'hostname'
bin/python test/tui/verify.py --disposable
```

The verifier uses an installed `tmux` to read rendered terminal cells. It
runs the real CLI in private temporary directories with synthetic inputs and
compares the SSH decision against the guest's ECDSA public key. It accepts
no target override. Expect seven results in order on `127.0.0.1:2222`.

1. Cancel a draft before writes.
2. Fill the overview, select **Check only**, save custom files and decline trust.
3. Start `--stage dns` and decline its preflight before DNS can run.
4. Shrink the decision, then verify it at 80×24, 104×28 and 120×32 before accepting.
5. Reuse the matching pin without input or file rewrites.
6. In another temporary home, submit the wrong replacement target and verify failure.
7. Type the exact target and verify the replacement and successful connection.

A missing screen, missing stage event, unexpected file change or wrong exit
status fails the check. Investigate failures before repeating. The smoke
test installs no services.

## Manual full install, interruption and rerun

1. Start with the VM stopped. Preserve any prior overlay and its recovery
   files [outside the active path](../../docs/experimental-release-check.md#standup-and-retries).
   When `test/images/run-snapshot.qcow2` is absent, use `bin/just vm-up`.
   Run the host checks above. Keep this overlay throughout the drill.
2. Transfer the release runner's allowlisted sources and fixed test key to
   the empty fixture. From the host repository root run the following once.

   ```sh
   bin/python - <<'PY'
   import importlib.util, tempfile
   from pathlib import Path
   spec = importlib.util.spec_from_file_location("release", "scripts/release-check.py")
   release = importlib.util.module_from_spec(spec)
   spec.loader.exec_module(release)
   logs = release.ROOT / "logs"
   logs.mkdir(exist_ok=True)
   release.OUT = Path(tempfile.mkdtemp(dir=logs))
   runner = release.Runner({"gates": {}})
   if not runner.guest("empty", "test ! -e /home/ansible/bootstrap-gitops-test"):
       raise SystemExit("preserve the existing fixture")
   if not release.sync_source(runner, release.source_paths()):
       raise SystemExit("source transfer failed")
   PY
   ```

3. Open a private terminal on the same guest. Use the fixture identity only.

   ```sh
   ssh -t -F /dev/null -p 2222 -i test/keys/test_id_ed25519 -o IdentitiesOnly=yes \
     -o StrictHostKeyChecking=yes -o ClearAllForwardings=yes -o ForwardAgent=no \
     ansible@127.0.0.1
   ```

   Verify `hostname` is `bootstrap-test`, `uname -m` is `aarch64` and the root
   filesystem is `/dev/vda1`. In Bash, prepare a private setup-only copy
   ending before the headless invocation.

   ```sh
   cd ~/bootstrap-gitops-test
   setup=$(mktemp)
   sed -n '/^  exec bin\/bootstrap --headless/q;p' scripts/test-gitops-guest-bootstrap.sh > "$setup"
   printf '\n}\n' >> "$setup"
   less "$setup"
   ```

   Verify that the copy ends immediately after the mock exports, contains
   no bootstrap invocation and defines `main`. Run `source "$setup" && main`
   **once in this shell**. This prepares the guest-local
   controller, synthetic no-backup profile, build and mock exports. Check
   that the Cloudflare base is `http://10.0.2.2:8080`, ACME is
   `https://pebble:14000/dir` and the target is `ansible@127.0.0.1:22`
   with server IP `10.0.2.15`. Stop on any discrepancy.
4. In that shell run the same command for each visit.

   ```sh
   status=0
   bin/bootstrap --config test/gitops-config.yaml --env test/.env || status=$?
   echo "$status"
   ```

   - Choose **C**. Compare the full fingerprint with
     `ssh-keygen -lf /etc/ssh/ssh_host_ecdsa_key.pub` before trusting.
     Expect a successful connection check and no installation.
   - Choose **S**. Toggle details with **D**. At the first pending
     `bootstrap-dns` saved-plan approval press **Ctrl+C** before apply.
     Expect a nonzero interrupted result and no applied DNS state.
   - Choose **S** again to resume. Independently review each protected
     saved plan locally using its displayed command. Stop on unexpected
     changes. Respond to each approval separately. Expect all stages through
     GitOps to finish. Run **S** once more unchanged and check that completed
     work is recognized without new applies.
5. Compare each exit and summary against its `bootstrap.log` stage events
   and `manifest.json`. Check file modes (0600) and compare private hashes
   of the two inputs, `~/.local/share/bootstrap-home-infra/ssh/known_hosts`
   after trust, and `~/gitops-test-vault-init.json` after creation.
   Verify `sudo k3s kubectl get --raw=/readyz` and the installed
   `/usr/local/sbin/bootstrap-gitops-host` independently. Keep pins, state
   and recovery material. Record incomplete steps explicitly and separate
   live observations from offline tests. Inspect `git diff --name-only main`
   and `git status --short` before committing. Exclude logs, recordings,
   screenshots, private reviews, factory state and secrets.
