# Fresh release attempt — 2026-10-19

The scoped `release-standup` task was started against the required fresh
disposable guest using the approved helper. The helper log is
`/tmp/bootstrap-dev-op5bp9cj.log`; its release runner log is
`logs/release-check/1792435928108223000-*`.

- Integration prerequisites, mocks, VM startup, guest identity, source sync,
  source checks, fixture tests, generated-project checks, and gateway checks
  passed.
- Bootstrap stopped during guest `dev-setup`. Hermit's attempt to download the
  pinned Python 3.12.3 ARM64 archive from GitHub had its TLS connection reset.
  `uv venv` then could not inspect `bin/python3`, and `dev-setup` exited 2.
- Fresh-install and merge lifecycle gates did not run. The acceptance result
  remains `READY: NO`; this attempt does not prove a complete fresh lifecycle.
- A subsequent read-only `release-status` attempt failed because the guest
  checkout's `.venv/bin/python` was not created after `dev-setup` stopped.
- One focused retry on the same fresh VM passed prerequisites, mocks, guest
  identity, and sync, then stopped at the same `dev-setup` step. Hermit's
  request for
  `github.com/indygreg/python-build-standalone/releases/download/20240415/`
  ended with `unexpected EOF` while fetching the same pinned CPython archive.
  The second attempt also exited 2; no further retry was started.
- The guest is disposable and was created for this fresh attempt. The preserved
  recovered disk from the prior run was not accessed.

No credential values, API responses, or private state contents are recorded.
