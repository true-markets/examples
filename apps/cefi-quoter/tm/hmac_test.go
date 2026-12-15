package tm

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// gatewaySignature is what the gateways check for an HMAC key:
// base64(HMAC-SHA256(secret, timestamp + METHOD + path[?query] + body)).
func gatewaySignature(secret, ts, method, pathQuery, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + method + pathQuery + body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func writeHMACKey(t *testing.T) *APIKey {
	t.Helper()
	file := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(file, []byte(`{"key_id":"42","hmac_secret":"s3cret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := LoadAPIKey(file)
	if err != nil {
		t.Fatal(err)
	}
	if !key.HMAC() || key.KeyID != "42" {
		t.Fatalf("loaded %+v, want an HMAC key with id 42", key)
	}
	return key
}

func TestHMACKeySignsEachRequest(t *testing.T) {
	key := writeHMACKey(t)
	type seen struct{ method, pathQuery, clientID, body string }
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pq := r.URL.Path
		if r.URL.RawQuery != "" {
			pq += "?" + r.URL.RawQuery
		}
		want := gatewaySignature("s3cret", r.Header.Get("x-truex-auth-timestamp"), r.Method, pq, string(body))
		if r.Header.Get("x-truex-auth-token") != "42" || r.Header.Get("x-truex-auth-signature") != want {
			t.Errorf("%s %s: bad HMAC headers", r.Method, pq)
		}
		if r.Header.Get("authorization") != "" {
			t.Errorf("%s %s: an HMAC request sent a bearer token", r.Method, pq)
		}
		got = append(got, seen{r.Method, r.URL.Path, r.URL.Query().Get("client_id"), string(body)})
		_, _ = w.Write([]byte(`{"data":[{"id":"7"}]}`))
	}))
	defer srv.Close()

	rest := NewREST(srv.URL+"/v1/cefi", NewTokenSource(key, "http://unused"))
	ctx := context.Background()
	if _, err := rest.Clients(ctx, "TRUEXMM"); err != nil {
		t.Fatal(err)
	}
	rest.SetClient("7")
	if _, err := rest.Clients(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := rest.do(ctx, http.MethodPost, "/orders", nil, map[string]string{"client_id": "7"}, nil); err != nil {
		t.Fatal(err)
	}

	want := []seen{
		{"GET", "/v1/cefi/clients", "", ""}, // before the client is known
		{"GET", "/v1/cefi/clients", "7", ""},
		{"POST", "/v1/cefi/orders", "", `{"client_id":"7"}`}, // a body names its own client
	}
	if len(got) != len(want) {
		t.Fatalf("got %d requests, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestHMACKeyHasNoTokens(t *testing.T) {
	tokens := NewTokenSource(writeHMACKey(t), "http://127.0.0.1:1") // unreachable: must not be called
	if tok, err := tokens.Token(context.Background()); tok != "" || err != nil {
		t.Fatalf("Token = %q, %v; want no token", tok, err)
	}
	if v, err := tokens.Claim(context.Background(), "client_id"); v != "" || err != nil {
		t.Fatalf("Claim = %q, %v; want empty", v, err)
	}
}
