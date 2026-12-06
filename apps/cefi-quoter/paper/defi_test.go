package paper

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/quoter"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
)

// A paper DeFi buy is priced off the reference with the gap, pays from the paper USDC, settles to a
// simulated wallet, and lands on the paper exchange when allocated.
func TestPaperDefiTopUp(t *testing.T) {
	d := decimal.RequireFromString
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "SOL": d("0")})
	x.OnTick("SOL-USDC", reference.Tick{Mid: d("100"), Bid: d("99.9"), Ask: d("100.1"), Time: time.Now()})
	defi := x.Defi(-200) // 2% under the reference
	defi.FeeBps, defi.Settle, defi.AllocateAfter = 0, 0, 0
	ctx := context.Background()

	l, _ := defi.Listing(ctx, quoter.Market{Symbol: "SOL-USDC", BaseAssetID: "SOL", BaseSymbol: "SOL"})
	q, err := defi.QuoteBuy(ctx, l, d("98"))
	if err != nil || !q.Price().Equal(d("98")) || !q.Receive.Equal(d("1")) {
		t.Fatalf("quote %+v %v", q, err)
	}
	if err := defi.Execute(ctx, q); err != nil {
		t.Fatal(err)
	}
	if got := x.Holdings()["USDC"]; !got.Equal(d("902")) {
		t.Fatalf("USDC after the buy: %s", got)
	}
	o, _ := defi.Order(ctx, q.OrderID)
	if o.Status != "complete" || !o.Executed.Equal(d("1")) {
		t.Fatalf("order %+v", o)
	}
	a, err := defi.Allocate(ctx, l, o.Executed)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ = defi.Allocation(ctx, a.ID); a.Status != "completed" || !x.Holdings()["SOL"].Equal(d("1")) {
		t.Fatalf("allocation %+v, SOL %s", a, x.Holdings()["SOL"])
	}
	// Allocating again finds nothing left in the wallet.
	if _, err := defi.Allocate(ctx, l, d("1")); err == nil {
		t.Fatal("allocated the same SOL twice")
	}
}
