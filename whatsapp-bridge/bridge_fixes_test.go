package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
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

func newTestMessageStore(t *testing.T, chatJID, chatName string) *MessageStore {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	_, err = db.Exec(`
		CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP, locked BOOLEAN DEFAULT 0);
		CREATE TABLE messages (
			id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
			is_from_me BOOLEAN, media_type TEXT, filename TEXT, url TEXT,
			media_key BLOB, file_sha256 BLOB, file_enc_sha256 BLOB, file_length INTEGER,
			PRIMARY KEY (id, chat_jid)
		);
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO chats (jid, name, locked) VALUES (?, ?, 0)`, chatJID, chatName); err != nil {
		t.Fatalf("seed chat: %v", err)
	}
	return &MessageStore{db: db}
}

func TestExtractContactSingleAndWrapped(t *testing.T) {
	vcard := strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"N:Example;Alice;;;",
		"FN:Alice Example",
		"ORG:Example Labs;Platform;",
		"item1.TEL;type=CELL;type=VOICE;waid=15550100101:+1 555-010-0101",
		"TEL;type=WORK:+15550100101",
		"TEL;VALUE=uri:tel:+1 555-010-0102",
		"item2.EMAIL;type=INTERNET:alice@example.com",
		"PHOTO;ENCODING=b;TYPE=JPEG:AAAA",
		"END:VCARD",
	}, "\r\n")

	single := &waProto.Message{
		ContactMessage: &waProto.ContactMessage{
			DisplayName: proto.String("Alice Example"),
			Vcard:       proto.String(vcard),
		},
	}

	got, mt := extractContact(single)
	want := "[Contact] Alice Example | Tel: +1 555-010-0101, +1 555-010-0102 | Email: alice@example.com | Org: Example Labs, Platform"
	if got != want || mt != "vcard" {
		t.Fatalf("single contact: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// Ephemeral wrapper around ContactMessage
	ephemeral := &waProto.Message{
		EphemeralMessage: &waProto.FutureProofMessage{
			Message: single,
		},
	}
	got, mt = extractContact(ephemeral)
	if got != want || mt != "vcard" {
		t.Fatalf("ephemeral contact: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// ViewOnceV2 wrapper around ContactMessage with N fallback and waid-only TEL
	viewOnce := &waProto.Message{
		ViewOnceMessageV2: &waProto.FutureProofMessage{
			Message: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("BEGIN:VCARD\nVERSION:3.0\nN:Sample;Bob;;;\nTEL;waid=15550100103:\nEND:VCARD"),
				},
			},
		},
	}
	got, mt = extractContact(viewOnce)
	wantViewOnce := "[Contact] Bob Sample | Tel: +15550100103"
	if got != wantViewOnce || mt != "vcard" {
		t.Fatalf("viewOnce contact: got (%q, %q), want (%q, %q)", got, mt, wantViewOnce, "vcard")
	}

	// Non-contact message returns empty
	if c, m := extractContact(&waProto.Message{Conversation: proto.String("hello")}); c != "" || m != "" {
		t.Fatalf("non-contact: got (%q, %q), want empty", c, m)
	}
}

func TestExtractContactsArrayMessage(t *testing.T) {
	arr := &waProto.Message{
		ContactsArrayMessage: &waProto.ContactsArrayMessage{
			DisplayName: proto.String("Alice Example and 1 other contact"),
			Contacts: []*waProto.ContactMessage{
				{
					DisplayName: proto.String("Alice Example"),
					Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Alice Example\nTEL:+1 555-010-0101\nEND:VCARD"),
				},
				nil,
				{
					DisplayName: proto.String("Bob Sample"),
					Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Bob Sample\nTEL:+1 555-010-0102\nEND:VCARD"),
				},
			},
		},
	}

	got, mt := extractContact(arr)
	want := "[Contact] Alice Example | Tel: +1 555-010-0101\n[Contact] Bob Sample | Tel: +1 555-010-0102"
	if got != want || mt != "vcard" {
		t.Fatalf("contacts array: got (%q, %q), want (%q, %q)", got, mt, want, "vcard")
	}

	// Empty contacts slice falls back to array DisplayName
	emptyArr := &waProto.Message{
		ContactsArrayMessage: &waProto.ContactsArrayMessage{
			DisplayName: proto.String("2 shared contacts"),
		},
	}
	got, mt = extractContact(emptyArr)
	if got != "[Contact] 2 shared contacts" || mt != "vcard" {
		t.Fatalf("empty array with displayName: got (%q, %q)", got, mt)
	}
}

func TestExtractContactMissingAndMalformedVCards(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "missing vcard with display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Carol Test"),
				},
			},
			want: "[Contact] Carol Test",
		},
		{
			name: "malformed vcard with display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Carol Test"),
					Vcard:       proto.String("not a valid vcard payload"),
				},
			},
			want: "[Contact] Carol Test",
		},
		{
			name: "malformed vcard without display name",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("broken\n  vcard   text"),
				},
			},
			want: "[Contact] broken vcard text",
		},
		{
			name: "completely empty contact message",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{},
			},
			want: "[Contact]",
		},
		{
			name: "folded vcard line",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Dana\r\n  Folded\r\nTEL:+1 555-010-0104\r\nEND:VCARD"),
				},
			},
			want: "[Contact] Dana Folded | Tel: +1 555-010-0104",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, mt := extractContact(tc.msg)
			if got != tc.want || mt != "vcard" {
				t.Fatalf("got (%q, %q), want (%q, %q)", got, mt, tc.want, "vcard")
			}
			if !utf8.ValidString(got) {
				t.Fatalf("got invalid UTF-8: %q", got)
			}
		})
	}
}

func TestExtractContactQuotedPrintableUTF8Safety(t *testing.T) {
	tests := []struct {
		name string
		msg  *waProto.Message
		want string
	}{
		{
			name: "iso-8859-1 quoted-printable converts to valid utf8",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Test Contact"),
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"FN:Test Contact",
						"ORG;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Caf=E9",
						"TEL;CELL:+1 555-010-0110",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] Test Contact | Tel: +1 555-010-0110 | Org: Café",
		},
		{
			name: "utf-8 quoted-printable decodes cleanly",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Ren=C3=A9 Sample",
						"TEL:+1 555-010-0111",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] René Sample | Tel: +1 555-010-0111",
		},
		{
			name: "unknown charset non-utf8 quoted-printable retains printable value",
			msg: &waProto.Message{
				ContactMessage: &waProto.ContactMessage{
					DisplayName: proto.String("Test Contact"),
					Vcard: proto.String(strings.Join([]string{
						"BEGIN:VCARD",
						"VERSION:2.1",
						"ORG;CHARSET=X-UNKNOWN;ENCODING=QUOTED-PRINTABLE:Caf=E9",
						"TEL:+1 555-010-0112",
						"END:VCARD",
					}, "\n")),
				},
			},
			want: "[Contact] Test Contact | Tel: +1 555-010-0112 | Org: Caf=E9",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, mt := extractContact(tc.msg)
			if !utf8.ValidString(got) {
				t.Fatalf("expected valid UTF-8, got %q", got)
			}
			if got != tc.want || mt != "vcard" {
				t.Fatalf("got (%q, %q), want (%q, %q)", got, mt, tc.want, "vcard")
			}
		})
	}
}

func TestHandleMessageAndHistorySyncStoreContacts(t *testing.T) {
	chatJID := "15550100199@s.whatsapp.net"
	store := newTestMessageStore(t, chatJID, "Synthetic Contact")
	tsLive := time.Unix(1700000100, 0).UTC()
	tsHist := uint64(1700000200)

	// 1. Live single ContactMessage
	liveSingle := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.NewJID("15550100199", types.DefaultUserServer),
				Sender:   types.NewJID("15550100199", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        "LIVE_VCARD_1",
			Timestamp: tsLive,
		},
		Message: &waProto.Message{
			ContactMessage: &waProto.ContactMessage{
				DisplayName: proto.String("Alice Example"),
				Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Alice Example\nTEL;waid=15550100101:+1 555-010-0101\nEND:VCARD"),
			},
		},
	}
	handleMessage(nil, store, liveSingle, waLog.Noop)

	// 2. Live wrapped ContactsArrayMessage
	liveArray := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.NewJID("15550100199", types.DefaultUserServer),
				Sender:   types.NewJID("15550100199", types.DefaultUserServer),
				IsFromMe: false,
			},
			ID:        "LIVE_VCARD_ARR_1",
			Timestamp: tsLive.Add(time.Second),
		},
		Message: &waProto.Message{
			EphemeralMessage: &waProto.FutureProofMessage{
				Message: &waProto.Message{
					ContactsArrayMessage: &waProto.ContactsArrayMessage{
						Contacts: []*waProto.ContactMessage{
							{
								DisplayName: proto.String("Bob Sample"),
								Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Bob Sample\nTEL:+1 555-010-0102\nEND:VCARD"),
							},
							{
								DisplayName: proto.String("Carol Test"),
								Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Carol Test\nTEL:+1 555-010-0103\nEND:VCARD"),
							},
						},
					},
				},
			},
		},
	}
	handleMessage(nil, store, liveArray, waLog.Noop)

	// 3. History sync ContactMessage + ContactsArrayMessage
	histEvt := &events.HistorySync{
		Data: &waHistorySync.HistorySync{
			Conversations: []*waHistorySync.Conversation{
				{
					ID: proto.String(chatJID),
					Messages: []*waHistorySync.HistorySyncMsg{
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(chatJID),
									ID:        proto.String("HIST_VCARD_1"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(tsHist),
								Message: &waProto.Message{
									ContactMessage: &waProto.ContactMessage{
										DisplayName: proto.String("Dana History"),
										Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Dana History\nTEL:+1 555-010-0104\nEND:VCARD"),
									},
								},
							},
						},
						{
							Message: &waWeb.WebMessageInfo{
								Key: &waProto.MessageKey{
									RemoteJID: proto.String(chatJID),
									ID:        proto.String("HIST_VCARD_ARR_1"),
									FromMe:    proto.Bool(false),
								},
								MessageTimestamp: proto.Uint64(tsHist + 1),
								Message: &waProto.Message{
									ContactsArrayMessage: &waProto.ContactsArrayMessage{
										Contacts: []*waProto.ContactMessage{
											{
												DisplayName: proto.String("Eve One"),
												Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Eve One\nTEL:+1 555-010-0105\nEND:VCARD"),
											},
											{
												DisplayName: proto.String("Frank Two"),
												Vcard:       proto.String("BEGIN:VCARD\nVERSION:3.0\nFN:Frank Two\nTEL:+1 555-010-0106\nEND:VCARD"),
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	handleHistorySync(nil, store, histEvt, waLog.Noop)

	wantRows := map[string]struct {
		content   string
		mediaType string
	}{
		"LIVE_VCARD_1": {
			content:   "[Contact] Alice Example | Tel: +1 555-010-0101",
			mediaType: "vcard",
		},
		"LIVE_VCARD_ARR_1": {
			content:   "[Contact] Bob Sample | Tel: +1 555-010-0102\n[Contact] Carol Test | Tel: +1 555-010-0103",
			mediaType: "vcard",
		},
		"HIST_VCARD_1": {
			content:   "[Contact] Dana History | Tel: +1 555-010-0104",
			mediaType: "vcard",
		},
		"HIST_VCARD_ARR_1": {
			content:   "[Contact] Eve One | Tel: +1 555-010-0105\n[Contact] Frank Two | Tel: +1 555-010-0106",
			mediaType: "vcard",
		},
	}

	for id, want := range wantRows {
		var content, mediaType string
		if err := store.db.QueryRow(
			"SELECT content, media_type FROM messages WHERE id = ? AND chat_jid = ?",
			id, chatJID,
		).Scan(&content, &mediaType); err != nil {
			t.Fatalf("query %s: %v", id, err)
		}
		if content != want.content || mediaType != want.mediaType {
			t.Fatalf("%s: got (%q, %q), want (%q, %q)", id, content, mediaType, want.content, want.mediaType)
		}
	}
}
