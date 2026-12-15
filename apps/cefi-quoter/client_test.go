package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func TestResolveClientWithAnHMACKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(file, []byte(`{"key_id":"42","hmac_secret":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := tm.LoadAPIKey(file)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mnemonic") == "TRUEXMM" {
			_, _ = w.Write([]byte(`{"data":[{"id":"1234567890123456789"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	tokens := tm.NewTokenSource(key, "http://127.0.0.1:1")
	rest := tm.NewREST(srv.URL, tokens)
	ctx := context.Background()

	if _, err := resolveClient(ctx, Config{}, key, tokens, rest); err == nil {
		t.Fatal("an HMAC key without TM_CLIENT or TM_CLIENT_ID should fail, not take the organization's first client")
	}
	if id, err := resolveClient(ctx, Config{Client: "TRUEXMM"}, key, tokens, rest); err != nil || id != "1234567890123456789" {
		t.Fatalf("TM_CLIENT=TRUEXMM resolved to %q, %v", id, err)
	}
	if _, err := resolveClient(ctx, Config{Client: "NOPE"}, key, tokens, rest); err == nil {
		t.Fatal("an unknown mnemonic should fail")
	}
	if id, _ := resolveClient(ctx, Config{ClientID: "9", Client: "TRUEXMM"}, key, tokens, rest); id != "9" {
		t.Fatalf("TM_CLIENT_ID should win, got %q", id)
	}
}
