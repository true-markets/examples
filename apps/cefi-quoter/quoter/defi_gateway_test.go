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

// A sale's proceeds land in the USD stablecoin on the base's chain: USDC where the chain has it
// (even beside other USD stablecoins), or else the chain's own (USDG on Robinhood Chain). A chain
// with several and no USDC doesn't guess.
func TestGatewayDefiQuoteListingPicksTheChainsStablecoin(t *testing.T) {
	catalog := `{"data":[
		{"id":"nvda-c","venue":"cefi","symbol":"NVDA","economic_asset_id":"nvda","cefi_instrument":"NVDA-USDC","order_types":["market","limit"]},
		{"id":"nvda-d","venue":"defi","symbol":"NVDA","chain":"robinhood","economic_asset_id":"nvda","order_types":["market"],"decimals":18},
		{"id":"usdg","venue":"defi","symbol":"USDG","chain":"robinhood","stable":true,"order_types":["market"],"decimals":6},
		{"id":"hood-c","venue":"cefi","symbol":"HOODC","economic_asset_id":"hood","cefi_instrument":"HOODC-USDC","order_types":["market","limit"]},
		{"id":"hood-d","venue":"defi","symbol":"HOODC","chain":"solana","economic_asset_id":"hood","order_types":["market"],"decimals":8},
		{"id":"usdc-sol","venue":"defi","symbol":"USDC","chain":"solana","stable":true,"order_types":["market"],"decimals":6},
		{"id":"pyusd-sol","venue":"defi","symbol":"PYUSD","chain":"solana","stable":true,"order_types":["market"],"decimals":6},
		{"id":"x-c","venue":"cefi","symbol":"X","economic_asset_id":"x","cefi_instrument":"X-USDC","order_types":["market","limit"]},
		{"id":"x-d","venue":"defi","symbol":"X","chain":"other","economic_asset_id":"x","order_types":["market"],"decimals":8},
		{"id":"usda","venue":"defi","symbol":"USDA","chain":"other","stable":true,"order_types":["market"],"decimals":6},
		{"id":"usdb","venue":"defi","symbol":"USDB","chain":"other","stable":true,"order_types":["market"],"decimals":6},
		{"id":"eurc","venue":"defi","symbol":"EURC","chain":"robinhood","stable":true,"order_types":["market"],"decimals":6}
	]}`
	g := gatewayDefi(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, catalog) })
	ctx := context.Background()
	pick := func(symbol, base string) (DefiListing, error) {
		m := Market{Symbol: symbol, BaseSymbol: base, QuoteSymbol: "USDC"}
		l, err := g.Listing(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		return g.QuoteListing(ctx, m, l)
	}
	if l, err := pick("NVDA-USDC", "NVDA"); err != nil || l.AssetID != "usdg" || l.Decimals != 6 {
		t.Fatalf("Robinhood Chain: %+v %v, want the USDG", l, err)
	}
	if l, err := pick("HOODC-USDC", "HOODC"); err != nil || l.AssetID != "usdc-sol" {
		t.Fatalf("Solana: %+v %v, want the USDC", l, err)
	}
	if _, err := pick("X-USDC", "X"); err == nil || !strings.Contains(err.Error(), "USDA, USDB") {
		t.Fatalf("several stablecoins: %v, want an error naming them", err)
	}
}
