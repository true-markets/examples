package quoter

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
)

// A book the exchange lists after the start can be added without a restart: on the next re-read,
// or straight away when you ask for it.
func TestCatalogRefresh(t *testing.T) {
	sol := Listing{Symbol: "SOL-USDC", InstrumentID: "9", BaseAssetID: "sol", QuoteAssetID: "usdc", BaseSymbol: "SOL", QuoteSymbol: "USDC", Reference: "SOL-USD"}
	var mu sync.Mutex
	listed := slices.Clone(testCatalog)
	reads := 0
	fx := newFake(map[string]string{"btc": "1", "usdc": "100000"})
	desk := NewDesk(DeskConfig{
		Mode: "paper", Environment: "test", IDPrefix: "cq", Defaults: testParams(), Catalog: testCatalog,
		Venue: fx, NewTransport: fx.transport, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		RefreshCatalog: func(context.Context) ([]Listing, error) {
			mu.Lock()
			defer mu.Unlock()
			reads++
			return slices.Clone(listed), nil
		},
	})
	fx.desk = desk
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go desk.Run(ctx)
	addBook(t, desk, "BTC-USDC", testParams())

	available := func() []string {
		var out []string
		for _, l := range desk.Status().Available {
			out = append(out, l.Symbol)
		}
		return out
	}
	if got := available(); !slices.Equal(got, []string{"ETH-USDC"}) {
		t.Fatalf("available at the start: %v", got)
	}

	// The exchange lists SOL and stops listing BTC. Asking for SOL reads the list again.
	mu.Lock()
	listed = []Listing{testCatalog[1], sol}
	mu.Unlock()
	if _, err := desk.Add(ctx, "SOL-USDC", nil, nil, false); err != nil {
		t.Fatalf("adding a book listed since the start: %v", err)
	}
	if reads != 1 {
		t.Fatalf("want one re-read, got %d", reads)
	}
	if got := available(); !slices.Equal(got, []string{"ETH-USDC"}) {
		t.Fatalf("available after adding SOL: %v", got)
	}
	// BTC is still managed, so it keeps its listing.
	if _, err := desk.SetBlend(ctx, "BTC-USDC", desk.Engine("BTC-USDC").Market().Blend); err != nil {
		t.Fatalf("a delisted book that's still added lost its listing: %v", err)
	}
	if _, err := desk.Add(ctx, "NOPE-USDC", nil, nil, false); err == nil {
		t.Fatal("added a book nobody lists")
	}
	if desk.assetNames()["sol"] != "SOL" {
		t.Fatalf("new asset not named: %v", desk.assetNames())
	}
}
