package tm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStockTicker(t *testing.T) {
	for _, c := range []struct {
		l    StockListing
		want string
		ok   bool
	}{
		{StockListing{Symbol: "GOOGLC-USDC", Slug: "alphabet-coinbase-tokenized-stock"}, "GOOGL", true},
		{StockListing{Symbol: "MUC-USDC", Slug: "micron-technology-inc-coinbase-tokenized-stock"}, "MU", true},
		{StockListing{Symbol: "NVDA-USDC", Slug: "nvidia-robinhood-token"}, "NVDA", true},
		{StockListing{Symbol: "XYZ-USDC", Slug: "xyz-someone-else"}, "", false},
		// The issuer field wins over a slug that doesn't name one.
		{StockListing{Symbol: "ANTC-USDC", Slug: "anthropic", Issuer: "coinbase"}, "ANT", true},
		{StockListing{Symbol: "HOODC-USDC", Slug: "robinhood-markets-inc-coinbase-tokenized-stock", Issuer: "coinbase"}, "HOOD", true},
		{StockListing{Symbol: "SPY-USDC", Slug: "spdr-s-p-500-etf-trust-robinhood-token", Issuer: "robinhood"}, "SPY", true},
		{StockListing{Symbol: "ANTC-USDC", Slug: "anthropic"}, "", false},
		{StockListing{Symbol: "ABC-USDC", Issuer: "someone-else"}, "", false},
	} {
		if got, ok := c.l.Ticker(); got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v", c.l.Symbol, got, ok)
		}
	}
}

// A stock's contract is the same issuer's listing of the same asset; two of them would be a guess.
func TestStockListingsFindTheContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":[
			{"venue":"cefi","cefi_instrument":"SPY-USDC","economic_asset_id":"spy","issuer":"robinhood"},
			{"venue":"defi","chain":"robinhood","address":"0xspy","economic_asset_id":"spy","issuer":"robinhood"},
			{"venue":"defi","chain":"solana","address":"SPYx","economic_asset_id":"spy","issuer":"backed"},
			{"venue":"cefi","cefi_instrument":"TWO-USDC","economic_asset_id":"two","issuer":"robinhood"},
			{"venue":"defi","chain":"robinhood","address":"0x1","economic_asset_id":"two","issuer":"robinhood"},
			{"venue":"defi","chain":"base","address":"0x2","economic_asset_id":"two","issuer":"robinhood"}]}`)
	}))
	defer srv.Close()
	got, err := StockListings(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if l := got["SPY-USDC"]; l.Chain != "robinhood" || l.Address != "0xspy" {
		t.Fatalf("SPY %+v", l)
	}
	if l := got["TWO-USDC"]; l.Address != "" {
		t.Fatalf("TWO %+v", l)
	}
}
