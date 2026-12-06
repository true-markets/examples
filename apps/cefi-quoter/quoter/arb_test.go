package quoter

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func arbParams() Params {
	p := testParams()
	p.Arb, p.ArbMaxUsd, p.ArbMinEdgeBps, p.ArbLingerSecs, p.TopUpCheckSecs = true, d("300"), 30, 0, 30
	return p
}

func TestPlanArb(t *testing.T) {
	in := arbInput{
		Params: arbParams(), RefMid: d("100"), BestBid: ptr(d("100.5")), BidQty: d("10"),
		FreeBase: d("5"), FreeQuote: d("1000"), TakerFeeBps: 10, DefiFeeBps: 20,
	}
	// 50 bps over the reference, but the edge and both fees need 60.
	plan, over, why := planArb(in)
	if plan != nil || over == nil || *over != 50 || !strings.Contains(why, "needs 60") {
		t.Fatalf("plan %+v, over %v, why %q", plan, over, why)
	}
	// A cheaper DeFi fee brings it to 45: it plans, sized by the max arb size ($300 at 100.5),
	// and the quote spends 15 bps over it at the reference for the fee and the buffer.
	in.DefiFeeBps = 5
	plan, _, why = planArb(in)
	if plan == nil || why != "" || !plan.Qty.Equal(d("2.985")) || !plan.Spend.Equal(d("298.95")) {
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
	} {
		x := in
		c.mod(&x)
		if plan, _, why := planArb(x); plan == nil || !plan.Qty.Equal(d(c.want)) {
			t.Fatalf("%s: plan %+v, why %q", c.name, plan, why)
		}
	}
	for _, c := range []struct {
		mod  func(*arbInput)
		want string
	}{
		{func(x *arbInput) { x.BestBid = nil }, "no CeFi bid"},
		{func(x *arbInput) { x.BidQty = decimal.Zero }, "no CeFi bid"},
		{func(x *arbInput) { x.FreeBase = decimal.Zero }, "no base free"},
		{func(x *arbInput) { x.FreeQuote = d("0.5") }, "no free USDC"},
		{func(x *arbInput) { x.Params.ArbMaxUsd = decimal.Zero }, "max arb size is 0"},
		{func(x *arbInput) { x.Params.ArbMaxUsd = d("0.5") }, "under $1"},
	} {
		x := in
		c.mod(&x)
		if plan, _, why := planArb(x); plan != nil || !strings.Contains(why, c.want) {
			t.Fatalf("want %q: plan %+v, why %q", c.want, plan, why)
		}
	}
}

func TestJudgeArbQuote(t *testing.T) {
	p := arbParams()
	q := DefiQuote{Spend: d("100"), Receive: d("1"), Executable: true} // 100 all in
	// Selling at 101 less a 10 bps taker fee keeps 89.9 bps over 100.
	edge, why := judgeArbQuote(q, d("101"), p, 10)
	if why != "" || edge == nil || *edge < 89.8 || *edge > 90 {
		t.Fatalf("edge %v, why %q", edge, why)
	}
	if _, why := judgeArbQuote(q, d("100.3"), p, 10); !strings.Contains(why, "needs 30") {
		t.Fatalf("thin edge: %q", why)
	}
	q.Issues = []string{"high price impact"}
	if _, why := judgeArbQuote(q, d("101"), p, 10); !strings.Contains(why, "high price impact") {
		t.Fatalf("flagged quote: %q", why)
	}
}

// arbBook adds a quoting book holding BTC on CeFi, with someone's bid at bid for bidQty.
func arbBook(t *testing.T, fx *fakeExchange, defi *fakeDefi, perMin int, bid, bidQty string, p Params) (*Desk, *Engine) {
	t.Helper()
	fx.extBid, fx.extBidQty = d(bid), d(bidQty)
	desk := startTopUpDesk(t, fx, defi, perMin)
	e := addBook(t, desk, "BTC-USDC", p)
	tick(desk, "BTC-USD", "50000")
	var ebbo tm.EBBO
	ebbo.Info.BestBid = &struct {
		Price string `json:"price"`
		Qty   string `json:"qty"`
	}{bid, bidQty}
	e.OnEBBO(ebbo)
	e.SetEnabled(true)
	return desk, e
}

func TestArbSellsOnCefiAndBuysBackOnDefi(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	desk, e := arbBook(t, fx, defi, 4, "51000", "0.01", arbParams())

	waitFor(t, "the arb to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	s := e.Status()
	h := s.TopUp.History[0]
	if h.Kind != ArbBuyKind || h.Stage != StageDone || h.Allocated == nil || h.EdgeBps != 200 || !h.CefiAsk.Equal(d("51000")) {
		t.Fatalf("buy-back %+v", h)
	}
	// $300 at 51000 is 0.0058 BTC on the size increment: sold on CeFi and bought back on DeFi with
	// 10 bps to spare, so the position is a hair long rather than short a size step.
	if !s.Position.Qty.Equal(d("0.0000058")) || s.Stats.Arbs != 1 || s.Stats.ArbQuotes != 1 || s.Stats.Takes != 1 {
		t.Fatalf("position %s, stats %+v", s.Position.Qty, s.Stats)
	}
	if s.Arb.Last == nil || !s.Arb.Last.Sold.Equal(d("0.0058")) || !strings.Contains(s.Arb.Last.Decision, "buying") {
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
	if !kinds[string(ArbTake)] || !kinds[ArbBuyKind] {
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

func TestArbWaitsForTheBidToLinger(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	p := arbParams()
	p.ArbLingerSecs = 60
	_, e := arbBook(t, fx, defi, 4, "51000", "0.01", p)

	waitFor(t, "the linger blocker", func() bool { return strings.Contains(e.Status().Arb.Blocker, "bid has stood") })
	time.Sleep(100 * time.Millisecond)
	if defi.count("quote") != 0 {
		t.Fatalf("quoted before the bid had lingered: %v", defi.log)
	}
}

func TestArbDeclinesAThinEdge(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50900"), moves: map[string]decimal.Decimal{}} // 19.6 bps under the bid
	desk, e := arbBook(t, fx, defi, 4, "51000", "0.01", arbParams())

	waitFor(t, "a quote", func() bool { return e.Status().Arb.Last != nil })
	if v := e.Status().Arb; !strings.Contains(v.Last.Decision, "needs 30") {
		t.Fatalf("should decline: %+v", v.Last)
	}
	if s := e.Status(); s.Stats.Takes != 0 || defi.count("execute") != 0 || aside(desk).IsPositive() {
		t.Fatalf("traded on a thin edge: takes %d, defi %v, aside %s", s.Stats.Takes, defi.log, aside(desk))
	}
}

func TestArbLeavesTheQuoteWhenTheBidIsGone(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	// The EBBO still shows the bid, but there's nothing behind it: the IOC sells nothing.
	_, e := arbBook(t, fx, defi, 4, "51000", "0.01", arbParams())
	fx.mu.Lock()
	fx.extBidQty = decimal.Zero
	fx.mu.Unlock()

	waitFor(t, "the IOC to come back empty", func() bool {
		l := e.Status().Arb.Last
		return l != nil && strings.Contains(l.Decision, "the bid was gone")
	})
	if s := e.Status(); !s.Position.Qty.IsZero() || defi.count("execute") != 0 {
		t.Fatalf("position %s, defi %v", s.Position.Qty, defi.log)
	}
}
