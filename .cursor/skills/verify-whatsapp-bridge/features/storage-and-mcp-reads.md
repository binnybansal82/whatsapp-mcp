# Storage and MCP read paths

Synthetic chats, messages, contacts, cached media, and vCard contact cards stored in `messages.db` are readable consistently through both the bridge HTTP endpoints (`/api/backfill-vcard`, `/api/download`) and the Python MCP read functions in `whatsapp-mcp-server/whatsapp.py`.

## Sub-features

- `store-chats-messages`: Direct and group chats with incoming/outgoing messages are returned by `list_chats`, `get_chat`, `list_messages`, `get_message_context`, `get_last_interaction`, and `get_chats_with_context`.
- `store-contacts`: Individual contacts (excluding `@g.us` groups) are searchable via `search_contacts`, `get_direct_chat_by_contact`, and `get_contact_chats`.
- `store-vcard`: Stored `media_type = 'vcard'` contact cards are returned by `POST /api/backfill-vcard` with `status: "already_stored"`, `stored: true`, `media_type: "vcard"`, `method: "existing"`, and intact `[Contact] ...` content, and appear in `list_messages`.
- `store-cached-media`: Pre-existing media files under `$WHATSAPP_STORE_DIR/<chat_jid>/<filename>` are served by `POST /api/download` with `success: true`, `filename`, and the absolute path inside the scratch store without contacting WhatsApp CDN.

## How to get to it (user POV)

- MCP tools in `whatsapp-mcp-server/main.py` call `whatsapp.py` read functions against `messages.db`.
- Backfill and media helpers call `POST /api/backfill-vcard` and `POST /api/download` against the bridge HTTP server.

## Driving it with the verification harness

Preconditions: Isolated offline bridge running on `127.0.0.1:<port>` with synthetic direct chats, a group chat, text messages, a `vcard` message, and a cached media file seeded in `$WHATSAPP_STORE_DIR`.

- **Read chats and messages via MCP**: Call `whatsapp.list_chats()`, `whatsapp.get_chat()`, `whatsapp.list_messages(query=...)`, `whatsapp.get_message_context()`, `whatsapp.get_last_interaction()`, and `whatsapp.get_chats_with_context(only_incoming=True)` -> expected synthetic chats, messages, and context windows are returned.
- **Read contacts via MCP**: Call `whatsapp.search_contacts()`, `whatsapp.get_direct_chat_by_contact()`, and `whatsapp.get_contact_chats()` -> synthetic direct contact is returned and `@g.us` group is excluded from `search_contacts`.
- **Read stored vCard via bridge and MCP**: `POST /api/backfill-vcard` targeting the seeded vCard message ID -> HTTP `200`, `results[0].status == "already_stored"`, `results[0].stored == true`, `results[0].media_type == "vcard"`, `results[0].content` contains `[Contact]`. Also confirm `whatsapp.list_messages(query="[Contact]")` includes the vCard text, and run the required Go contact/vCard storage tests (`TestHandleMessageAndHistorySyncStoreContacts`, `TestStoreMessageVCardUpgradeAndProtection`) to prove production contact-card ingestion and upgrade paths.
- **Read cached media via bridge**: `POST /api/download` targeting the seeded cached media message -> HTTP `200`, `success: true`, and `path` resolves inside `$WHATSAPP_STORE_DIR`.

## Gotchas

- `whatsapp-mcp-server/whatsapp.py` defaults `MESSAGES_DB_PATH` relative to its own source file; always set `WHATSAPP_MESSAGES_DB_PATH` before importing `whatsapp` and assert `whatsapp.MESSAGES_DB_PATH` is inside `$SCRATCH`.
- `list_messages()` returns a formatted string (not a list of `Message` objects) on success; assert on the formatted text.
- Group chats in `get_chats_with_context(group_require_my_activity=True)` require an `is_from_me = 1` message within `group_activity_days` (default 7 days), so seed timestamps relative to current UTC time.
