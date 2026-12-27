package main

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestHTTPRoutesDeclareAndEnforceLockedChatPolicy enforces two invariants:
//  1. Every HTTP route in whatsapp-bridge is registered through
//     restRoutesWithContext (no stray Handle/HandleFunc calls) and declares an
//     explicit lockedChatPolicy plus non-empty policyReason.
//  2. Only explicitly allowlisted exception routes may skip locked-chat
//     blocking, and every "block" route is probed at runtime against a locked
//     chat through the real REST mux.
func TestHTTPRoutesDeclareAndEnforceLockedChatPolicy(t *testing.T) {
	// 1. AST check: no Handle / HandleFunc registration outside newRESTMuxWithContext.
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
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "HandleFunc" || sel.Sel.Name == "Handle" {
					if fn.Name.Name != "newRESTMuxWithContext" {
						pos := fset.Position(call.Pos())
						t.Errorf("HTTP route registration %s.%s outside restRoutesWithContext at %s:%d (in %s)",
							exprString(sel.X), sel.Sel.Name, pos.Filename, pos.Line, fn.Name.Name)
					}
				}
				return true
			})
		}
	}

	// 2. Policy declaration & allowlist check on restRoutesWithContext.
	dir := t.TempDir()
	cfg := allowUnauthenticatedConfig(dir)
	store, err := NewMessageStore(dir)
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	lockedJID := "15550100981@s.whatsapp.net"
	ts := time.Unix(1700050000, 0).UTC()
	if err := store.StoreChat(lockedJID, "Locked Policy Probe", ts); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := store.SetChatLocked(lockedJID, true); err != nil {
		t.Fatalf("SetChatLocked: %v", err)
	}
	if err := store.StoreMessage(
		"msg-policy-locked", lockedJID, "15550100981", "locked secret", ts, false,
		"document", "secret.txt", "https://mmg.whatsapp.net/v/t62/synth.enc?ccb=11-4",
		[]byte{1}, []byte{2}, []byte{3}, 12,
	); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	lockedCacheDir := filepath.Join(dir, lockedJID)
	if err := os.MkdirAll(lockedCacheDir, 0755); err != nil {
		t.Fatalf("mkdir locked cache: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedCacheDir, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("write locked cache: %v", err)
	}

	routes := restRoutesWithContext(context.Background(), nil, store, cfg, newCaptionWaiters())
	if len(routes) == 0 {
		t.Fatal("restRoutesWithContext returned no routes")
	}

	allowedExceptions := map[string]bool{
		"/api/send":   true,
		"/api/status": true,
	}

	blockProbes := map[string]func(t *testing.T, mux *http.ServeMux){
		"/api/download": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			body, _ := json.Marshal(DownloadMediaRequest{
				MessageID: "msg-policy-locked",
				ChatJID:   lockedJID,
			})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewReader(body)))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("/api/download locked chat status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp DownloadMediaResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/download: %v", err)
			}
			if resp.Success || resp.Message != "chat is locked" {
				t.Fatalf("/api/download locked response = %+v, want refused", resp)
			}
		},
		"/api/refetch-caption": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			reqBody := `{"messages":[{"chat_jid":"` + lockedJID + `","message_id":"msg-policy-locked"}]}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/refetch-caption", strings.NewReader(reqBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("/api/refetch-caption locked chat status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp struct {
				Results []struct {
					Source string `json:"source"`
					Error  string `json:"error"`
				} `json:"results"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/refetch-caption: %v", err)
			}
			if len(resp.Results) != 1 || resp.Results[0].Source != "refused_locked" || resp.Results[0].Error != "chat is locked" {
				t.Fatalf("/api/refetch-caption locked response = %+v, want refused_locked", resp)
			}
		},
		"/api/backfill-vcard": func(t *testing.T, mux *http.ServeMux) {
			t.Helper()
			reqBody := `{"targets":[{"chat_jid":"` + lockedJID + `","message_id":"msg-policy-locked"}]}`
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/backfill-vcard", strings.NewReader(reqBody)))
			if rec.Code != http.StatusOK {
				t.Fatalf("/api/backfill-vcard locked chat status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			var resp BackfillVCardResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode /api/backfill-vcard: %v", err)
			}
			if len(resp.Results) != 1 || resp.Results[0].Status != "refused_locked" || resp.Results[0].Error != "chat is locked" {
				t.Fatalf("/api/backfill-vcard locked response = %+v, want refused_locked", resp)
			}
		},
	}

	mux := newRESTMuxWithContext(context.Background(), nil, store, cfg, newCaptionWaiters())
	seen := map[string]bool{}
	seenExceptions := map[string]bool{}
	seenBlockProbes := map[string]bool{}

	for _, rt := range routes {
		if strings.TrimSpace(rt.pattern) == "" {
			t.Errorf("route has empty pattern")
			continue
		}
		if seen[rt.pattern] {
			t.Errorf("duplicate route pattern %q", rt.pattern)
		}
		seen[rt.pattern] = true
		if rt.handler == nil {
			t.Errorf("route %q has nil handler", rt.pattern)
		}
		if strings.TrimSpace(rt.policyReason) == "" {
			t.Errorf("route %q must declare a non-empty policyReason", rt.pattern)
		}

		switch rt.lockedChatPolicy {
		case lockedChatPolicyBlock:
			probe, ok := blockProbes[rt.pattern]
			if !ok {
				t.Errorf("route %q declares lockedChatPolicyBlock but has no runtime locked-chat probe in TestHTTPRoutesDeclareAndEnforceLockedChatPolicy", rt.pattern)
				continue
			}
			seenBlockProbes[rt.pattern] = true
			t.Run("block_probe_"+strings.TrimPrefix(rt.pattern, "/"), func(t *testing.T) {
				probe(t, mux)
			})
		case lockedChatPolicyException:
			if !allowedExceptions[rt.pattern] {
				t.Errorf("route %q declares lockedChatPolicyException but is not in allowedExceptions allowlist", rt.pattern)
			}
			seenExceptions[rt.pattern] = true
		default:
			t.Errorf("route %q has invalid lockedChatPolicy %q", rt.pattern, rt.lockedChatPolicy)
		}
	}

	for exc := range allowedExceptions {
		if !seenExceptions[exc] {
			t.Errorf("stale exception allowlist entry %q not registered in restRoutesWithContext", exc)
		}
	}
	for pattern := range blockProbes {
		if !seenBlockProbes[pattern] {
			t.Errorf("stale block probe entry %q not registered in restRoutesWithContext", pattern)
		}
	}
}

func exprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	default:
		return "<expr>"
	}
}

// TestSyntheticJIDsDoNotCollideWithRealOrDefaultJIDs enforces that every JID
// literal in whatsapp-bridge/*_test.go belongs to the reserved synthetic test
// namespace and never collides with production default JIDs in padel.py.
func TestSyntheticJIDsDoNotCollideWithRealOrDefaultJIDs(t *testing.T) {
	defaultGroupJIDs := map[string]bool{}
	padelPath := filepath.Join("..", "whatsapp-mcp-server", "padel.py")
	padelBytes, err := os.ReadFile(padelPath)
	if err != nil {
		t.Fatalf("read %s: %v", padelPath, err)
	}
	groupRe := regexp.MustCompile(`[0-9A-Za-z._:-]+@g\.us`)
	for _, g := range groupRe.FindAllString(string(padelBytes), -1) {
		defaultGroupJIDs[g] = true
	}
	if len(defaultGroupJIDs) == 0 {
		t.Fatal("failed to extract DEFAULT_PADEL_MATCH_GROUPS from padel.py")
	}

	jidLiteralRe := regexp.MustCompile(`(?:\*\*\*)?[0-9A-Za-z._:-]+@(?:s\.whatsapp\.net|lid|g\.us)`)
	validSyntheticPN := regexp.MustCompile(`^155501\d{5}(?::\d+)?@s\.whatsapp\.net$`)
	validSyntheticGroup := regexp.MustCompile(`^12036300000000\d{4}@g\.us$`)
	validSyntheticLID := regexp.MustCompile(`^(?:other|777000\d{6}|888000\d{6}|9\d{2}000\d{6}|9\d0000000\d{3}|99990000000\d{3}|1+|2+|9+)@lid$`)
	deviceFragmentRe := regexp.MustCompile(`^:\d+@s\.whatsapp\.net$`)

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, jid := range jidLiteralRe.FindAllString(string(raw), -1) {
			if strings.HasPrefix(jid, "***") || deviceFragmentRe.MatchString(jid) {
				continue
			}
			checked++
			if defaultGroupJIDs[jid] {
				t.Errorf("%s contains JID %q that collides with DEFAULT_PADEL_MATCH_GROUPS", name, jid)
			}
			switch {
			case strings.HasSuffix(jid, "@s.whatsapp.net"):
				if !validSyntheticPN.MatchString(jid) {
					t.Errorf("%s contains non-synthetic PN JID %q (must match 155501<5 digits> on s.whatsapp.net)", name, jid)
				}
			case strings.HasSuffix(jid, "@g.us"):
				if !validSyntheticGroup.MatchString(jid) {
					t.Errorf("%s contains non-synthetic group JID %q (must match 12036300000000<4 digits> on g.us)", name, jid)
				}
			case strings.HasSuffix(jid, "@lid"):
				if !validSyntheticLID.MatchString(jid) {
					t.Errorf("%s contains non-synthetic LID JID %q (must use reserved synthetic LID pattern)", name, jid)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("expected to check at least one synthetic JID across *_test.go")
	}
}
