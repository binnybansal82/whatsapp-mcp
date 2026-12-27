package main

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (r *recordingLogger) record(level, msg string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf("[%s] "+msg, append([]interface{}{level}, args...)...))
}

func (r *recordingLogger) Errorf(msg string, args ...interface{}) { r.record("ERROR", msg, args...) }
func (r *recordingLogger) Warnf(msg string, args ...interface{})  { r.record("WARN", msg, args...) }
func (r *recordingLogger) Infof(msg string, args ...interface{})  { r.record("INFO", msg, args...) }
func (r *recordingLogger) Debugf(msg string, args ...interface{}) { r.record("DEBUG", msg, args...) }
func (r *recordingLogger) Sub(module string) waLog.Logger         { return r }

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()

	fn()
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

type failingHistorySyncClient struct {
	err error
}

func (f failingHistorySyncClient) IsConnected() bool { return true }
func (f failingHistorySyncClient) HasID() bool       { return true }
func (f failingHistorySyncClient) BuildHistorySyncRequest(_ *types.MessageInfo, _ int) *waProto.Message {
	return &waProto.Message{}
}
func (f failingHistorySyncClient) SendPeerMessage(_ context.Context, _ *waProto.Message) (whatsmeow.SendResponse, error) {
	return whatsmeow.SendResponse{}, f.err
}

type failingDownloadClient struct {
	fakeDownloadClient
	downloadErr error
}

func (f *failingDownloadClient) Download(_ context.Context, _ whatsmeow.DownloadableMessage) ([]byte, error) {
	return nil, f.downloadErr
}

// unmaskedJIDPattern matches any JID whose user part is NOT masked with "***".
var unmaskedJIDPattern = regexp.MustCompile(`(?:^|[^*0-9A-Za-z._:+-])([0-9A-Za-z._:+-]+@(?:s\.whatsapp\.net|lid|g\.us))`)

func assertNoRawJIDOrPhoneInLogs(t *testing.T, label string, lines []string, forbiddenDigits []string) {
	t.Helper()
	for _, line := range lines {
		if matches := unmaskedJIDPattern.FindAllStringSubmatch(line, -1); len(matches) > 0 {
			for _, m := range matches {
				if !strings.HasPrefix(m[1], "***") {
					t.Errorf("%s emitted raw JID %q in log line: %q", label, m[1], line)
				}
			}
		}
		for _, digits := range forbiddenDigits {
			if strings.Contains(line, digits) {
				t.Errorf("%s emitted raw phone/ID digits %q in log line: %q", label, digits, line)
			}
		}
	}
}

func TestLoggedErrorsRedactRawJIDsAndPhoneDigits(t *testing.T) {
	const (
		pnDigits    = "15550109101"
		pnJID       = "15550109101@s.whatsapp.net"
		lidDigits   = "910000000911"
		lidJID      = "910000000911@lid"
		groupDigits = "120363000000009102"
		groupJID    = "120363000000009102@g.us"
	)
	forbidden := []string{pnDigits, lidDigits, groupDigits}

	// 1. Direct helper checks for @s.whatsapp.net, @lid, @g.us, and bare digits.
	sampleErr := fmt.Errorf("failed for %s, %s, %s, phone %s and path /tmp/%s/doc.pdf",
		pnJID, lidJID, groupJID, pnDigits, pnJID)
	redacted := redactErr(sampleErr)
	assertNoRawJIDOrPhoneInLogs(t, "redactErr", []string{redacted}, forbidden)
	if !strings.Contains(redacted, "***101@s.whatsapp.net") ||
		!strings.Contains(redacted, "***911@lid") ||
		!strings.Contains(redacted, "***102@g.us") {
		t.Fatalf("redactErr did not preserve masked suffixes: %q", redacted)
	}

	// 2. Behavioral error-path checks across bridge components.
	dir := t.TempDir()
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	ts := time.Unix(1700060000, 0).UTC()
	for _, c := range []struct{ jid, name string }{
		{pnJID, "Synthetic Redact PN"},
		{lidJID, "Synthetic Redact LID"},
		{groupJID, "Synthetic Redact Group"},
	} {
		if err := store.StoreChat(c.jid, c.name, ts); err != nil {
			t.Fatalf("StoreChat %s: %v", c.jid, err)
		}
	}
	if err := store.StoreMessage("m-red-pn", pnJID, pnDigits, "hello", ts, false, "image", "img.jpg",
		"https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4", []byte{1}, []byte{2}, []byte{3}, 10); err != nil {
		t.Fatalf("StoreMessage pn: %v", err)
	}
	if err := store.StoreMessage("m-red-grp", groupJID, pnDigits, "hello group", ts, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatalf("StoreMessage group: %v", err)
	}

	// Trigger to force MigrateLidJID failure in reconcileLidAlias and migrateLidJIDs.
	if _, err := store.db.Exec(`
		CREATE TRIGGER fail_redact_lid_delete
		BEFORE DELETE ON chats
		WHEN OLD.jid = '` + lidJID + `'
		BEGIN
			SELECT RAISE(ABORT, 'trigger failure for ` + lidJID + ` -> ` + pnJID + `');
		END;
	`); err != nil {
		t.Fatalf("create lid trigger: %v", err)
	}

	recLog := &recordingLogger{}
	stdout := captureStdout(t, func() {
		// a. reconcileLidAlias failure
		parsedLID, _ := types.ParseJID(lidJID)
		parsedPN, _ := types.ParseJID(pnJID)
		_ = reconcileLidAlias(store, parsedLID, parsedPN, nil, recLog)

		// b. handleMessage skipped empty message (direct + group)
		parsedGroup, _ := types.ParseJID(groupJID)
		handleMessage(nil, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: parsedPN, Sender: parsedPN},
				ID:            "m-skip-pn",
				Timestamp:     ts,
			},
			Message: &waProto.Message{},
		}, recLog, nil)
		handleMessage(nil, store, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: parsedGroup, Sender: parsedPN, IsGroup: true},
				ID:            "m-skip-grp",
				Timestamp:     ts,
			},
			Message: &waProto.Message{},
		}, recLog, nil)

		// c. handleHistorySyncContext: invalid JID, unresolvable @lid, skipped empty message
		badJID := pnJID + "@extra"
		lidCopy := lidJID
		grpCopy := groupJID
		tsUnix := uint64(ts.Unix())
		handleHistorySyncContext(context.Background(), nil, store, &events.HistorySync{
			Data: &waHistorySync.HistorySync{
				Conversations: []*waHistorySync.Conversation{
					{ID: &badJID},
					{ID: &lidCopy},
					{
						ID: &grpCopy,
						Messages: []*waHistorySync.HistorySyncMsg{
							{
								Message: &waWeb.WebMessageInfo{
									Key:              &waCommon.MessageKey{ID: proto.String("m-hist-skip")},
									MessageTimestamp: &tsUnix,
									Message:          &waProto.Message{},
								},
							},
						},
					},
				},
			},
		}, recLog, nil)

		// d. requestHistorySyncWithClient failing with an error containing raw JID + phone digits
		requestHistorySyncWithClient(
			context.Background(),
			failingHistorySyncClient{err: fmt.Errorf("peer error for %s (%s) and %s", pnJID, pnDigits, groupJID)},
			store,
			0,
			0,
		)

		// e. migrateLidJIDs on unresolvable @lid
		offlineClient := newSyntheticOfflineClient(t)
		migrateLidJIDs(context.Background(), offlineClient, store, recLog)

		// f. downloadMediaWithClient failing on Download with error embedding raw JID
		dlClient := &failingDownloadClient{
			downloadErr: fmt.Errorf("cdn failed for %s (%s)", pnJID, pnDigits),
		}
		_, _, _, _, dlErr := downloadMediaWithClient(context.Background(), dlClient, store, "m-red-pn", pnJID)
		if dlErr != nil {
			recLog.Errorf("download error: %s", dlErr.Error())
		}

		// g. /api/send local-persistence failure warning
		if _, err := store.db.Exec(`
			CREATE TRIGGER fail_redact_send_insert
			BEFORE INSERT ON messages
			WHEN NEW.id = 'WA-REDACT-SEND-FAIL'
			BEGIN
				SELECT RAISE(ABORT, 'insert failed for ` + pnJID + `');
			END;
		`); err != nil {
			t.Fatalf("create send trigger: %v", err)
		}
		fc := &fakeSendClient{
			connected: true,
			selfUser:  "15550100000",
			nextResp:  whatsmeow.SendResponse{ID: "WA-REDACT-SEND-FAIL", Timestamp: ts},
		}
		cfg := allowUnauthenticatedConfig(dir)
		sendHandler := newSendHandler(fc, store, cfg)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(
			`{"recipient":"`+pnJID+`","message":"redact test"}`,
		))
		sendHandler.ServeHTTP(rec, req)
	})

	allLines := append([]string{}, recLog.lines...)
	for _, l := range strings.Split(stdout, "\n") {
		if strings.TrimSpace(l) != "" {
			allLines = append(allLines, l)
		}
	}
	if len(allLines) == 0 {
		t.Fatal("expected captured log lines from error paths, got 0")
	}
	assertNoRawJIDOrPhoneInLogs(t, "bridge logs", allLines, forbidden)
}

// TestLogStatementsUseMaskJIDForJIDVariables statically guards against adding
// new log statements in whatsapp-bridge that pass raw JID or phone variables
// directly without maskJID(...) or redactLogText(...).
func TestLogStatementsUseMaskJIDForJIDVariables(t *testing.T) {
	sensitiveIdents := map[string]bool{
		"chatJID":     true,
		"lidJID":      true,
		"pnJID":       true,
		"resolvedJID": true,
		"sender":      true,
		"recipient":   true,
		"chatStr":     true,
		"absPath":     true,
		"localPath":   true,
	}
	sensitiveSelectors := map[string]bool{
		"oldest.jid":    true,
		"req.Recipient": true,
		"req.ChatJID":   true,
	}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			fnName := exprString(sel.X) + "." + sel.Sel.Name
			isLogCall := fnName == "fmt.Printf" || fnName == "fmt.Println" ||
				fnName == "logger.Errorf" || fnName == "logger.Warnf" ||
				fnName == "logger.Infof" || fnName == "logger.Debugf"
			if !isLogCall {
				return true
			}
			for _, arg := range call.Args {
				switch a := arg.(type) {
				case *ast.Ident:
					if sensitiveIdents[a.Name] {
						pos := fset.Position(a.Pos())
						t.Errorf("unmasked sensitive variable %q passed to %s at %s:%d (wrap with maskJID)",
							a.Name, fnName, pos.Filename, pos.Line)
					}
				case *ast.SelectorExpr:
					ref := exprString(a)
					if sensitiveSelectors[ref] {
						pos := fset.Position(a.Pos())
						t.Errorf("unmasked sensitive field %q passed to %s at %s:%d (wrap with maskJID)",
							ref, fnName, pos.Filename, pos.Line)
					}
				}
			}
			return true
		})
	}
}
