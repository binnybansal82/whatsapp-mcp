package main

import (
	"database/sql"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestExtractDirectPathFromURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "preserves signed query byte for byte",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/1234_n.enc?ccb=11-4&oh=01_Q5Aa%2Fabc==&oe=69ABCDEF&_nc_sid=5e03e0&mms3=true",
			want: "/v/t62.7119-24/1234_n.enc?ccb=11-4&oh=01_Q5Aa%2Fabc==&oe=69ABCDEF&_nc_sid=5e03e0&mms3=true",
		},
		{
			name: "preserves escaped path",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/a%20b.enc?ccb=11-4&oe=1",
			want: "/v/t62.7119-24/a%20b.enc?ccb=11-4&oe=1",
		},
		{
			name: "no query",
			in:   "https://mmg.whatsapp.net/v/t62.7119-24/plain.enc",
			want: "/v/t62.7119-24/plain.enc",
		},
		{
			name: "non-url relative string unchanged",
			in:   "wa_channel_static_some_opaque_path",
			want: "wa_channel_static_some_opaque_path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractDirectPathFromURL(tc.in)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractMediaInfoUnwrapsDocumentWithCaption(t *testing.T) {
	msg := &waProto.Message{
		DocumentWithCaptionMessage: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				DocumentMessage: &waProto.DocumentMessage{
					FileName:      proto.String("deck.pdf"),
					URL:           proto.String("https://mmg.whatsapp.net/v/t62/doc.enc?ccb=11-4&oh=x"),
					MediaKey:      []byte{1, 2, 3},
					FileSHA256:    []byte{4, 5, 6},
					FileEncSHA256: []byte{7, 8, 9},
					FileLength:    proto.Uint64(42),
				},
			},
		},
	}

	mt, fn, u, mk, sha, enc, fl := extractMediaInfo(msg)
	if mt != "document" || fn != "deck.pdf" || u != "https://mmg.whatsapp.net/v/t62/doc.enc?ccb=11-4&oh=x" || len(mk) != 3 || len(sha) != 3 || len(enc) != 3 || fl != 42 {
		t.Fatalf("unexpected media info: mt=%q fn=%q u=%q fl=%d", mt, fn, u, fl)
	}
}

func TestResolveHistorySender(t *testing.T) {
	lookup := func(jid types.JID) (types.JID, bool) {
		if jid.User == "36919723425905" {
			return types.NewJID("919986944415", types.DefaultUserServer), true
		}
		return types.EmptyJID, false
	}

	// Falls back to WebMessageInfo.Participant when Key.Participant is empty (mapped LID)
	if got := resolveHistorySender(false, "", "36919723425905@lid", "120363401146721328", "6597123912", lookup); got != "919986944415" {
		t.Fatalf("mapped fallback lid: got %q, want %q", got, "919986944415")
	}
	// Unmapped LID strips @lid suffix
	if got := resolveHistorySender(false, "", "99999999999999@lid", "120363401146721328", "6597123912", lookup); got != "99999999999999" {
		t.Fatalf("unmapped lid: got %q, want %q", got, "99999999999999")
	}
	// PN JID with device strips @s.whatsapp.net and device
	if got := resolveHistorySender(false, "919986944415:12@s.whatsapp.net", "other@lid", "120363401146721328", "6597123912", lookup); got != "919986944415" {
		t.Fatalf("pn key participant: got %q, want %q", got, "919986944415")
	}
	// isFromMe uses self user
	if got := resolveHistorySender(true, "36919723425905@lid", "36919723425905@lid", "120363401146721328", "6597123912", lookup); got != "6597123912" {
		t.Fatalf("from me: got %q, want %q", got, "6597123912")
	}
	// Neither participant set falls back to chatUser
	if got := resolveHistorySender(false, "", "", "120363401146721328", "6597123912", lookup); got != "120363401146721328" {
		t.Fatalf("empty participants: got %q, want %q", got, "120363401146721328")
	}
}

func TestStoreMessageConflictUpdatesGroupPrefixSender(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid)
		);
		INSERT INTO chats (jid, name) VALUES ('120363401146721328@g.us', 'Group');
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}

	store := &MessageStore{db: db}
	ts := time.Unix(1700000000, 0)

	// Initial insert with bad group-prefix sender and blank content
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "120363401146721328", "", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 1: %v", err)
	}
	// Conflict with real sender and content replaces both
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "36919723425905", "caption", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 2: %v", err)
	}
	// Later conflict with bad group-prefix sender must NOT overwrite real sender
	if err := store.StoreMessage("m1", "120363401146721328@g.us", "120363401146721328", "other", ts, false, "document", "a.pdf", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("insert 3: %v", err)
	}

	var sender, content string
	if err := db.QueryRow("SELECT sender, content FROM messages WHERE id='m1'").Scan(&sender, &content); err != nil {
		t.Fatalf("query: %v", err)
	}
	if sender != "36919723425905" || content != "caption" {
		t.Fatalf("got sender=%q content=%q, want sender=%q content=%q", sender, content, "36919723425905", "caption")
	}
}

func TestResolveLiveSender(t *testing.T) {
	lookup := func(lid types.JID) (types.JID, bool) {
		if lid.User == "11111111111111" {
			return types.JID{User: "919900000001", Server: "s.whatsapp.net"}, true
		}
		return types.JID{}, false
	}
	ownLID := types.JID{User: "22222222222222", Server: "lid"}
	mappedLID := types.JID{User: "11111111111111", Server: "lid"}
	unmappedLID := types.JID{User: "99999999999999", Server: "lid"}
	pnSender := types.JID{User: "919900000002", Server: "s.whatsapp.net"}
	pnAlt := types.JID{User: "919900000003", Server: "s.whatsapp.net"}
	dmChatPN := types.JID{User: "919900000004", Server: "s.whatsapp.net"}
	groupChat := types.JID{User: "120363000000000001", Server: "g.us"}
	newsletterSender := types.JID{User: "120363000000000099", Server: "newsletter"}

	// 1. isFromMe with own LID -> selfUser
	if got := resolveLiveSender(true, false, ownLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919611077833" {
		t.Fatalf("isFromMe with selfUser: got %q, want %q", got, "919611077833")
	}
	// 2. isFromMe with empty selfUser and LID -> lookupPN / senderAlt (not chat)
	if got := resolveLiveSender(true, false, mappedLID, types.JID{}, dmChatPN, "", lookup); got != "919900000001" {
		t.Fatalf("isFromMe empty selfUser lookupPN: got %q, want %q", got, "919900000001")
	}
	if got := resolveLiveSender(true, false, unmappedLID, pnAlt, dmChatPN, "", lookup); got != "919900000003" {
		t.Fatalf("isFromMe empty selfUser senderAlt: got %q, want %q", got, "919900000003")
	}
	if got := resolveLiveSender(true, false, unmappedLID, types.JID{}, dmChatPN, "", lookup); got != "99999999999999" {
		t.Fatalf("isFromMe empty selfUser unresolved should not use chat: got %q, want %q", got, "99999999999999")
	}
	// 3. 1:1 PN sender -> PN
	if got := resolveLiveSender(false, false, pnSender, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000002" {
		t.Fatalf("1:1 PN sender: got %q, want %q", got, "919900000002")
	}
	// 4. 1:1 LID sender resolved via lookupPN -> PN
	if got := resolveLiveSender(false, false, mappedLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000001" {
		t.Fatalf("1:1 LID lookupPN: got %q, want %q", got, "919900000001")
	}
	// 5. 1:1 LID sender unresolved by lookupPN, senderAlt is PN -> senderAlt.User
	if got := resolveLiveSender(false, false, unmappedLID, pnAlt, dmChatPN, "919611077833", lookup); got != "919900000003" {
		t.Fatalf("1:1 LID senderAlt: got %q, want %q", got, "919900000003")
	}
	// 6. 1:1 LID sender unresolved by both, with resolved PN chat -> chat.User
	if got := resolveLiveSender(false, false, unmappedLID, types.JID{}, dmChatPN, "919611077833", lookup); got != "919900000004" {
		t.Fatalf("1:1 LID chat fallback: got %q, want %q", got, "919900000004")
	}
	// 7. Group LID sender resolved via lookupPN -> PN
	if got := resolveLiveSender(false, true, mappedLID, types.JID{}, groupChat, "919611077833", lookup); got != "919900000001" {
		t.Fatalf("group LID lookupPN: got %q, want %q", got, "919900000001")
	}
	// 8. Group LID sender unresolved by lookupPN, senderAlt is PN -> senderAlt.User
	if got := resolveLiveSender(false, true, unmappedLID, pnAlt, groupChat, "919611077833", lookup); got != "919900000003" {
		t.Fatalf("group LID senderAlt: got %q, want %q", got, "919900000003")
	}
	// 9. Group LID sender unresolved by both -> raw LID (does NOT substitute group JID)
	if got := resolveLiveSender(false, true, unmappedLID, types.JID{}, groupChat, "919611077833", lookup); got != "99999999999999" {
		t.Fatalf("group LID unresolved: got %q, want %q", got, "99999999999999")
	}
	// 10. Empty / newsletter sender -> preserved cleanly
	if got := resolveLiveSender(false, false, types.JID{}, types.JID{}, dmChatPN, "919611077833", lookup); got != "" {
		t.Fatalf("empty sender: got %q, want empty", got)
	}
	if got := resolveLiveSender(false, false, newsletterSender, types.JID{}, newsletterSender, "919611077833", lookup); got != "120363000000000099" {
		t.Fatalf("newsletter sender: got %q, want %q", got, "120363000000000099")
	}
}
