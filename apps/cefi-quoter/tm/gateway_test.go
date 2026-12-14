package tm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) (*APIKey, *ecdsa.PrivateKey) {
	t.Helper()
	dir := t.TempDir()
	priv := writeTestKey(t, dir)
	key, err := LoadAPIKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	return key, priv
}

// A wallet stamp is base64url JSON { publicKey, signature, scheme }: the compressed public key and a
// DER signature over the payload's bytes, both hex.
func TestStampVerifies(t *testing.T) {
	key, priv := testKey(t)
	payload := `{"unsigned":"tx bytes"}`
	raw, err := base64.RawURLEncoding.DecodeString(key.Stamp(payload))
	if err != nil {
		t.Fatalf("stamp is not base64url without padding: %v", err)
	}
	if !strings.HasPrefix(string(raw), `{"publicKey":`) {
		t.Fatalf("stamp fields out of order: %s", raw)
	}
	var stamp struct{ PublicKey, Signature, Scheme string }
	if err := json.Unmarshal(raw, &stamp); err != nil {
		t.Fatal(err)
	}
	if stamp.Scheme != "SIGNATURE_SCHEME_TK_API_P256" {
		t.Fatalf("scheme %q", stamp.Scheme)
	}
	pub, _ := hex.DecodeString(stamp.PublicKey)
	if len(pub) != 33 || (pub[0] != 2 && pub[0] != 3) {
		t.Fatalf("public key isn't compressed: %x", pub)
	}
	x, y := elliptic.UnmarshalCompressed(elliptic.P256(), pub)
	if x == nil || x.Cmp(priv.X) != 0 || y.Cmp(priv.Y) != 0 {
		t.Fatal("public key isn't the API key's")
	}
	sig, _ := hex.DecodeString(stamp.Signature)
	digest := sha256.Sum256([]byte(payload))
	if !ecdsa.VerifyASN1(&priv.PublicKey, digest[:], sig) {
		t.Fatal("signature doesn't verify as DER over the payload")
	}
}

// A DeFi buy is sized in the quote currency, carries no CeFi timestamp header, and executes with one
// stamp per payload.
func TestGatewayQuoteAndExecute(t *testing.T) {
	key, _ := testKey(t)
	var created, executed map[string]any
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":"3600"}`)
	}))
	defer auth.Close()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-truex-auth-timestamp") != "" {
			t.Errorf("gateway request carries the CeFi timestamp header")
		}
		if r.Header.Get("authorization") != "Bearer tok" {
			t.Errorf("authorization %q", r.Header.Get("authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /orders":
			_ = json.Unmarshal(body, &created)
			_, _ = io.WriteString(w, `{"order_id":"o1","venue":"defi","payloads":[{"payload":"p1"},{"payload":"p2"}],"quote":{"qty":"100","qty_out":"1.4","fee":"0.1","fee_asset":"USDC"}}`)
		case "POST /orders/o1/execute":
			_ = json.Unmarshal(body, &executed)
			_, _ = io.WriteString(w, `{"status":"pending"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer gw.Close()

	g := NewGateway(gw.URL, NewTokenSource(key, auth.URL), key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q, err := g.QuoteDefiBuy(ctx, "sol-asset", "100")
	if err != nil {
		t.Fatal(err)
	}
	if created["side"] != "buy" || created["qty_unit"] != "quote" || created["qty"] != "100" || created["venue"] != "defi" || created["asset_id"] != "sol-asset" {
		t.Fatalf("order body %v", created)
	}
	if q.Quote.QtyOut != "1.4" || len(q.Payloads) != 2 {
		t.Fatalf("quote %+v", q)
	}
	if err := g.ExecuteDefi(ctx, q); err != nil {
		t.Fatal(err)
	}
	sigs, _ := executed["signatures"].([]any)
	if len(sigs) != 2 || executed["auth_type"] != "api_key" {
		t.Fatalf("execute body %v", executed)
	}
}

// An allocation that has to bridge first comes back funding with payloads: ExecuteAllocation stamps
// each, in order, and returns the allocation as it stands after.
func TestGatewayExecuteAllocationSignsEachPayload(t *testing.T) {
	key, priv := testKey(t)
	var executed struct {
		Signatures []string `json:"signatures"`
		AuthType   string   `json:"auth_type"`
	}
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":"3600"}`)
	}))
	defer auth.Close()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /custody/allocations":
			_, _ = io.WriteString(w, `{"id":"al1","status":"funding","asset_id":"usdc","amount":"304.75","payloads":[{"kind":"bridge","digest":"d1","payload":"p1"},{"kind":"grant","digest":"d2","payload":"p2"}]}`)
		case "POST /custody/allocations/al1/execute":
			_ = json.Unmarshal(body, &executed)
			_, _ = io.WriteString(w, `{"id":"al1","status":"allocating"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer gw.Close()

	g := NewGateway(gw.URL, NewTokenSource(key, auth.URL), key)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := g.Allocate(ctx, "usdc", "304.75")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != "funding" || len(m.Payloads) != 2 {
		t.Fatalf("allocation %+v", m)
	}
	after, err := g.ExecuteAllocation(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != "al1" || after.Status != "allocating" {
		t.Fatalf("after execute %+v", after)
	}
	if executed.AuthType != "api_key" || len(executed.Signatures) != 2 {
		t.Fatalf("execute body %+v", executed)
	}
	for i, payload := range []string{"p1", "p2"} {
		raw, _ := base64.RawURLEncoding.DecodeString(executed.Signatures[i])
		var stamp struct{ Signature string }
		_ = json.Unmarshal(raw, &stamp)
		sig, _ := hex.DecodeString(stamp.Signature)
		digest := sha256.Sum256([]byte(payload))
		if !ecdsa.VerifyASN1(&priv.PublicKey, digest[:], sig) {
			t.Fatalf("signature %d isn't over payload %q", i, payload)
		}
	}
}
