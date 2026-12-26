---
name: verify-whatsapp-bridge
description: "Verify the WhatsApp bridge HTTP server, SQLite WAL storage, token auth boundary, and Python MCP read paths end to end on isolated synthetic data and an ephemeral loopback port without touching live accounts or databases. Use whenever changing whatsapp-bridge or whatsapp-mcp-server."
---

# Verify WhatsApp Bridge

Drive the real `whatsapp-bridge` HTTP server and SQLite WAL storage plus the `whatsapp-mcp-server/whatsapp.py` read paths on isolated, synthetic, ephemeral state. Never touch live bridges (`:8080`, `:8081`), live `messages.db`, `whatsapp.db`, `bridge.env`, or `/Users/temp/Library/Application Support/binny-whatsapp/`.

Read [`features/README.md`](./features/README.md) for the maintained feature map before driving individual behaviors.

## Launch

The verification command builds and launches the real `whatsapp-bridge` binary in isolated offline mode (`WHATSAPP_OFFLINE=1`) so it initializes the real SQLite WAL store and HTTP REST server without creating `whatsapp.db` or connecting to WhatsApp servers:

```bash
SCRATCH="$(mktemp -d)"
HOME="$SCRATCH/home" \
WHATSAPP_STORE_DIR="$SCRATCH/store" \
WHATSAPP_PORT=0 \
WHATSAPP_OFFLINE=1 \
BRIDGE_TOKEN="verify-synthetic-token" \
BRIDGE_TOKEN_MODE="enforce" \
"$SCRATCH/whatsapp-bridge" >"$SCRATCH/bridge.log" 2>&1 &
BRIDGE_PID=$!
```

Build the binary with the current revision injected before starting:

```bash
(cd whatsapp-bridge && CGO_ENABLED=1 go build -ldflags "-X main.buildCommit=$(git rev-parse --short HEAD)" -o "$SCRATCH/whatsapp-bridge" .)
```

Ready means both:
1. `$SCRATCH/bridge.log` emits `REST API server listening on http://127.0.0.1:<port>` (never a fixed port, never a fixed sleep).
2. `GET http://127.0.0.1:<port>/api/status` returns HTTP `200` with JSON containing `"commit"` matching the built revision and `"connected": false`.

Tear down only the PID you started: `kill -TERM "$BRIDGE_PID" && wait "$BRIDGE_PID"`.

## Doctor

Read-only check to confirm the isolated instance is ours and worth driving:

1. Process `$BRIDGE_PID` is alive (`kill -0 "$BRIDGE_PID"`).
2. Bound URL is on loopback (`127.0.0.1:<ephemeral-port>`, never `:8080` or `:8081`).
3. `GET /api/status` returns HTTP `200` with `"commit"` equal to the expected build commit and `"ok": false, "connected": false, "logged_in": false`.
4. `$WHATSAPP_STORE_DIR/messages.db` exists, `PRAGMA journal_mode` is `wal`, `PRAGMA foreign_keys` can be enabled cleanly, and `$WHATSAPP_STORE_DIR/whatsapp.db` does **not** exist.
5. `WHATSAPP_MESSAGES_DB_PATH` and `WHATSAPP_BRIDGE_ENV` point inside `$SCRATCH`, never at the repo `whatsapp-bridge/store/messages.db` or `~/.config/whatsapp-bridge/bridge.env`.

## Drive

Run the single executable verification entry point (no required subcommands):

```bash
.cursor/skills/verify-whatsapp-bridge/scripts/verify
```

To direct evidence to a specific directory (for example in CI):

```bash
WHATSAPP_VERIFY_EVIDENCE_DIR=/tmp/whatsapp-verify-evidence .cursor/skills/verify-whatsapp-bridge/scripts/verify
```

The command runs:
1. Isolation and dependency preflight (unsets inherited HTTP proxy vars, checks that a Python 3 interpreter with the real `requests` package is available via `WHATSAPP_VERIFY_PYTHON`, `whatsapp-mcp-server/.venv/bin/python`, or PATH, and refuses to start if isolation checks fail).
2. Real `whatsapp-bridge` binary build with `-ldflags "-X main.buildCommit=..."` and launch on `127.0.0.1:0` with `WHATSAPP_OFFLINE=1`.
3. Doctor readiness check on `/api/status` and `messages.db` WAL pragmas.
4. End-to-end Python `unittest` suite ([`scripts/verify_e2e.py`](./scripts/verify_e2e.py)) driving all mapped features in [`features/README.md`](./features/README.md) against the live loopback bridge and `whatsapp-mcp-server/whatsapp.py`.
5. Go WAL/busy-retry/contact-storage/server race verification (`go test -count=1 -race -json` over the 10 required tests including `TestStoreMessageRetriesRealSQLiteBusy` and `TestHandleMessageAndHistorySyncStoreContacts`).
6. Fail-closed verification of native JUnit XML reports (every required Go and Python test passed, zero failures/errors/skips/xfails/xpasses), clean bridge shutdown (non-zero exit or early crash fails), and evidence persistence.

## Evidence

Artifacts are written to `.verify-evidence/<run-id>/` (gitignored) or `$WHATSAPP_VERIFY_EVIDENCE_DIR`, and survive cleanup:

- `revision.txt`: git HEAD SHA and build commit injected into the binary.
- `bridge.log`: full stdout/stderr of the isolated `whatsapp-bridge` process.
- `status.json`: captured `GET /api/status` response body from the running instance.
- `db-pragmas.txt`: `journal_mode`, table schema, and isolation path check from the synthetic `messages.db`.
- `e2e-unittest.txt` and `e2e-junit.xml`: native Python `unittest` text report and JUnit XML report.
- `go-wal-test.txt` and `go-wal-junit.xml`: native Go `go test -v` output and JUnit XML report for WAL/busy-retry/server checks.

Proof standards:
- Exercise the real HTTP server over loopback TCP and read stored state back through both bridge endpoints and `whatsapp-mcp-server/whatsapp.py`.
- Assert positively on every mapped scenario; no conditional skips.
- Fail closed: exit `0` only if every required test ran and passed, `skipped == 0`, the started bridge PID exited cleanly, and all evidence files exist after cleanup.

## Cleanup

Cleanup runs in a `trap` on normal exit and error:
1. Sends `SIGTERM` to the exact `$BRIDGE_PID` started by this run (never `pkill` or `killall`), waits up to 5 s, escalates to `SIGKILL` only for that PID if still alive, and fails the run if the PID cannot be reaped.
2. Copies `bridge.log` into the evidence directory before removing `$SCRATCH`.
3. Removes `$SCRATCH` (temporary binary, synthetic `HOME`, synthetic `messages.db`).
4. Never deletes the evidence directory, and verifies the required evidence files still exist after `$SCRATCH` is removed.

## Helpers

- [`.cursor/skills/verify-whatsapp-bridge/scripts/verify`](./scripts/verify): executable single-command verification entry point (no required arguments).
- [`.cursor/skills/verify-whatsapp-bridge/scripts/verify_e2e.py`](./scripts/verify_e2e.py): Python `unittest` suite driven by `scripts/verify` against the running bridge and `whatsapp-mcp-server/whatsapp.py`.
