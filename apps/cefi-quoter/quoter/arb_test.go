package quoter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func arbParams() Params {
	p := testParams()
	p.Arb, p.ArbMaxUsd, p.ArbMinEdgeBps, p.ArbLingerSecs, p.ArbCheckSecs = true, d("300"), 30, 0, 30
	return p
}

func TestPlanArb(t *testing.T) {
	in := arbInput{
		Params: arbParams(), RefMid: d("100"), BestBid: ptr(d("100.5")), BidQty: d("10"),
		FreeBase: d("5"), FreeQuote: d("1000"), TakerFeeBps: 10, DefiFeeBps: 20,
	}
	// 50 bps over the reference, but the edge and both fees need 60.
	plan, over, why := planArb(in, Sell)
	if plan != nil || over == nil || *over != 50 || !strings.Contains(why, "needs 60") {
		t.Fatalf("plan %+v, over %v, why %q", plan, over, why)
	}
	// A cheaper DeFi fee brings it to 45: it plans, sized by the max arb size ($300 at 100.5),
	// and the quote spends 15 bps over it at the reference for the fee and the buffer.
	in.DefiFeeBps = 5
	plan, _, why = planArb(in, Sell)
	if plan == nil || why != "" || plan.Side != Sell || !plan.Qty.Equal(d("2.985")) || !plan.Usd.Equal(d("298.95")) {
		t.Fatalf("plan %+v, why %q", plan, why)
	}
	// Then by the base free on CeFi, the bid's size, and the USDC free to buy back with.
	for _, c := range []struct {
		name string
		mod  func(*arbInput)
		want string
	}{
		{"free base", func(x *arbInput) { x.FreeBase = d("1") }, "1"},
		{"bid size", func(x *arbInput) { x.BidQty = d("0.5") }, "0.5"},
		{"free usdc", func(x *arbInput) { x.FreeQuote = d("150.3") }, "1.5"},
		// The base our own asks hold counts: the arb takes them down to sell it.
		{"our asks", func(x *arbInput) { x.FreeBase, x.OurAskBase = d("0.2"), d("1") }, "1.2"},
	} {
		x := in
		c.mod(&x)
		if plan, _, why := planArb(x, Sell); plan == nil || !plan.Qty.Equal(d(c.want)) {
			t.Fatalf("%s: plan %+v, why %q", c.name, plan, why)
		}
	}
	for _, c := range []struct {
		mod  func(*arbInput)
		want string
	}{
		{func(x *arbInput) { x.BestBid = nil }, "no CeFi bid"},
		{func(x *arbInput) { x.BidQty = decimal.Zero }, "no CeFi bid"},
		{func(x *arbInput) { x.FreeBase = decimal.Zero }, "no base on CeFi"},
		{func(x *arbInput) { x.FreeQuote = d("0.5") }, "no free USDC"},
		{func(x *arbInput) { x.Params.ArbMaxUsd = decimal.Zero }, "max arb size is 0"},
		// Too little base to meet the $1 minimum (0.01 at 100.5).
		{func(x *arbInput) { x.FreeBase = d("0.005") }, "the $1 minimum is 0.01"},
	} {
		x := in
		c.mod(&x)
		if plan, _, why := planArb(x, Sell); plan != nil || !strings.Contains(why, c.want) {
			t.Fatalf("want %q: plan %+v, why %q", c.want, plan, why)
		}
	}
	// Under the $1 minimum (a $0.50 bid, or a max arb size under $1) it sizes up to $1: the IOC
	// fills what's there, and the buy-back is $1.
	for _, mod := range []func(*arbInput){
		func(x *arbInput) { x.BidQty = d("0.005") },
		func(x *arbInput) { x.Params.ArbMaxUsd = d("0.5") },
	} {
		x := in
		mod(&x)
		if plan, _, why := planArb(x, Sell); plan == nil || !plan.Qty.Equal(d("0.01")) || !plan.Usd.Equal(d("1")) {
			t.Fatalf("sized up: plan %+v, why %q", plan, why)
		}
	}
}

func TestPlanArbBuy(t *testing.T) {
	in := arbInput{
		Params: arbParams(), RefMid: d("100"), BestAsk: ptr(d("99.5")), AskQty: d("10"),
		FreeBase: d("5"), FreeQuote: d("1000"), TakerFeeBps: 10, DefiFeeBps: 20,
	}
	// 50 bps under the reference, but the edge and both fees need 60.
	plan, under, why := planArb(in, Buy)
	if plan != nil || under == nil || *under != 50 || !strings.Contains(why, "ask 50 bps under the reference; needs 60") {
		t.Fatalf("plan %+v, under %v, why %q", plan, under, why)
	}
	// At 45 it plans: $300 at 99.5 is 3.015, costing 299.99.
	in.DefiFeeBps = 5
	plan, _, why = planArb(in, Buy)
	if plan == nil || why != "" || plan.Side != Buy || !plan.Qty.Equal(d("3.015")) || !plan.Usd.Equal(d("299.99")) {
		t.Fatalf("plan %+v, why %q", plan, why)
	}
	// The USDC to lift with (with the taker fee) and the base the DeFi sale draws on cap it too.
	x := in
	x.FreeQuote = d("100")
	if plan, _, _ := planArb(x, Buy); plan == nil || !plan.Qty.Equal(d("1.004")) { // 100 over 99.5 with the fee
		t.Fatalf("free usdc: %+v", plan)
	}
	x = in
	x.FreeBase = d("2")
	if plan, _, _ := planArb(x, Buy); plan == nil || !plan.Qty.Equal(d("2")) {
		t.Fatalf("free base: %+v", plan)
	}
	for _, c := range []struct {
		mod  func(*arbInput)
		want string
	}{
		{func(x *arbInput) { x.BestAsk = nil }, "no CeFi ask"},
		{func(x *arbInput) { x.FreeQuote = d("0.5") }, "no free USDC on CeFi"},
		{func(x *arbInput) { x.FreeBase = decimal.Zero }, "no base free for the DeFi sale"},
	} {
		x := in
		c.mod(&x)
		if plan, _, why := planArb(x, Buy); plan != nil || !strings.Contains(why, c.want) {
			t.Fatalf("want %q: plan %+v, why %q", c.want, plan, why)
		}
	}
}

func TestJudgeArbQuote(t *testing.T) {
	p := arbParams()
	q := DefiQuote{Spend: d("100"), Receive: d("1"), Executable: true} // 100 all in
	// Selling at 101 less a 10 bps taker fee keeps 89.9 bps over 100.
	edge, why := judgeArbQuote(Sell, q, d("101"), p, 10)
	if why != "" || edge == nil || *edge < 89.8 || *edge > 90 {
		t.Fatalf("edge %v, why %q", edge, why)
	}
	if _, why := judgeArbQuote(Sell, q, d("100.3"), p, 10); !strings.Contains(why, "needs 30") {
		t.Fatalf("thin edge: %q", why)
	}
	q.Issues = []string{"high price impact"}
	if _, why := judgeArbQuote(Sell, q, d("101"), p, 10); !strings.Contains(why, "high price impact") {
		t.Fatalf("flagged quote: %q", why)
	}
	// Buying at 99 plus a 10 bps fee (99.099) and selling on DeFi at 100 keeps 90.9 bps.
	sale := DefiQuote{Sell: true, Spend: d("1"), Receive: d("100"), Executable: true}
	edge, why = judgeArbQuote(Buy, sale, d("99"), p, 10)
	if why != "" || edge == nil || *edge < 90.8 || *edge > 91 {
		t.Fatalf("buy edge %v, why %q", edge, why)
	}
	if _, why := judgeArbQuote(Buy, sale, d("99.8"), p, 10); !strings.Contains(why, "CeFi ask") {
		t.Fatalf("thin buy edge: %q", why)
	}
}

// arbBook adds a quoting book holding BTC on CeFi, with someone's order on one side of the book:
// a bid (side Buy) or an ask (side Sell) at price for qty.
func arbBook(t *testing.T, fx *fakeExchange, defi *fakeDefi, perMin int, side Side, price, qty string, p Params) (*Desk, *Engine) {
	t.Helper()
	if side == Buy {
		fx.extBid, fx.extBidQty = d(price), d(qty)
	} else {
		fx.extAsk, fx.extAskQty = d(price), d(qty)
	}
	desk := startTopUpDesk(t, fx, defi, perMin)
	e := addBook(t, desk, "BTC-USDC", p)
	tick(desk, "BTC-USD", "50000")
	level := &struct {
		Price string `json:"price"`
		Qty   string `json:"qty"`
	}{price, qty}
	var ebbo tm.EBBO
	if side == Buy {
		ebbo.Info.BestBid = level
	} else {
		ebbo.Info.BestAsk = level
	}
	e.OnEBBO(ebbo)
	e.SetEnabled(true)
	return desk, e
}

func TestArbSellsOnCefiAndBuysBackOnDefi(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	desk, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", arbParams())

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	h := s.TopUp.History[0]
	if h.Kind != ArbDefiBuyKind || h.Stage != StageDone || h.Allocated == nil || h.EdgeBps != 200 || !h.CefiAsk.Equal(d("51000")) {
		t.Fatalf("buy-back %+v", h)
	}
	// $300 at 51000 is 0.0058 BTC on the size increment: sold on CeFi and bought back on DeFi with
	// 10 bps to spare, so the position is a hair long rather than short a size step.
	if !s.Position.Qty.Equal(d("0.0000058")) || s.Stats.Arbs != 1 || s.Stats.ArbQuotes != 1 || s.Stats.Takes != 1 {
		t.Fatalf("position %s, stats %+v", s.Position.Qty, s.Stats)
	}
	if s.Arb.Last == nil || s.Arb.Last.Side != Sell || !s.Arb.Last.Filled.Equal(d("0.0058")) || !strings.Contains(s.Arb.Last.Decision, "buying") {
		t.Fatalf("last check %+v", s.Arb.Last)
	}
	// The desk's quoting table gets the arb too.
	if a := e.Summary().Arb; a == nil || !a.Enabled || a.Current != nil {
		t.Fatalf("summary arb %+v", a)
	}
	kinds := map[string]bool{}
	for _, tr := range desk.Trades(0).Trades {
		kinds[tr.Kind] = true
	}
	if !kinds[string(ArbTake)] || !kinds[ArbDefiBuyKind] {
		t.Fatalf("journal kinds %v", kinds)
	}
	if defi.count("execute") != 1 || defi.count("allocate") != 1 {
		t.Fatalf("defi calls %v", defi.log)
	}
	// It learned the DeFi fee (none here) and waits the check interval before asking again.
	if s.Arb.DefiFeeBps == nil || *s.Arb.DefiFeeBps != 0 || !strings.Contains(s.Arb.Blocker, "next DeFi check") {
		t.Fatalf("view %+v", s.Arb)
	}
}

// When the book's own asks hold the base a sell needs (the bid sits just under our ask), the arb
// takes the asks down, sells once the cancels have freed the base, and the ladder puts them back.
func TestArbSellTakesOurAsksDownForTheBase(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.0035", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	p := arbParams()
	p.Arb = false
	_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", p)

	// The ladder's three asks take 0.003 of the 0.0035.
	waitFor(t, "the asks to hold the base", func() bool {
		return e.ledger.Free("btc").LessThan(d("0.001"))
	})
	if _, err := e.UpdateParams([]byte(`{"arb":true}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	if h := s.TopUp.History[0]; h.Kind != ArbDefiBuyKind || h.Stage != StageDone {
		t.Fatalf("buy-back %+v", h)
	}
	// All 0.0035 sold, though only 0.0005 was free: the rest once the asks came down.
	if s.Arb.Last == nil || !s.Arb.Last.Filled.Equal(d("0.0035")) {
		t.Fatalf("last check %+v", s.Arb.Last)
	}
	pulled := false
	for _, ev := range s.Events {
		if strings.Contains(ev.Message, "taking our asks down to free") {
			pulled = true
		}
	}
	if !pulled {
		t.Fatalf("no event for taking the asks down: %+v", s.Events)
	}
	// The ladder quotes its asks again with what's left.
	waitFor(t, "the asks to come back", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		_, sell := e.book.Holds()
		return e.arb.freeing == nil && sell.IsPositive()
	})
}

// If the bid leaves while our asks come down, the arb doesn't trade and the asks come back.
func TestArbSellFreeingStopsWhenTheBidLeaves(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.0062", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	p := arbParams()
	p.Arb = false
	_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", p)
	waitFor(t, "the book to quote", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		halt, _ := e.haltReasonLocked()
		return halt == ""
	})
	// Let the DeFi loop start before the test ends: it reads the tick startTopUpDesk set, which
	// the cleanup puts back.
	time.Sleep(5 * topUpTick)
	e.mu.Lock()
	e.params.Arb = true
	check := &ArbCheck{Side: Sell}
	e.arb.freeing = &arbFreeing{price: d("51000"), qty: d("0.0058"), check: check, since: time.Now()}
	e.bestBid = ptr(d("50000")) // the bid moved
	e.mu.Unlock()

	e.continueArbFreeing(context.Background())
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.arb.freeing != nil || e.arb.run != nil || !strings.Contains(check.Decision, "the bid left") {
		t.Fatalf("freeing %+v run %+v decision %q", e.arb.freeing, e.arb.run, check.Decision)
	}
	if defi.count("execute") != 0 {
		t.Fatalf("defi calls %v", defi.log)
	}
}

// Check now quotes a bid under the threshold at once, without the linger or the interval, and the
// DeFi quote decides: here DeFi is cheap enough that selling into the bid pays.
func TestArbCheckNowSkipsThePreCheck(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("49000"), moves: map[string]decimal.Decimal{}}
	p := arbParams()
	p.ArbLingerSecs, p.ArbCheckSecs = 600, 3600
	_, e := arbBook(t, fx, defi, 4, Buy, "50100", "0.01", p) // 20 bps over the reference; needs 40

	time.Sleep(5 * topUpTick)
	if defi.count("quote") != 0 || !strings.Contains(e.Status().Arb.Blocker, "needs") {
		t.Fatalf("quoted under the threshold: %v, blocker %q", defi.log, e.Status().Arb.Blocker)
	}
	if err := e.CheckDefiNow("arb"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	if l := e.Status().Arb.Last; l == nil || l.Side != Sell || !l.Filled.IsPositive() {
		t.Fatalf("last check %+v", l)
	}
}

// A mispriced bid under the $1 minimum doesn't jam the arb: the IOC goes out at $1, fills the
// $0.51 there and cancels the rest, and the buy-back is the $1 minimum, leaving the book a hair long.
func TestArbClearsABidUnderTheMinimum(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.00001", arbParams()) // $0.51

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	if h := s.TopUp.History[0]; h.Kind != ArbDefiBuyKind || h.Stage != StageDone || !h.Spend.Equal(d("1")) {
		t.Fatalf("buy-back %+v", h)
	}
	if !s.Arb.Last.Filled.Equal(d("0.00001")) {
		t.Fatalf("last check %+v", s.Arb.Last)
	}
	// Sold 0.00001, bought $1 back (0.00002 at 50,000): 0.00001 long.
	if !s.Position.Qty.Equal(d("0.00001")) || defi.count("quote") != 1 {
		t.Fatalf("position %s, defi calls %v", s.Position.Qty, defi.log)
	}
}

// The exchange can refuse a deposit while CeFi fills it hasn't settled leave the balance ahead of
// custody. A rejected allocation is tried once more after allocRetryWait; a second rejection is
// final, and says where the asset is.
func TestRejectedAllocationIsRetriedOnce(t *testing.T) {
	wait0 := allocRetryWait
	allocRetryWait = 50 * time.Millisecond
	t.Cleanup(func() { allocRetryWait = wait0 })

	for _, c := range []struct {
		rejects int
		stage   string
		result  string
	}{
		{1, StageDone, "allocated it to CeFi"},
		{2, StageFailed, "the BTC is in the wallet"},
	} {
		fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
		defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}, rejectAllocs: c.rejects}
		_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", arbParams())
		waitFor(t, "the arb to finish", func() bool {
			v := e.Status().TopUp
			return len(v.History) == 1 && v.Current == nil
		})
		h := e.Status().TopUp.History[0]
		if h.Stage != c.stage || !strings.Contains(h.Result, c.result) {
			t.Fatalf("%d rejects: %+v", c.rejects, h)
		}
		if defi.count("allocate rejected")+defi.count("allocate") != 2 {
			t.Fatalf("%d rejects: allocations %v", c.rejects, defi.log)
		}
		retried := false
		for _, ev := range e.Status().Events {
			retried = retried || strings.Contains(ev.Message, "trying the BTC again")
		}
		if !retried {
			t.Fatalf("%d rejects: no retry event", c.rejects)
		}
	}
}

func TestArbBuysOnCefiAndSellsOnDefi(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), fee: d("0.25"), moves: map[string]decimal.Decimal{}}
	desk, e := arbBook(t, fx, defi, 4, Sell, "49000", "0.01", arbParams())

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	h := s.TopUp.History[0]
	// $300 at 49000 is 0.0061 BTC on the size increment: bought at 49000, sold on DeFi for 305
	// less the 0.25 fee, about 196 bps after it.
	if h.Kind != ArbDefiSellKind || h.Stage != StageDone || !h.Qty.Equal(d("0.0061")) || !h.CefiAsk.Equal(d("49000")) ||
		h.EdgeBps < 195 || h.EdgeBps > 197 || h.Allocated == nil || !h.Allocated.Equal(d("304.75")) {
		t.Fatalf("sale %+v", h)
	}
	if !h.Price.Equal(d("50000")) {
		t.Fatalf("a sale's price is before its fee: %s", h.Price)
	}
	// Bought on CeFi and sold on DeFi: flat.
	if !s.Position.Qty.IsZero() || s.Stats.Arbs != 1 || s.Stats.Takes != 1 {
		t.Fatalf("position %s, stats %+v", s.Position.Qty, s.Stats)
	}
	if s.Arb.Last == nil || s.Arb.Last.Side != Buy || !s.Arb.Last.Filled.Equal(d("0.0061")) || !strings.Contains(s.Arb.Last.Decision, "selling") {
		t.Fatalf("last check %+v", s.Arb.Last)
	}
	kinds := map[string]bool{}
	for _, tr := range desk.Trades(0).Trades {
		kinds[tr.Kind] = true
	}
	if !kinds[string(ArbBuyTake)] || !kinds[ArbDefiSellKind] {
		t.Fatalf("journal kinds %v", kinds)
	}
	// The proceeds went back to CeFi as USDC.
	if defi.count("quote sell") != 1 || defi.count("execute") != 1 || defi.count("allocate") != 1 {
		t.Fatalf("defi calls %v", defi.log)
	}
	for _, m := range defi.moves {
		if !m.Equal(d("304.75")) {
			t.Fatalf("allocated %s", m)
		}
	}
	// And the base kept back for the sale comes back once balances are read.
	waitFor(t, "the base set aside to come back", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return !e.topUp.aside.IsPositive()
	})
}

// On a chain with no USDC (Robinhood Chain), a DeFi sale pays out in the chain's own USD
// stablecoin: the arb allocates that, and the gateway bridges it back to USDC.
func TestArbSellAllocatesTheChainsStablecoin(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), fee: d("0.25"), moves: map[string]decimal.Decimal{},
		stable: &DefiListing{AssetID: "usdg", Symbol: "USDG", Chain: "robinhood", Decimals: 6}}
	_, e := arbBook(t, fx, defi, 4, Sell, "49000", "0.01", arbParams())

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	h := e.Status().TopUp.History[0]
	if h.Kind != ArbDefiSellKind || h.Stage != StageDone {
		t.Fatalf("sale %+v", h)
	}
	defi.mu.Lock()
	allocated := append([]string(nil), defi.allocated...)
	defi.mu.Unlock()
	if len(allocated) != 1 || allocated[0] != "USDG" {
		t.Fatalf("allocated %v, want the USDG", allocated)
	}
	found := false
	for _, ev := range e.Status().Events {
		if strings.Contains(ev.Message, "for 304.75 USDG") && strings.Contains(ev.Message, "allocating the USDG to CeFi") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no event names the USDG: %+v", e.Status().Events)
	}
}

// The USDC from a DeFi sale can need signing to allocate. If that fails, the arb says the USDC is
// in the wallet and where to allocate it from, and still counts the sale.
func TestArbSellReportsAFailedAllocation(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), fee: d("0.25"), moves: map[string]decimal.Decimal{}, allocErr: errors.New("signing the allocation: signature count mismatch")}
	_, e := arbBook(t, fx, defi, 4, Sell, "49000", "0.01", arbParams())

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	h := s.TopUp.History[0]
	if h.Kind != ArbDefiSellKind || h.Stage != StageFailed || !strings.Contains(h.Result, "the USDC is in the wallet: allocate it from the console's Balances panel") ||
		!strings.Contains(h.Result, "signature count mismatch") {
		t.Fatalf("sale %+v", h)
	}
	if !s.Position.Qty.IsZero() || s.Stats.Arbs != 1 {
		t.Fatalf("the sale still counts: position %s, stats %+v", s.Position.Qty, s.Stats)
	}
}

func TestArbWaitsForTheBidToLinger(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	p := arbParams()
	p.ArbLingerSecs = 60
	_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", p)

	waitFor(t, "the linger blocker", func() bool { return strings.Contains(e.Status().Arb.Blocker, "bid has stood") })
	time.Sleep(100 * time.Millisecond)
	if defi.count("quote") != 0 {
		t.Fatalf("quoted before the bid had lingered: %v", defi.log)
	}
	if v := e.Status().Arb; v.Near != Sell || v.Sell.StoodSecs == nil {
		t.Fatalf("view %+v", v)
	}
}

func TestArbDeclinesAThinEdge(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50900"), moves: map[string]decimal.Decimal{}} // 19.6 bps under the bid
	desk, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", arbParams())

	waitFor(t, "a quote", func() bool { return e.Status().Arb.Last != nil })
	if v := e.Status().Arb; !strings.Contains(v.Last.Decision, "needs 30") {
		t.Fatalf("should decline: %+v", v.Last)
	}
	if s := e.Status(); s.Stats.Takes != 0 || defi.count("execute") != 0 || aside(desk).IsPositive() {
		t.Fatalf("traded on a thin edge: takes %d, defi %v, aside %s", s.Stats.Takes, defi.log, aside(desk))
	}
}

func TestArbLeavesTheQuoteWhenTheAskIsGone(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	// The EBBO still shows the ask, but there's nothing behind it: the IOC buys nothing.
	_, e := arbBook(t, fx, defi, 4, Sell, "49000", "0.01", arbParams())
	fx.mu.Lock()
	fx.extAskQty = decimal.Zero
	fx.mu.Unlock()

	waitFor(t, "the IOC to come back empty", func() bool {
		l := e.Status().Arb.Last
		return l != nil && strings.Contains(l.Decision, "the ask was gone")
	})
	if s := e.Status(); !s.Position.Qty.IsZero() || defi.count("execute") != 0 {
		t.Fatalf("position %s, defi %v", s.Position.Qty, defi.log)
	}
}

// The arb waits on its own check interval, not the top-up's, and its quotes don't start the
// top-up's clock.
func TestArbKeepsItsOwnCheckInterval(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50900"), moves: map[string]decimal.Decimal{}} // too thin: declined
	p := arbParams()
	p.ArbCheckSecs, p.TopUpCheckSecs = 3600, 5
	_, e := arbBook(t, fx, defi, 4, Buy, "51000", "0.01", p)

	waitFor(t, "a quote", func() bool { return e.Status().Arb.Last != nil })
	v := e.Status().Arb
	if v.NextCheckAt == nil || time.Until(*v.NextCheckAt) < 59*time.Minute {
		t.Fatalf("next check %v, blocker %q: should wait the arb's hour", v.NextCheckAt, v.Blocker)
	}
	e.mu.Lock()
	topUpClock := e.topUp.lastQuote
	e.mu.Unlock()
	if !topUpClock.IsZero() {
		t.Fatalf("the arb's quote started the top-up's clock at %v", topUpClock)
	}
}

func TestCheckIntervalsAreValidatedApart(t *testing.T) {
	p := arbParams()
	p.TopUpCheckSecs = 0 // top-ups off: the arb doesn't need it
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	p.ArbCheckSecs = 1
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), "arbCheckSecs") {
		t.Fatalf("err %v", err)
	}
}
