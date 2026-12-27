# Graceful shutdown and signal handling

Receiving `SIGINT` or `SIGTERM` shuts down the bridge in a coordinated order within a 5 s drain budget (`defaultShutdownTimeout`), stopping new HTTP accepts, draining in-flight requests, cancelling background tasks and pairing QR loops, disconnecting the WhatsApp client, and closing `messages.db` and `whatsapp.db` cleanly.

## Sub-features

- `shutdown-signal-order`: `signal.NotifyContext` on `SIGINT`/`SIGTERM` triggers `shutdownBridge`, which cancels background tasks, drains HTTP listeners up to 5 s (cancelling handler base contexts and force-closing on timeout), waits for background tasks, disconnects WhatsApp, and closes SQLite stores last.
- `shutdown-connection-lifetime`: `connectionLifetime` cancels `ConnectContext` immediately if signalled during startup/pairing, while surviving HTTP drain after `DetachFromStartup()` so in-flight sends can finish cleanly.
- `shutdown-handler-cancellation`: Accepted `/api/send` requests use the bridge-owned `shutdownCtx` rather than caller `r.Context()` (so caller disconnects do not abort recording), while forced shutdown after the drain timeout cancels slow `/api/send`, `/api/download`, and `/api/refetch-caption` handlers promptly.
- `shutdown-pairing-and-history`: `consumePairingQRContext` removes `last-qr.txt` immediately on cancel, and `requestHistorySync` / `handleHistorySyncContext` exit promptly between conversations on shutdown.

## How to get to it (user POV)

- Launchd/keepup or operators send `SIGTERM` or `SIGINT` to stop or restart `whatsapp-bridge`; the process exits `0`, stops listening on its port, and leaves `messages.db` uncorrupted and unlocked.

## Driving it with the verification harness

Preconditions: Isolated offline bridge binary launched on an ephemeral loopback port (`127.0.0.1:0`) with a dedicated synthetic `$SCRATCH/shutdown-store`.

- **Real-process `SIGTERM` shutdown**: Launch isolated offline bridge, wait for `GET /api/status` HTTP `200`, send `SIGTERM` -> process exits `0` within 7 s, subsequent `GET /api/status` fails with connection refused, and a fresh SQLite connection to `$SCRATCH/shutdown-store/messages.db` passes `PRAGMA integrity_check == "ok"` and `BEGIN IMMEDIATE` + `ROLLBACK` without lock contention.
- **Go race tests**: `TestShutdownBridgeOrderAndCleanup`, `TestRequestHistorySyncCancelsPromptlyOnShutdown`, `TestRefetchCaptionExitsPromptlyOnContextCancel`, `TestShutdownBridgeCancelsSlowHandlerOnDrainTimeout`, `TestConsumePairingQRContextExitsOnCancel`, `TestHandleHistorySyncContextCancelsBetweenConversations`, `TestConnectionLifetimePreservesStartupCancelAndSurvivesHTTPDrain`, `TestSendHandlerSurvivesCallerDisconnect`, `TestSendHandlerCancelsOnForcedShutdown`, and `TestDownloadHandlerCancelsOnForcedShutdown`.

## Gotchas

- `defaultShutdownTimeout` in `whatsapp-bridge/shutdown.go` is `5s`; external wrappers (`scripts/verify` cleanup) should wait slightly longer (e.g., 7 s) before escalating `SIGTERM` to `SIGKILL` to avoid a boundary race.
