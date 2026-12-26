# Locked-chat exclusion

Chats marked `chats.locked = 1` are excluded from bridge vCard backfill (`POST /api/backfill-vcard`) and from broad Python MCP queries (`list_chats`, `list_messages` without `chat_jid`, `search_contacts`, `get_contact_chats`, `get_chats_with_context`) where the current code applies locked-chat filtering.

## Sub-features

- `locked-bridge-backfill`: `POST /api/backfill-vcard` for a locked chat returns HTTP `200` with `results[0].status == "refused_locked"` and `error == "chat is locked"`.
- `locked-mcp-broad`: `list_chats()`, `list_messages(query=...)` (no `chat_jid`), `search_contacts()`, `get_contact_chats()`, and `get_chats_with_context()` all exclude rows belonging to `chats.locked = 1`.
- `locked-mcp-explicit-chat`: Calling `list_messages(chat_jid=<locked_jid>)` currently allows explicit single-chat lookup (documented current behavior in `whatsapp.py`).

## How to get to it (user POV)

- Users lock sensitive chats in WhatsApp; the bridge records `chats.locked = 1` in `messages.db`.
- Broad MCP queries and `/api/backfill-vcard` must not surface or backfill locked chats.

## Driving it with the verification harness

Preconditions: Isolated offline bridge running on `127.0.0.1:<port>` with both an unlocked synthetic chat (`locked = 0`) and a locked synthetic chat (`locked = 1`, containing a unique sentinel token in name and message content).

- **Bridge refuses locked backfill**: `POST /api/backfill-vcard` with `chat_jid` set to the locked chat -> HTTP `200`, `results[0].status == "refused_locked"`, `results[0].stored == false`, `results[0].error == "chat is locked"`.
- **MCP broad queries exclude locked chat**: Call `whatsapp.list_chats()`, `whatsapp.list_messages(query=<sentinel>, include_context=False)`, `whatsapp.search_contacts(<locked_name>)`, `whatsapp.get_contact_chats(<locked_jid>)`, and `whatsapp.get_chats_with_context()` -> none of the results contain the locked JID or sentinel text, while unlocked chats remain present.
- **MCP explicit `chat_jid` behavior**: Call `whatsapp.list_messages(chat_jid=<locked_jid>, include_context=False)` -> returns the sentinel text (matching current `whatsapp.py` behavior: `where_clauses = [] if chat_jid else ["chats.locked = 0"]`).

## Gotchas

- `get_chat()`, `get_direct_chat_by_contact()`, `get_last_interaction()`, and `get_message_context()` in the current `whatsapp.py` do not filter `chats.locked = 0`; do not assert exclusion on those until a later privacy-boundary phase changes them.
- Always assert that unlocked synthetic chats ARE returned alongside asserting that locked ones are absent, so an empty database cannot produce a false pass.
