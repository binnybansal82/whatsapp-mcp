# Status and token auth boundary

The bridge exposes an unauthenticated liveness endpoint (`GET /api/status`) that reports connection state and the build commit, while requiring a valid `BRIDGE_TOKEN` header on all mutating/protected endpoints when `BRIDGE_TOKEN` is configured.

## Sub-features

- `status-commit`: `GET /api/status` returns HTTP `200`, `Content-Type: application/json`, and keys `ok`, `connected`, `logged_in`, `jid`, and `commit` matching `-ldflags "-X main.buildCommit=..."`.
- `auth-reject-unauth`: Protected endpoints (`/api/send`, `/api/download`, `/api/refetch-caption`, `/api/backfill-vcard`) reject missing, wrong, or wrong-header tokens with HTTP `401` and `{"success":false,"message":"unauthorized"}`.
- `auth-accept-valid`: Protected endpoints accept both `X-Bridge-Token` and `X-Inbox-Live-Token` matching `BRIDGE_TOKEN` and proceed past auth to handler validation.
- `auth-python-headers`: `whatsapp._bridge_headers()` reads `BRIDGE_TOKEN` from the isolated env or synthetic `WHATSAPP_BRIDGE_ENV` file without touching `~/.config/whatsapp-bridge/bridge.env`.

## How to get to it (user POV)

- Watchdog and operators call `GET http://127.0.0.1:<port>/api/status` without auth headers.
- MCP server (`whatsapp-mcp-server/whatsapp.py`) and helper scripts call `POST /api/send`, `POST /api/download`, `POST /api/refetch-caption`, and `POST /api/backfill-vcard` with `X-Bridge-Token` or `X-Inbox-Live-Token`.

## Driving it with the verification harness

Preconditions: Isolated offline bridge running on `127.0.0.1:<port>` with `BRIDGE_TOKEN` set, `BRIDGE_TOKEN_MODE=enforce`, and `buildCommit` injected at build time.

- **Check status and commit**: `GET http://127.0.0.1:<port>/api/status` with no token header -> HTTP `200`, JSON has `ok: false`, `connected: false`, `logged_in: false`, `jid: ""`, and `commit` equal to the built revision.
- **Reject missing/wrong token**: `POST /api/send`, `/api/download`, `/api/refetch-caption`, and `/api/backfill-vcard` with no header, wrong `X-Bridge-Token`, and `X-Other: <valid-token>` -> HTTP `401` with `{"success": false, "message": "unauthorized"}`.
- **Accept valid headers**: `POST /api/send` (invalid empty body) with `X-Bridge-Token: <token>` and `X-Inbox-Live-Token: <token>` -> passes auth and returns HTTP `400` (`Recipient is required`) rather than `401`.
- **Check Python header loader**: Call `whatsapp._bridge_headers()` with synthetic `BRIDGE_TOKEN` and with `BRIDGE_TOKEN` unset plus a synthetic `WHATSAPP_BRIDGE_ENV` file -> returns `{"X-Bridge-Token": "<synthetic-token>"}`.

## Gotchas

- `BRIDGE_TOKEN` is read once at bridge process startup in `auth.go`; changing the env var after launch does not change enforcement.
- If `BRIDGE_TOKEN_MODE=warn`, unauthenticated requests are logged and allowed; verification must explicitly set `BRIDGE_TOKEN_MODE=enforce`.
- Never point `WHATSAPP_BRIDGE_ENV` or `HOME` at the real user home directory, or `_bridge_headers()` could load a real token.
