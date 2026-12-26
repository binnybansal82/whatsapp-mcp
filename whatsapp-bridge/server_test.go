package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStartRESTServerEphemeralPortAndOfflineStatus(t *testing.T) {
	origStoreDir := storeDir
	origCommit := buildCommit
	storeDir = t.TempDir()
	buildCommit = "test-sha-123"
	t.Cleanup(func() {
		storeDir = origStoreDir
		buildCommit = origCommit
	})

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	srv, ln, err := startRESTServer(nil, store, 0)
	if err != nil {
		t.Fatalf("startRESTServer: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 || !tcpAddr.IP.IsLoopback() {
		t.Fatalf("expected ephemeral loopback TCP addr, got %v", ln.Addr())
	}

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, want 200", resp.StatusCode)
	}
	var body map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if body["commit"] != "test-sha-123" {
		t.Fatalf("commit = %#v, want %q", body["commit"], "test-sha-123")
	}
	if body["ok"] != false || body["connected"] != false || body["logged_in"] != false {
		t.Fatalf("unexpected offline status flags: %v", body)
	}
}

func TestOfflineNilClientGuardsDoNotPanic(t *testing.T) {
	origStoreDir := storeDir
	origToken := bridgeToken
	origWarn := bridgeTokenWarnOnly
	storeDir = t.TempDir()
	bridgeToken = ""
	bridgeTokenWarnOnly = false
	t.Cleanup(func() {
		storeDir = origStoreDir
		bridgeToken = origToken
		bridgeTokenWarnOnly = origWarn
	})

	store, err := NewMessageStore()
	if err != nil {
		t.Fatalf("NewMessageStore: %v", err)
	}
	defer store.Close()

	mux := newRESTMux(nil, store)

	// /api/send with nil client returns 500 JSON cleanly.
	req := httptest.NewRequest(http.MethodPost, "/api/send", bytes.NewBufferString(`{"recipient":"15550100001@s.whatsapp.net","message":"hi"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("/api/send code = %d, want 500", rec.Code)
	}

	// /api/refetch-caption with nil client returns 200 with error field cleanly.
	req = httptest.NewRequest(http.MethodPost, "/api/refetch-caption", bytes.NewBufferString(`{"messages":[{"chat_jid":"15550100001@s.whatsapp.net","message_id":"m1"}]}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/refetch-caption code = %d, want 200", rec.Code)
	}
	var capResp struct {
		OK      bool `json:"ok"`
		Results []struct {
			Error string `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &capResp); err != nil {
		t.Fatalf("decode refetch-caption: %v", err)
	}
	if !capResp.OK || len(capResp.Results) != 1 || capResp.Results[0].Error != "client not connected" {
		t.Fatalf("unexpected refetch-caption body: %s", rec.Body.String())
	}

	// /api/download with complete metadata but uncached file and nil client returns 500 cleanly.
	if err := store.StoreChat("15550100001@s.whatsapp.net", "Alice", time.Unix(1700000000, 0).UTC()); err != nil {
		t.Fatalf("StoreChat: %v", err)
	}
	if err := store.StoreMessage("m-img", "15550100001@s.whatsapp.net", "15550100001", "pic", time.Unix(1700000000, 0).UTC(), false, "image", "missing.jpg", "https://example.invalid/media.enc", []byte{1}, []byte{2}, []byte{3}, 10); err != nil {
		t.Fatalf("StoreMessage: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/download", bytes.NewBufferString(`{"message_id":"m-img","chat_jid":"15550100001@s.whatsapp.net"}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("/api/download code = %d, want 500", rec.Code)
	}
}
