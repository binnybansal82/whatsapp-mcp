# SQLite WAL concurrency and busy retry

The bridge initializes `messages.db` in SQLite WAL mode with a 15-second busy timeout and foreign keys enabled so concurrent readers (MCP queries, bridge endpoints) and writers can operate simultaneously without `database is locked` failures, and retries transient `SQLITE_BUSY` errors with exponential backoff.

## Sub-features

- `wal-pragmas`: Starting the bridge on an empty `WHATSAPP_STORE_DIR` creates `messages.db` with `PRAGMA journal_mode = wal` and tables `chats` (including `locked` column) and `messages`.
- `wal-concurrent-rw`: Concurrent Python/SQLite readers and writers alongside live HTTP requests to the bridge (`/api/backfill-vcard`, `/api/download`) complete with zero lock errors and consistent rows.
- `busy-retry`: A writer encountering a transient `BEGIN IMMEDIATE` write lock retries via `retrySQLiteBusy` and succeeds once the lock releases.

## How to get to it (user POV)

- Bridge writes incoming messages and history sync rows to `messages.db` while Claude/MCP tools concurrently query chats and messages and bridge endpoints serve `/api/backfill-vcard` and `/api/download`.

## Driving it with the verification harness

Preconditions: Isolated offline bridge running on `127.0.0.1:<port>` with its freshly initialized `$WHATSAPP_STORE_DIR/messages.db`.

- **Inspect WAL pragmas and schema**: Open `$WHATSAPP_STORE_DIR/messages.db` from a separate SQLite connection and query `PRAGMA journal_mode` and `PRAGMA table_info(chats)` -> `journal_mode` is `wal`, `chats` has `jid`, `name`, `last_message_time`, `locked`.
- **Drive concurrent reads and writes**: Spawn parallel threads that write 20 synthetic `wal-*` messages to `messages.db` (with `busy_timeout`), read via `whatsapp.list_chats()`, and issue `POST /api/backfill-vcard` to the running bridge asserting full `already_stored` JSON responses -> all threads complete with zero errors and an independent SQLite query confirms all 20 `wal-*` rows are present.
- **Verify Go busy retry and WAL concurrency**: Run `go test -count=1 -race` over `TestNewMessageStoreEnablesWALAndBusyTimeout`, `TestConcurrentReadTransactionDoesNotBlockWrites`, `TestRetrySQLiteBusy`, and `TestStoreMessageRetriesRealSQLiteBusy` in `whatsapp-bridge` -> confirms WAL/busy-timeout initialization, non-blocking concurrent reads, and that production `StoreMessage` retries real `SQLITE_BUSY` write-lock contention and durably commits once released.

## Gotchas

- SQLite `busy_timeout` and `foreign_keys` are connection-scoped pragmas; `journal_mode=WAL` is persistent on the database file.
- Using fixed `time.Sleep` to coordinate lock handoff is flaky; use threading/channel barriers to release locks deterministically after contention is established.
