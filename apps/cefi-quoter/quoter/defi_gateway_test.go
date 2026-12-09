package quoter

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// gatewayDefi is a GatewayDefi against a test gateway that answers with handler.
func gatewayDefi(t *testing.T, handler http.HandlerFunc) *GatewayDefi {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := priv.Bytes()
	file, _ := json.Marshal(map[string]any{
		"key_id":      "11112222-3333-4444-8555-666677778888",
		"private_key": map[string]string{"kty": "EC", "crv": "P-256", "d": base64.RawURLEncoding.EncodeToString(raw)},
	})
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := tm.LoadAPIKey(path)
	if err != nil {
		t.Fatal(err)
	}
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":"3600"}`)
	}))
	t.Cleanup(auth.Close)
	gw := httptest.NewServer(handler)
	t.Cleanup(gw.Close)
	return &GatewayDefi{Gateway: tm.NewGateway(gw.URL, tm.NewTokenSource(key, auth.URL), key)}
}

// Allocating USDC can need a bridge: the gateway creates it funding, with payloads to sign within
// 3 minutes. The venue signs them at once, one signature per payload, and hands back the
// allocation as it stands after, for the top-up to follow as before.
func TestGatewayDefiSignsAFundingAllocation(t *testing.T) {
	var sigs []string
	g := gatewayDefi(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Method + " " + r.URL.Path {
		case "POST /custody/allocations":
			_, _ = io.WriteString(w, `{"id":"al1","status":"funding","payloads":[{"payload":"p1"},{"payload":"p2"},{"payload":"p3"}]}`)
		case "POST /custody/allocations/al1/execute":
			var b struct {
				Signatures []string `json:"signatures"`
			}
			_ = json.Unmarshal(body, &b)
			sigs = b.Signatures
			_, _ = io.WriteString(w, `{"id":"al1","status":"allocating"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err := g.Allocate(ctx, DefiListing{AssetID: "usdc", Decimals: 6}, d("304.75"))
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != "al1" || a.Status != "allocating" || len(sigs) != 3 {
		t.Fatalf("allocation %+v, %d signatures", a, len(sigs))
	}
}

// A buy's allocation (the base asset) needs no signing: no execute call.
func TestGatewayDefiLeavesAPlainAllocation(t *testing.T) {
	g := gatewayDefi(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/custody/allocations" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"id":"al2","status":"allocating"}`)
	})
	a, err := g.Allocate(context.Background(), DefiListing{AssetID: "btc", Decimals: 8}, d("0.0061"))
	if err != nil || a.Status != "allocating" {
		t.Fatalf("allocation %+v, %v", a, err)
	}
}

// If the execute fails, so does the allocation, and the top-up says to allocate from the console.
func TestGatewayDefiFundingExecuteFails(t *testing.T) {
	g := gatewayDefi(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/execute") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"signature count mismatch"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"al1","status":"funding","payloads":[{"payload":"p1"}]}`)
	})
	if _, err := g.Allocate(context.Background(), DefiListing{AssetID: "usdc", Decimals: 6}, d("10")); err == nil || !strings.Contains(err.Error(), "signing the allocation") {
		t.Fatalf("want a signing error, got %v", err)
	}
}
