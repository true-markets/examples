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
	p.TopUpMinEdgeBps, p.TopUpRefCheckBps, p.TopUpCheckSecs = 100, 50, 30
	return p
}

func ptr(x decimal.Decimal) *decimal.Decimal { return &x }

func TestPlanTopUp(t *testing.T) {
	p := topUpParams()
	in := topUpInput{Params: p, Position: d("-0.009"), RefMid: d("50000"), BestAsk: ptr(d("51000")), FreeQuote: d("100000")}

	// 90% short, ask 200 bps over the reference: buy back to 30% short, 0.006 BTC.
	plan, short, over, blocker := planTopUp(in)
	if blocker != "" || plan == nil {
		t.Fatalf("blocked: %s", blocker)
	}
	if *short != 90 || *over != 200 || !plan.Qty.Equal(d("0.006")) || !plan.Spend.Equal(d("300")) {
		t.Fatalf("short %v over %v plan %+v", *short, *over, plan)
	}

	// Short by less than $1's worth past the target: it buys the $1 minimum.
	tiny := in
	tiny.Params.MaxPosition, tiny.Position = d("0.00002"), d("-0.00002") // $1 short in all; target 30%
	if plan, _, _, blocker := planTopUp(tiny); plan == nil || !plan.Spend.Equal(d("1")) || !plan.Qty.Equal(d("0.00002")) {
		t.Fatalf("under $1: %+v %q", plan, blocker)
	}
	// Under the trigger: nothing, and no quote.
	in.Position = d("-0.007")
	if plan, _, _, blocker = planTopUp(in); plan != nil || !strings.Contains(blocker, "under the 80% trigger") {
		t.Fatalf("under the trigger: %+v %q", plan, blocker)
	}
	in.Position = d("-0.009")

	// The CeFi ask sits on the reference: DeFi can't be 100 bps cheaper, so don't spend a quote.
	in.BestAsk = ptr(d("50100"))
	if plan, _, _, blocker = planTopUp(in); plan != nil || !strings.Contains(blocker, "pre-check") {
		t.Fatalf("pre-check: %+v %q", plan, blocker)
	}
	// A short sold 100 bps over the reference passes it: DeFi near the reference takes its profit.
	in.AvgCost = d("50500")
	if plan, _, _, blocker = planTopUp(in); plan == nil {
		t.Fatalf("short sold over the reference: %q", blocker)
	}
	in.AvgCost = decimal.Zero
	// Check now skips the pre-check.
	in.Force = true
	if plan, _, _, _ = planTopUp(in); plan == nil {
		t.Fatal("check now should plan past the pre-check")
	}
	in.Force = false
	// With the pre-check off it asks.
	in.Params.TopUpRefCheckBps = 0
	if plan, _, _, _ = planTopUp(in); plan == nil {
		t.Fatal("pre-check off should plan")
	}
	in.Params, in.BestAsk = p, ptr(d("51000"))

	// The max top-up size caps it; free USDC caps it too.
	in.Params.TopUpMaxSize = d("0.002")
	if plan, _, _, _ = planTopUp(in); !plan.Qty.Equal(d("0.002")) {
		t.Fatalf("max size: %+v", plan)
	}
	in.Params.TopUpMaxSize, in.FreeQuote = decimal.Zero, d("150")
	if plan, _, _, _ = planTopUp(in); !plan.Spend.Equal(d("150")) || !plan.Qty.Equal(d("0.003")) {
		t.Fatalf("free USDC: %+v", plan)
	}
	in.FreeQuote = d("0.5")
	if _, _, _, blocker = planTopUp(in); blocker != "no free USDC to pay for a top-up" {
		t.Fatalf("no USDC: %q", blocker)
	}

	// The trigger and target are shares of the max position change, so it needs one.
	in.Params.MaxPosition = decimal.Zero
	if _, _, _, blocker = planTopUp(in); !strings.Contains(blocker, "max position change") {
		t.Fatalf("no max position: %q", blocker)
	}
}

func TestJudgeQuote(t *testing.T) {
	p := topUpParams()
	q := DefiQuote{OrderID: "o", Spend: d("300"), Receive: d("0.006"), Executable: true} // 50,000 all in
	ask := d("51000")
	if edge, reason := judgeQuote(q, ask, p, d("-0.009"), d("49000")); reason != "" || *edge != 200 {
		t.Fatalf("200 bps under the ask should buy: %v %q", edge, reason)
	}
	if _, reason := judgeQuote(q, d("50400"), p, d("-0.009"), d("49000")); !strings.Contains(reason, "needs 100") {
		t.Fatalf("80 bps is short of the edge: %q", reason)
	}
	p.TopUpBelowAvgSale = true
	if _, reason := judgeQuote(q, ask, p, d("-0.009"), d("49000")); !strings.Contains(reason, "average sale price") {
		t.Fatalf("buying back above the sale price: %q", reason)
	}
	if _, reason := judgeQuote(q, ask, p, d("-0.009"), d("50500")); reason != "" {
		t.Fatalf("under the sale price should buy: %q", reason)
	}
	// 40 bps under the ask, but 120 under what the short sold at: takes the short's profit.
	p.TopUpBelowAvgSale = false
	if _, reason := judgeQuote(q, d("50200"), p, d("-0.009"), d("50600")); reason != "" {
		t.Fatalf("120 bps under the average sale should buy: %q", reason)
	}
	// Not when DeFi is over the CeFi ask (CeFi is the cheaper place to buy), nor when not short.
	if _, reason := judgeQuote(q, d("49900"), p, d("-0.009"), d("50600")); !strings.Contains(reason, "average sale") {
		t.Fatalf("over the CeFi ask: %q", reason)
	}
	if _, reason := judgeQuote(q, d("50200"), p, d("0.009"), d("50600")); !strings.Contains(reason, "needs 100") {
		t.Fatalf("long: %q", reason)
	}
	q.Issues = []string{"high price impact"}
	if _, reason := judgeQuote(q, ask, p, d("-0.009"), d("50500")); !strings.Contains(reason, "high price impact") {
		t.Fatalf("flagged quote: %q", reason)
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

// shortBook adds a quoting book that has sold 90% of its max position change at avgCost, with
// the CeFi best ask at ask.
func shortBook(t *testing.T, desk *Desk, symbol, ref, mid, ask string, p Params) *Engine {
	t.Helper()
	e := addBook(t, desk, symbol, p)
	e.mu.Lock()
	e.pos.qty, e.pos.avgCost = p.MaxPosition.Mul(d("-0.9")), d(mid)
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
	// It bought back to the 30% target and counted it on the book.
	if !s.Position.Qty.Equal(d("-0.003")) || s.Stats.TopUps != 1 || s.Stats.TopUpQuotes != 1 {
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
	if !btc.Equal(d("0.006")) {
		t.Fatalf("allocated %s BTC", btc)
	}
	waitFor(t, "the set-aside USDC back", func() bool { return aside(desk).IsZero() })
	// Now 30% short: under the trigger, so no more quotes.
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

func TestTopUpDeclinesAThinEdgeAndWaits(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50800"), moves: map[string]decimal.Decimal{}} // 39 bps under the ask
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())

	waitFor(t, "a quote", func() bool { return e.Status().TopUp.Last != nil })
	v := e.Status().TopUp
	if v.Last.Bought || !strings.Contains(v.Last.Decision, "needs 100") || v.Current != nil {
		t.Fatalf("should decline: %+v", v.Last)
	}
	if defi.count("execute") != 0 {
		t.Fatal("executed a quote with too little edge")
	}
	// The USDC it set aside is back at once, and it waits the check interval before asking again.
	if !aside(desk).IsZero() {
		t.Fatalf("%s USDC still set aside", aside(desk))
	}
	time.Sleep(200 * time.Millisecond)
	if defi.count("quote") != 1 || v.NextCheckAt == nil {
		t.Fatalf("asked again within the check interval: %v", defi.log)
	}
	// Check now asks again at once, and the edge still decides: it declines again.
	if err := e.CheckDefiNow("topup"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "check now's quote", func() bool { return defi.count("quote") == 2 })
	waitFor(t, "check now's decision", func() bool {
		l := e.Status().TopUp.Last
		return l != nil && strings.Contains(l.Decision, "needs 100")
	})
	if defi.count("execute") != 0 {
		t.Fatal("check now executed a quote with too little edge")
	}
	// It says why not when it can't: the arb is off on this book.
	if err := e.CheckDefiNow("arb"); err == nil || !strings.Contains(err.Error(), "off") {
		t.Fatalf("check now with the arb off: %v", err)
	}
	if err := e.CheckDefiNow("nope"); err == nil {
		t.Fatal("check now took an unknown kind")
	}
}

// The desk's quoting table gets each book's top-up in brief: how short against the trigger, the
// edge it needs, and the last quote.
func TestSummaryCarriesTheTopUp(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50800"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 4)
	e := shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", "51000", topUpParams())
	waitFor(t, "a quote", func() bool { return e.Status().TopUp.Last != nil })
	s := e.Summary().TopUp
	if s == nil || !s.Enabled || s.ShortPct == nil || *s.ShortPct < s.TriggerPct || s.MinEdgeBps != 100 || s.Last == nil || s.Last.EdgeBps == nil || s.NextCheckAt == nil {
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
