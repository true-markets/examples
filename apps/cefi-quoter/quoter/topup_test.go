package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func topUpParams() Params {
	p := testParams()
	p.MaxPosition = d("0.01")
	p.TopUp, p.TopUpTriggerPct, p.TopUpTargetPct = true, 80, 30
	p.TopUpInventory = d("0.01")
	p.TopUpMinProfitBps, p.TopUpMaxPremiumBps, p.TopUpCheckSecs = 20, 50, 30
	return p
}

func ptr(x decimal.Decimal) *decimal.Decimal { return &x }

func TestPlanTopUp(t *testing.T) {
	p := topUpParams()
	in := topUpInput{Params: p, Inventory: d("0.001"), RefMid: d("50000"), FreeQuote: d("100000")}

	// 90% gone: refill to 30% gone, 0.007 BTC. The position plays no part: this one is flat.
	plan, gone, blocker := planTopUp(in)
	if blocker != "" || *gone != 90 || !plan.Qty.Equal(d("0.006")) || !plan.Spend.Equal(d("300")) {
		t.Fatalf("gone %v plan %+v %q", gone, plan, blocker)
	}
	// Out altogether.
	out := in
	out.Inventory = decimal.Zero
	if plan, gone, _ := planTopUp(out); *gone != 100 || !plan.Qty.Equal(d("0.007")) {
		t.Fatalf("empty: gone %v plan %+v", *gone, plan)
	}
	// Enough left, or more than full: nothing, and no quote.
	for _, have := range []string{"0.003", "0.02"} {
		x := in
		x.Inventory = d(have)
		if plan, _, blocker := planTopUp(x); plan != nil || !strings.Contains(blocker, "under the 80% trigger") {
			t.Fatalf("%s left: %+v %q", have, plan, blocker)
		}
	}
	// Less than $1's worth to buy: the $1 minimum.
	tiny := in
	tiny.Params.TopUpInventory, tiny.Inventory = d("0.00002"), decimal.Zero
	if plan, _, blocker := planTopUp(tiny); plan == nil || !plan.Spend.Equal(d("1")) || !plan.Qty.Equal(d("0.00002")) {
		t.Fatalf("under $1: %+v %q", plan, blocker)
	}

	// The max size, the room under the max position change and free USDC each cap it.
	x := in
	x.Params.TopUpMaxSize = d("0.002")
	if plan, _, _ := planTopUp(x); !plan.Qty.Equal(d("0.002")) {
		t.Fatalf("max size: %+v", plan)
	}
	x = in
	x.Position = d("0.007")
	if plan, _, _ := planTopUp(x); !plan.Qty.Equal(d("0.003")) {
		t.Fatalf("position room: %+v", plan)
	}
	x.Position = d("0.01")
	if plan, _, blocker := planTopUp(x); plan != nil || !strings.Contains(blocker, "max position change") {
		t.Fatalf("no position room: %+v %q", plan, blocker)
	}
	x = in
	x.FreeQuote = d("150")
	if plan, _, _ := planTopUp(x); !plan.Spend.Equal(d("150")) || !plan.Qty.Equal(d("0.003")) {
		t.Fatalf("free USDC: %+v", plan)
	}
	x.FreeQuote = d("0.5")
	if _, _, blocker := planTopUp(x); blocker != "no free USDC to pay for a top-up" {
		t.Fatalf("no USDC: %q", blocker)
	}
	// Nothing to measure against until the full inventory is set.
	x = in
	x.Params.TopUpInventory = decimal.Zero
	if plan, _, blocker := planTopUp(x); plan != nil || !strings.Contains(blocker, "topUpInventory") {
		t.Fatalf("no full inventory: %+v %q", plan, blocker)
	}
}

func TestJudgeQuote(t *testing.T) {
	p := topUpParams()
	ref := d("150")
	q := DefiQuote{OrderID: "o", Spend: d("150.3"), Receive: d("1"), Executable: true} // 20 bps over, all in
	// 20 bps of DeFi cost, 20 of profit and 5 of maker fee: an ask about 45 over pays for it.
	if ask, reason := judgeQuote(q, ref, p, 5); reason != "" || *ask < 45 || *ask > 45.1 {
		t.Fatalf("within the premium: %v %q", ask, reason)
	}
	if _, reason := judgeQuote(q, ref, p, 15); !strings.Contains(reason, "most allowed is 50") {
		t.Fatalf("over the premium: %q", reason)
	}
	if _, reason := judgeQuote(q, decimal.Zero, p, 0); reason != "no reference price" {
		t.Fatalf("no reference: %q", reason)
	}
	q.Issues = []string{"high price impact"}
	if _, reason := judgeQuote(q, ref, p, 0); !strings.Contains(reason, "high price impact") {
		t.Fatalf("flagged quote: %q", reason)
	}
}

// Asks held to the replacement cost move out together, keep their spacing, leave the bids alone,
// and thin out to half of what's left each.
func TestLadderAskFloor(t *testing.T) {
	in := LadderInput{Reference: d("50000"), Params: testParams(), BudgetQuote: d("100000"), BudgetBase: d("0.001"), Fees: FeeRates{MakerBps: 2, SetterBps: 2}}
	plain := BuildLadder(in)
	in.AskFloor, in.ThinAsks = d("50250"), true
	l := BuildLadder(in)
	if p := l.Asks[0].Price; p.LessThan(d("50250")) || p.GreaterThan(d("50251")) {
		t.Fatalf("first ask at %s", p)
	}
	if len(l.Asks) != 2 || !l.Asks[0].Qty.Equal(d("0.0005")) || !l.Asks[1].Price.GreaterThan(l.Asks[0].Price) {
		t.Fatalf("asks %+v", l.Asks)
	}
	if len(plain.Asks) != 1 || !l.Bids[0].Price.Equal(plain.Bids[0].Price) || !l.Bids[0].Qty.Equal(plain.Bids[0].Qty) {
		t.Fatalf("bids moved: %+v, was %+v", l.Bids, plain.Bids)
	}
	// A floor under where the ask already sits changes nothing.
	in.AskFloor, in.ThinAsks = d("50010"), false
	if got := BuildLadder(in).Asks[0].Price; !got.Equal(plain.Asks[0].Price) {
		t.Fatalf("a low floor moved the ask to %s", got)
	}
	// Down to one minimum order's worth, it still shows an ask.
	in.ThinAsks, in.BudgetBase = true, MinSize(d("50060"))
	if l := BuildLadder(in); len(l.Asks) != 1 {
		t.Fatalf("the last ask went: %+v", l.Asks)
	}
}

func TestDefiBudget(t *testing.T) {
	b := NewDefiBudget(2)
	for i := 0; i < 2; i++ {
		if ok, _ := b.Take(); !ok {
			t.Fatalf("quote %d refused", i)
		}
	}
	if ok, wait := b.Take(); ok || wait <= 0 || wait > time.Minute {
		t.Fatalf("third quote in a minute: %v %v", ok, wait)
	}
	if b.Limited() != time.Minute || b.Limited() != 2*time.Minute {
		t.Fatal("a second 429 soon after should double the pause")
	}
	if s := b.Status(); s.PausedMs <= 0 || s.Limited != 2 {
		t.Fatalf("status %+v", s)
	}
	if ok, _ := NewDefiBudget(0).Take(); ok {
		t.Fatal("0 a minute should mean no quotes")
	}
}

// fakeDefi is a DeFi venue that settles at once, with a price the test sets. Allocations credit the
// fake exchange's balance.
type fakeDefi struct {
	fx    *fakeExchange
	mu    sync.Mutex
	price decimal.Decimal
	fee   decimal.Decimal // in USDC, out of the spend
	log   []string
	moves map[string]decimal.Decimal
	n     int
	// allocErr fails every allocation, as one whose signing the gateway refused would.
	allocErr error
	// stable, when set, is the chain's USD stablecoin a sale pays out in (USDG on Robinhood
	// Chain): allocating it bridges to USDC, credited to the fake exchange's "usdc".
	stable    *DefiListing
	allocated []string // the symbol of every allocation
	// rejectAllocs is how many allocations, from the first, the exchange rejects (crediting nothing).
	rejectAllocs int
}

func (f *fakeDefi) Listing(_ context.Context, m Market) (DefiListing, error) {
	return DefiListing{AssetID: m.BaseAssetID, Symbol: m.BaseSymbol, Chain: "solana", Decimals: 8}, nil
}

func (f *fakeDefi) QuoteBuy(_ context.Context, _ DefiListing, spend decimal.Decimal) (DefiQuote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.log = append(f.log, "quote")
	return DefiQuote{OrderID: fmt.Sprint("o", f.n), Spend: spend, Receive: spend.Sub(f.fee).Div(f.price).Truncate(8), Fee: f.fee, Executable: true}, nil
}

func (f *fakeDefi) QuoteSell(_ context.Context, _ DefiListing, qty decimal.Decimal) (DefiQuote, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.log = append(f.log, "quote sell")
	return DefiQuote{OrderID: fmt.Sprint("o", f.n), Sell: true, Spend: qty, Receive: qty.Mul(f.price).Sub(f.fee), Fee: f.fee, Executable: true}, nil
}

func (f *fakeDefi) QuoteListing(_ context.Context, m Market, _ DefiListing) (DefiListing, error) {
	if f.stable != nil {
		return *f.stable, nil
	}
	return DefiListing{AssetID: m.QuoteAssetID, Symbol: m.QuoteSymbol, Chain: "solana", Decimals: 6}, nil
}

func (f *fakeDefi) Execute(context.Context, DefiQuote) error {
	f.mu.Lock()
	f.log = append(f.log, "execute")
	f.mu.Unlock()
	return nil
}

func (f *fakeDefi) Order(context.Context, string) (DefiOrder, error) {
	return DefiOrder{Status: "complete", TxHash: "0xabc"}, nil
}

func (f *fakeDefi) Allocate(_ context.Context, l DefiListing, amount decimal.Decimal) (Allocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.allocErr != nil {
		f.log = append(f.log, "allocate failed")
		return Allocation{}, f.allocErr
	}
	f.n++
	id := fmt.Sprint("a", f.n)
	if f.rejectAllocs > 0 {
		f.rejectAllocs--
		f.log = append(f.log, "allocate rejected")
		return Allocation{ID: id, Status: "rejected", Failure: "cefi REJECTED"}, nil
	}
	f.moves[id] = amount
	f.log = append(f.log, "allocate")
	f.allocated = append(f.allocated, l.Symbol)
	credit := l.AssetID
	if f.stable != nil && l.AssetID == f.stable.AssetID {
		credit = "usdc"
	}
	f.fx.mu.Lock()
	f.fx.balances[credit] = f.fx.balances[credit].Add(amount)
	f.fx.mu.Unlock()
	return Allocation{ID: id, Status: "allocating"}, nil
}

func (f *fakeDefi) Allocation(_ context.Context, id string) (Allocation, error) {
	return Allocation{ID: id, Status: "completed"}, nil
}

func (f *fakeDefi) count(what string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, x := range f.log {
		if x == what {
			n++
		}
	}
	return n
}

// aside is the USDC the ledger has set aside for top-ups.
func aside(desk *Desk) decimal.Decimal {
	for _, a := range desk.Ledger().Snapshot(nil) {
		if a.AssetID == "usdc" {
			return a.Aside
		}
	}
	return decimal.Zero
}

func startTopUpDesk(t *testing.T, fx *fakeExchange, defi DefiVenue, perMin int) *Desk {
	t.Helper()
	tick0, poll0 := topUpTick, topUpPollEvery
	topUpTick, topUpPollEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { topUpTick, topUpPollEvery = tick0, poll0 })
	desk := NewDesk(DeskConfig{
		Mode: "paper", Environment: "test", IDPrefix: "cq", Defaults: testParams(), Catalog: testCatalog,
		Venue: fx, NewTransport: fx.transport, Defi: defi, DefiQuotesPerMin: perMin,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	fx.desk = desk
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go desk.Run(ctx)
	for _, c := range []string{ConnDropCopy, ConnMarket, ConnReference} {
		desk.SetConn(c, true, "")
	}
	return desk
}

// shortBook adds a quoting book that sold 90% of its max position change well under today's price,
// with the CeFi best ask at ask. That sale price must not keep it from buying.
func shortBook(t *testing.T, desk *Desk, symbol, ref, mid, ask string, p Params) *Engine {
	t.Helper()
	e := addBook(t, desk, symbol, p)
	e.mu.Lock()
	e.pos.qty, e.pos.avgCost = p.MaxPosition.Mul(d("-0.9")), d(mid).Mul(d("0.8"))
	e.mu.Unlock()
	tick(desk, ref, mid)
	var ebbo tm.EBBO
	ebbo.Info.BestAsk = &struct {
		Price string `json:"price"`
		Qty   string `json:"qty"`
	}{ask, "1"}
	e.OnEBBO(ebbo)
	e.SetEnabled(true)
	return e
}

func TestTopUpBuysOnDefiAndAllocates(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())

	waitFor(t, "the top-up to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	h := s.TopUp.History[0]
	if h.Stage != StageDone || h.TxHash != "0xabc" || h.Allocated == nil || h.EdgeBps != 200 {
		t.Fatalf("top-up %+v", h)
	}
	// It refilled to the 30% target, over what the position sold at, and counted it on the book.
	if !s.Position.Qty.Equal(d("-0.002")) || s.Stats.TopUps != 1 || s.Stats.TopUpQuotes != 1 {
		t.Fatalf("position %s, stats %+v", s.Position.Qty, s.Stats)
	}
	if defi.count("quote") != 1 || defi.count("execute") != 1 || defi.count("allocate") != 1 {
		t.Fatalf("defi calls %v", defi.log)
	}
	trades := desk.Trades(0).Trades
	if len(trades) != 1 || trades[0].Kind != TopUpKind || trades[0].Side != Buy {
		t.Fatalf("journal %+v", trades)
	}
	// The allocated BTC is on CeFi, and the USDC set aside comes back once a balance read has
	// seen it spent.
	fx.mu.Lock()
	btc := fx.balances["btc"]
	fx.mu.Unlock()
	if !btc.Equal(d("0.007")) {
		t.Fatalf("allocated %s BTC", btc)
	}
	waitFor(t, "the set-aside USDC back", func() bool { return aside(desk).IsZero() })
	// Now 30% gone: under the trigger, so no more quotes.
	tick(desk, "BTC-USD", "50000")
	time.Sleep(100 * time.Millisecond)
	if defi.count("quote") != 1 || !strings.Contains(e.Status().TopUp.Blocker, "under the 80% trigger") {
		t.Fatalf("quoted again: %v, blocker %q", defi.log, e.Status().TopUp.Blocker)
	}
	// The desk's totals count the quote and the buy too.
	if tot := desk.Status().Totals[0].Stats; tot.TopUpQuotes != 1 || tot.TopUps != 1 {
		t.Fatalf("totals: %d quotes, %d top-ups", tot.TopUpQuotes, tot.TopUps)
	}
}

// Every book's stock is measured the same way, with top-ups on or off: against the full inventory, or
// the max position change when that isn't set.
func TestSummaryStock(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "0.004", "usdc": "100000"}))
	p := topUpParams()
	p.TopUp, p.TopUpInventory, p.MaxPosition = false, d("0.008"), d("0.01")
	e := addBook(t, desk, "BTC-USDC", p)
	tick(desk, "BTC-USD", "50000")
	waitFor(t, "the stock", func() bool { return e.Summary().Stock != nil })
	if s := e.Summary().Stock; s.Basis != "topUpInventory" || s.LeftPct != 50 || s.LowPct != 20 || s.RefillPct != 70 {
		t.Fatalf("against the full inventory: %+v", s)
	}
	set := func(full, limit string) *Stock {
		e.mu.Lock()
		e.params.TopUpInventory, e.params.MaxPosition = d(full), d(limit)
		e.mu.Unlock()
		return e.Summary().Stock
	}
	if s := set("0", "0.01"); s == nil || s.Basis != "maxPosition" || s.LeftPct != 40 {
		t.Fatalf("against the max position change: %+v", s)
	}
	if s := set("0", "0"); s != nil {
		t.Fatalf("with neither: %+v", s)
	}
}

// Cash is measured like stock: what the book can bid with, its own bids' holds included, against its
// cap, or the value of its target inventory with no cap.
func TestSummaryCash(t *testing.T) {
	fx := newFake(map[string]string{"btc": "1", "usdc": "60"})
	desk := startDesk(t, fx)
	p := topUpParams()
	p.TopUp, p.TopUpInventory, p.MaxQuoteAlloc = false, d("0.002"), d("80")
	e := addBook(t, desk, "BTC-USDC", p)
	tick(desk, "BTC-USD", "50000")
	waitFor(t, "the cash", func() bool { return e.Summary().Cash != nil })
	if c := e.Summary().Cash; c.Basis != "maxQuoteAlloc" || !c.Have.Equal(d("60")) || c.LeftPct != 75 {
		t.Fatalf("under the cap: %+v", c)
	}
	// Money in bids still counts.
	e.SetEnabled(true)
	waitFor(t, "a bid", func() bool { return e.Summary().HeldQuote.IsPositive() })
	if c := e.Summary().Cash; !c.Have.Equal(d("60")) || c.LeftPct != 75 {
		t.Fatalf("with bids out: %+v", c)
	}
	set := func(alloc, full, limit string) *Stock {
		e.mu.Lock()
		e.params.MaxQuoteAlloc, e.params.TopUpInventory, e.params.MaxPosition = d(alloc), d(full), d(limit)
		e.mu.Unlock()
		return e.Summary().Cash
	}
	if c := set("40", "0.002", "0.01"); !c.Have.Equal(d("40")) || c.LeftPct != 100 {
		t.Fatalf("over the cap: %+v", c)
	}
	if c := set("0", "0.002", "0.01"); c.Basis != "topUpInventory" || !c.Target.Equal(d("100")) || c.LeftPct != 60 {
		t.Fatalf("no cap: %+v", c)
	}
	if c := set("0", "0", "0"); c != nil {
		t.Fatalf("nothing to measure against: %+v", c)
	}
}

func TestTopUpDeclinesADearQuoteAndWaits(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50800"), moves: map[string]decimal.Decimal{}} // 160 bps over the reference
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())

	waitFor(t, "a quote", func() bool { return e.Status().TopUp.Last != nil })
	v := e.Status().TopUp
	if v.Last.Bought || !strings.Contains(v.Last.Decision, "most allowed is 50") || v.Current != nil {
		t.Fatalf("should decline: %+v", v.Last)
	}
	if defi.count("execute") != 0 {
		t.Fatal("executed a quote that was too dear")
	}
	// The USDC it set aside is back at once, and it waits the check interval before asking again.
	if !aside(desk).IsZero() {
		t.Fatalf("%s USDC still set aside", aside(desk))
	}
	time.Sleep(200 * time.Millisecond)
	if defi.count("quote") != 1 || v.NextCheckAt == nil {
		t.Fatalf("asked again within the check interval: %v", defi.log)
	}
	// Check now asks again at once, and the price still decides: it declines again.
	if err := e.CheckDefiNow("topup"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "check now's quote", func() bool { return defi.count("quote") == 2 })
	waitFor(t, "check now's decision", func() bool {
		l := e.Status().TopUp.Last
		return l != nil && strings.Contains(l.Decision, "most allowed is 50")
	})
	if defi.count("execute") != 0 {
		t.Fatal("check now executed a quote that was too dear")
	}
	// It says why not when it can't: the arb is off on this book.
	if err := e.CheckDefiNow("arb"); err == nil || !strings.Contains(err.Error(), "off") {
		t.Fatalf("check now with the arb off: %v", err)
	}
	if err := e.CheckDefiNow("nope"); err == nil {
		t.Fatal("check now took an unknown kind")
	}
}

// The desk's quoting table gets each book's top-up in brief: how much is gone against the trigger, the
// most its ask may be over the reference, and the last quote.
func TestSummaryCarriesTheTopUp(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50800"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())
	waitFor(t, "a quote", func() bool { return e.Status().TopUp.Last != nil })
	s := e.Summary().TopUp
	if s == nil || !s.Enabled || s.GonePct == nil || *s.GonePct < s.TriggerPct || s.MaxPremiumBps != 50 || s.Last == nil || s.Last.AskBps == nil || s.NextCheckAt == nil {
		t.Fatalf("summary top-up %+v", s)
	}
	raw, _ := json.Marshal(e.Summary())
	if strings.Contains(string(raw), `"history"`) {
		t.Fatal("the summary shouldn't carry the top-up history")
	}

	// Without a DeFi venue there's nothing to show.
	plain := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	if s := addBook(t, plain, "BTC-USDC", testParams()).Summary(); s.TopUp != nil {
		t.Fatalf("no DeFi venue, but %+v", s.TopUp)
	}
}

// Every book's top-ups share one DeFi quote budget.
func TestTopUpsShareTheQuoteBudget(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "eth": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("100000"), moves: map[string]decimal.Decimal{}} // too dear: both decline
	desk := startTopUpDesk(t, fx, defi, 1)
	p := topUpParams()
	a := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", p)
	p.MaxPosition = d("0.1")
	b := shortBook(t, desk, "ETH-USDC", "ETH-USD", "3000", "3060", p)

	waitFor(t, "one quote", func() bool { return defi.count("quote") == 1 })
	time.Sleep(200 * time.Millisecond)
	if defi.count("quote") != 1 {
		t.Fatalf("budget of 1 a minute let %d through", defi.count("quote"))
	}
	blocked := a.Status().TopUp.Blocker + " | " + b.Status().TopUp.Blocker
	if !strings.Contains(blocked, "budget used up") {
		t.Fatalf("the other book should wait on the budget: %s", blocked)
	}
}

// A top-up's fee goes on its trade and into the book's fees, as an exchange fee does, and the
// trade's price is the venue's before it.
func TestTopUpRecordsTheDefiFee(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), fee: d("1"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())
	before := e.Status().Position.Fees

	waitFor(t, "the top-up to finish", func() bool { return len(e.Status().TopUp.History) == 1 })
	var tr *Trade
	for _, x := range desk.Trades(0).Trades {
		if x.Kind == TopUpKind {
			x := x
			tr = &x
		}
	}
	if tr == nil || tr.Fee == nil || !tr.Fee.Equal(d("1")) || tr.FeeBps == nil || tr.Liquidity != "DEFI" {
		t.Fatalf("top-up trade %+v", tr)
	}
	if diff := tr.Price.Sub(d("50000")).Abs(); diff.GreaterThan(d("1")) {
		t.Fatalf("priced at %s, not the venue's 50000 before its fee", tr.Price)
	}
	if fees := e.Status().Position.Fees.Sub(before); !fees.Equal(d("1")) {
		t.Fatalf("book fees up %s", fees)
	}
	if h := e.Status().TopUp.History[0]; !h.Fee.Equal(d("1")) {
		t.Fatalf("history %+v", h)
	}
	// It's measured against the CeFi ask it was bought under (51000), not the reference mid, and
	// gets no mark-outs.
	if tr.Benchmark != BenchmarkCefiAsk || !tr.RefMid.Equal(d("51000")) || tr.EdgeBps < 190 || tr.EdgeBps > 200 {
		t.Fatalf("benchmark %q at %s, edge %.1f", tr.Benchmark, tr.RefMid, tr.EdgeBps)
	}
	// The summary's edge leaves it out; its savings over the CeFi ask, after the fee, are apart.
	r := desk.Trades(0)
	var edgePnl float64
	for _, x := range r.Trades {
		if x.Benchmark == "" && !x.Recovered && !x.Unpriced {
			edgePnl += x.EdgeBps / 10_000 * x.Notional.InexactFloat64()
		}
	}
	if got := r.Total.EdgePnl; (got == nil) != (edgePnl == 0) || (got != nil && math.Abs(*got-edgePnl) > 1e-9) {
		t.Fatalf("edge PnL %v, want %v without the top-up", got, edgePnl)
	}
	want := d("51000").Sub(tr.Price).Mul(tr.Qty).Sub(d("1")).InexactFloat64()
	if got := r.Total.TopUpSavings; got == nil || math.Abs(*got-want) > 1e-6 {
		t.Fatalf("top-up savings %v, want %v", got, want)
	}
}

// A book that's flat, with nobody else on the ask, still refills, and its ask pays for it.
func TestTopUpRefillsAFlatBookWithNoAsk(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50050"), moves: map[string]decimal.Decimal{}} // 10 bps over
	desk := startTopUpDesk(t, fx, defi, 4)
	p := topUpParams()
	e := addBook(t, desk, "BTC-USDC", p)
	tick(desk, "BTC-USD", "50000")
	e.OnEBBO(tm.EBBO{})
	e.SetEnabled(true)
	waitFor(t, "the refill", func() bool { return len(e.Status().TopUp.History) == 1 })
	waitFor(t, "asks", func() bool {
		tick(desk, "BTC-USD", "50000")
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.lastLadder.Asks) > 0
	})
	e.mu.Lock()
	ask := e.lastLadder.Asks[0].Price
	e.mu.Unlock()
	if want := d("50050").Mul(d("1.002")); ask.LessThan(want) || ask.GreaterThan(want.Add(d("1"))) {
		t.Fatalf("ask %s, want the 50050 replacement plus 20 bps (%s)", ask, want)
	}
	if tr := desk.Trades(0).Trades; len(tr) != 1 || !tr[0].Unpriced || desk.Trades(0).Total.TopUpSavings != nil {
		t.Fatalf("with no CeFi ask there's nothing to measure it against: %+v", tr)
	}
}

// What a failed allocation leaves in the wallet isn't on CeFi, so inventory still looks empty. The
// book mustn't go on buying, a restart included, until it's told to or the stock arrives.
func TestTopUpDoesNotBuyAgainAfterAFailedAllocation(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), allocErr: fmt.Errorf("no"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 10)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())
	waitFor(t, "the allocation to fail", func() bool { return len(e.Status().TopUp.History) == 1 })
	e.mu.Lock()
	e.topUp.lastQuote = time.Time{} // the check interval is over
	e.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	if n := defi.count("execute"); n != 1 || !strings.Contains(e.Status().TopUp.Blocker, "may not have reached CeFi") {
		t.Fatalf("%d buys, blocker %q", n, e.Status().TopUp.Blocker)
	}
	if s := e.saveState(); !s.TopUpStranded.Equal(d("0.007")) {
		t.Fatalf("saved %s stranded", s.TopUpStranded)
	}
	// Allocated by hand: CeFi is stocked again and the block lifts.
	fx.mu.Lock()
	fx.balances["btc"] = d("0.007")
	fx.mu.Unlock()
	desk.Ledger().MarkDirty()
	waitFor(t, "the block to lift", func() bool {
		tick(desk, "BTC-USD", "50000")
		return strings.Contains(e.Status().TopUp.Blocker, "under the 80% trigger")
	})
}
