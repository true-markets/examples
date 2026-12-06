package paper

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/quoter"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func d(s string) decimal.Decimal { return decimal.RequireFromString(s) }

// The reason the quoter modifies instead of canceling and re-placing: with the whole balance
// deployed, moving an order in place works, and cancel-then-new doesn't until the cancel lands.
func TestModifyReusesTheHold(t *testing.T) {
	ctx := context.Background()
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "BTC": d("0")})
	l := x.Listings()[0]
	m := quoter.Market{Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID}
	tx := x.Transport(m)

	book := quoter.NewBook("cq", l.InstrumentID)
	o := book.BeginCreate(quoter.Buy, 0, d("100"), d("10")) // holds all 1000 USDC
	if _, err := tx.Create(ctx, o); err != nil {
		t.Fatal(err)
	}

	// A second order of the same size has nothing to hold: rejected. This is what cancel-then-new
	// runs into when the new order beats the cancel.
	o2 := book.BeginCreate(quoter.Buy, 0, d("99"), d("10"))
	if _, err := tx.Create(ctx, o2); err == nil {
		t.Fatal("a new order with no free balance should be rejected")
	}

	// Moving the first order down in place needs no extra funds.
	if err := tx.Modify(ctx, o.ExternalID, "", "", d("99"), d("10")); err != nil {
		t.Fatal(err)
	}
	b, _ := x.Balances(ctx)
	for _, a := range b.Balances {
		if a.AssetID == "USDC" && a.OrderHold != "990" {
			t.Fatalf("hold after modify %s, want 990", a.OrderHold)
		}
	}
}

func TestListings(t *testing.T) {
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1"), "ETH": d("1"), "BTC": d("1")})
	ls := x.Listings()
	if len(ls) != 2 || ls[0].Symbol != "BTC-USDC" || ls[0].Reference != "BTC-USD" || ls[1].Symbol != "ETH-USDC" {
		t.Fatalf("%+v", ls)
	}
	if _, err := ParseBalances("USDC=10, BTC=x"); err == nil {
		t.Fatal("bad amount accepted")
	}
}

// A take fills against the reference's best price on the other side, up to the size shown there,
// and the rest is canceled: it never rests.
func TestTakeFillsAgainstTheReferenceBook(t *testing.T) {
	ctx := context.Background()
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "BTC": d("1")})
	var msgs []tm.Message
	var mu sync.Mutex
	x.Latency = 0
	x.OnDropCopy = func(m tm.Message) { mu.Lock(); msgs = append(msgs, m); mu.Unlock() }
	var ebbo tm.Message
	x.OnMarket = func(m tm.Message) { ebbo = m }
	l := x.Listings()[0]
	m := quoter.Market{Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID}
	x.OnTick(l.Symbol, reference.Tick{Bid: d("100"), Ask: d("101"), BidSize: d("0.3"), AskSize: d("5")})
	if !strings.Contains(string(ebbo.Data), `"price":"100"`) || !strings.Contains(string(ebbo.Data), `"qty":"0.3"`) {
		t.Fatalf("EBBO %s", ebbo.Data)
	}

	book := quoter.NewBook("cq", l.InstrumentID)
	o := book.BeginTake(quoter.Sell, d("100"), d("0.5"), quoter.ProfitTake) // only 0.3 is bid
	if _, err := x.Transport(m).Create(ctx, o); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(msgs) != 2 || !strings.Contains(string(msgs[0].Data), `"executed_qty":"0.3"`) || !strings.Contains(string(msgs[1].Data), `"CANCELED"`) {
		t.Fatalf("want a 0.3 fill then the rest canceled, got %d messages", len(msgs))
	}
	b, _ := x.Balances(ctx)
	for _, a := range b.Balances {
		if a.AssetID == "BTC" && a.Balance != "0.7" || a.AssetID == "USDC" && a.Balance != "1030" {
			t.Fatalf("balances after the take: %s %s", a.AssetID, a.Balance)
		}
		if a.OrderHold != "0" {
			t.Fatalf("a take left a hold: %s %s", a.AssetID, a.OrderHold)
		}
	}
}

// A resting order filled by the reference market pays the maker fee out of the quote balance and
// is listed with it, as GET /orders/trade lists fills; every tick also goes out as DEPTH.
func TestFillsPayFeesAndAreListed(t *testing.T) {
	ctx := context.Background()
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "BTC": d("0")})
	x.MakerFeeBps, x.TakerFeeBps = d("2"), d("5")
	var depth []tm.Message
	x.OnMarket = func(m tm.Message) {
		if m.Channel == "DEPTH" {
			depth = append(depth, m)
		}
	}
	l := x.Listings()[0]
	m := quoter.Market{Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID}
	o := quoter.NewBook("cq", l.InstrumentID).BeginCreate(quoter.Buy, 0, d("100"), d("2"))
	id, err := x.Transport(m).Create(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	x.OnTick(l.Symbol, reference.Tick{Bid: d("98"), Ask: d("99"), BidSize: d("1"), AskSize: d("1"), Mid: d("98.5")})

	fills, _ := x.Trades(ctx, 1)
	if len(fills) != 1 || string(fills[0].OrderID) != id || fills[0].FeeBps != "2" || fills[0].Liquidity != "MAKER" {
		t.Fatalf("fills %+v", fills)
	}
	if got := x.Holdings()["USDC"]; !got.Equal(d("799.96")) { // 1000 - 200 - 0.04
		t.Fatalf("USDC %s", got)
	}
	if len(depth) != 1 || depth[0].Update != "SNAPSHOT" {
		t.Fatalf("depth %+v", depth)
	}
}

// The stuck bid for watching the DeFi arb: parked over the reference at the first tick, shown as
// the best bid, sold into first, and gone once sold out.
func TestStuckBid(t *testing.T) {
	ctx := context.Background()
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "BTC": d("1")})
	x.Latency = 0
	x.StuckBidBps, x.StuckUSD = 100, d("101")
	var mu sync.Mutex
	var ebbo tm.Message
	x.OnDropCopy = func(tm.Message) {}
	x.OnMarket = func(m tm.Message) {
		mu.Lock()
		if m.Channel == "EBBO" {
			ebbo = m
		}
		mu.Unlock()
	}
	l := x.Listings()[0]
	m := quoter.Market{Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID}
	tick := func(mid string) {
		x.OnTick(l.Symbol, reference.Tick{Mid: d(mid), Bid: d(mid).Sub(d("0.5")), Ask: d(mid).Add(d("0.5")), BidSize: d("3"), AskSize: d("3")})
	}
	tick("100")
	tick("99") // it doesn't follow the reference down
	mu.Lock()
	if !strings.Contains(string(ebbo.Data), `"price":"101"`) || !strings.Contains(string(ebbo.Data), `"qty":"1"`) {
		t.Fatalf("EBBO %s", ebbo.Data)
	}
	mu.Unlock()
	book := quoter.NewBook("cq", l.InstrumentID)
	if _, err := x.Transport(m).Create(ctx, book.BeginTake(quoter.Sell, d("101"), d("0.4"), quoter.ArbTake)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	tick("99")
	mu.Lock()
	if !strings.Contains(string(ebbo.Data), `"qty":"0.6"`) {
		t.Fatalf("after selling 0.4: %s", ebbo.Data)
	}
	mu.Unlock()
	if _, err := x.Transport(m).Create(ctx, book.BeginTake(quoter.Sell, d("101"), d("0.6"), quoter.ArbTake)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	tick("99")
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(string(ebbo.Data), `"price":"98.5"`) {
		t.Fatalf("sold out, the reference's bid should be back: %s", ebbo.Data)
	}
}

// The stuck ask, the other way: parked under the reference, shown as the best ask, bought first.
func TestStuckAsk(t *testing.T) {
	ctx := context.Background()
	x := New("USDC", map[string]decimal.Decimal{"USDC": d("1000"), "BTC": d("1")})
	x.Latency = 0
	x.StuckAskBps, x.StuckUSD = 100, d("99")
	var mu sync.Mutex
	var ebbo tm.Message
	x.OnDropCopy = func(tm.Message) {}
	x.OnMarket = func(m tm.Message) {
		mu.Lock()
		if m.Channel == "EBBO" {
			ebbo = m
		}
		mu.Unlock()
	}
	l := x.Listings()[0]
	m := quoter.Market{Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID}
	tick := func(mid string) {
		x.OnTick(l.Symbol, reference.Tick{Mid: d(mid), Bid: d(mid).Sub(d("0.5")), Ask: d(mid).Add(d("0.5")), BidSize: d("3"), AskSize: d("3")})
	}
	tick("100")
	tick("101") // it doesn't follow the reference up
	mu.Lock()
	if !strings.Contains(string(ebbo.Data), `"price":"99"`) || strings.Contains(string(ebbo.Data), `"price":"101.5"`) {
		t.Fatalf("EBBO %s", ebbo.Data)
	}
	mu.Unlock()
	book := quoter.NewBook("cq", l.InstrumentID)
	if _, err := x.Transport(m).Create(ctx, book.BeginTake(quoter.Buy, d("99"), d("0.4"), quoter.ArbBuyTake)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	tick("101")
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(string(ebbo.Data), `"qty":"0.6"`) {
		t.Fatalf("after buying 0.4: %s", ebbo.Data)
	}
	if h := x.Holdings(); !h["BTC"].Equal(d("1.4")) {
		t.Fatalf("holdings %v", h)
	}
}
