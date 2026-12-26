# WhatsApp Bridge verification map

This directory is the maintained source for verifying the user-facing behavior of `whatsapp-bridge` and `whatsapp-mcp-server` without connecting to a live WhatsApp account. Read this index before driving the bridge, then use the matching feature file as the recipe.

## Baseline preconditions

- Build `whatsapp-bridge` with `-ldflags "-X main.buildCommit=<commit>"` into a fresh scratch directory.
- Launch the binary with `WHATSAPP_OFFLINE=1`, `WHATSAPP_PORT=0`, `WHATSAPP_STORE_DIR="$SCRATCH/store"`, `HOME="$SCRATCH/home"`, `BRIDGE_TOKEN="<synthetic-token>"`, and `BRIDGE_TOKEN_MODE="enforce"`.
- Confirm the server logs `REST API server listening on http://127.0.0.1:<port>` on an ephemeral loopback port (never `:8080` or `:8081`).
- Point `WHATSAPP_MESSAGES_DB_PATH="$SCRATCH/store/messages.db"`, `WHATSAPP_API_BASE_URL="http://127.0.0.1:<port>/api"`, and `WHATSAPP_BRIDGE_ENV="$SCRATCH/bridge.env"` before importing `whatsapp-mcp-server/whatsapp.py`.
- Confirm `$SCRATCH/store/whatsapp.db` is never created and no live account or live database path is referenced.

## Driving conventions

- Start every recipe from the isolated baseline instance started by the current run.
- Use condition waits (log line + `/api/status` poll), never fixed sleeps for assertions.
- Exercise the real HTTP server over `127.0.0.1:<port>` and verify persisted state via a separate SQLite read and through `whatsapp-mcp-server/whatsapp.py`.
- Tear down only the PID started by the run; never kill by process name and never delete the evidence directory.

## Proof and skip reporting

- Record the native test runner output and JUnit XML report alongside `bridge.log`, `status.json`, `db-pragmas.txt`, and `revision.txt`.
- Every mapped scenario must assert positively with zero skipped checks.
- Any skipped, errored, failed, or missing check, or missing evidence after cleanup, exits non-zero (fail-closed).

## Feature entry contract

Each feature file starts with an H1 title and one paragraph describing the user-visible behavior. It then uses exactly four H2 sections in this order:

1. `Sub-features` lists short IDs with one line for each behavior.
2. `How to get to it (user POV)` lists every user entry point.
3. `Driving it with the verification harness` starts with `Preconditions:` and uses labeled bullets pairing each action with an exact command/call and observable result.
4. `Gotchas` lists traps that can waste or invalidate a verification run.

## Features

- [Status and token auth boundary](./status-and-auth.md) covers `GET /api/status` including `commit` and `BRIDGE_TOKEN` enforcement across protected endpoints.
- [SQLite WAL concurrency and busy retry](./sqlite-wal-concurrency.md) covers WAL mode initialization, concurrent reads and writes, and busy-lock retry.
- [Storage and MCP read paths](./storage-and-mcp-reads.md) covers synthetic chat, message, contact, cached media, and vCard storage read back through bridge endpoints and `whatsapp-mcp-server/whatsapp.py`.
- [Locked-chat exclusion](./locked-chat-exclusion.md) covers excluding `chats.locked = 1` from bridge `/api/backfill-vcard` and Python MCP broad queries while documenting current direct-lookup behavior.
