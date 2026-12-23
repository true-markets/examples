package quoter

import (
	"testing"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func TestParseClientFees(t *testing.T) {
	x, ok := parseClientFees(&tm.ClientFees{MakerFeeBps: "0", TakerFeeBps: "5"})
	if !ok || x.MakerBps != 0 || x.TakerBps != 5 || x.SetterBps != 0 || !x.SetterFromMaker {
		t.Fatalf("no setter rate: setters pay the maker rate, got %+v", x)
	}
	x, ok = parseClientFees(&tm.ClientFees{MakerFeeBps: "0", TakerFeeBps: "5", SetterFeeBps: "-1.5"})
	if !ok || x.SetterBps != -1.5 || x.SetterFromMaker {
		t.Fatalf("setter rate: %+v", x)
	}
	if _, ok := parseClientFees(&tm.ClientFees{MakerFeeBps: "x", TakerFeeBps: "5"}); ok {
		t.Fatal("a rate that isn't a number was accepted")
	}
}

func TestFeeSource(t *testing.T) {
	p := testParams()
	p.MakerFeeBps, p.TakerFeeBps, p.SetterFeeBps = 1, 7, -3
	x := &ExchangeFees{FeeRates: FeeRates{MakerBps: 0, TakerBps: 5, SetterBps: -2}}

	if s := feeStatus(p, nil); s.Source != "parameters" || s.TakerBps != 7 {
		t.Fatalf("before the exchange's rates are read, the parameters price: %+v", s)
	}
	if s := feeStatus(p, x); s.Source != "exchange" || s.TakerBps != 5 || s.SetterBps != -2 {
		t.Fatalf("the exchange's rates win: %+v", s)
	}
	p.OverrideFees = true
	if s := feeStatus(p, x); s.Source != "override" || s.MakerBps != 1 || s.TakerBps != 7 || s.SetterBps != -3 || s.Exchange == nil {
		t.Fatalf("override prices with the parameters and still shows the exchange's: %+v", s)
	}
}

func TestMakerFeeWidensEveryLevel(t *testing.T) {
	// 10, 20, 40 bps plus a 2 bps maker fee: 12, 22, 42.
	l := BuildLadder(LadderInput{Reference: d("50000"), Params: testParams(), BudgetQuote: d("1000000"), BudgetBase: d("100"), Fees: FeeRates{MakerBps: 2, SetterBps: 2}})
	for i, want := range []string{"49940", "49890", "49790"} {
		if !l.Bids[i].Price.Equal(d(want)) {
			t.Fatalf("bid L%d %s want %s", i, l.Bids[i].Price, want)
		}
	}
	if !l.Asks[0].Price.Equal(d("50060")) {
		t.Fatalf("ask L0 %s", l.Asks[0].Price)
	}
}

func TestSetterRebateTightensTheFirstLevel(t *testing.T) {
	rebate := FeeRates{MakerBps: 0, TakerBps: 5, SetterBps: -2} // L0 may sit 8 bps out (49960) to set
	at := func(fees FeeRates, bid, ask OtherBest) Ladder {
		return BuildLadder(LadderInput{Reference: d("50000"), Params: testParams(), BudgetQuote: d("1000000"), BudgetBase: d("100"), Fees: fees, OtherBid: bid, OtherAsk: ask})
	}
	other := func(s string) OtherBest { return OtherBest{Price: dp(s), Known: true} }
	unknown := OtherBest{}

	for _, c := range []struct {
		name   string
		fees   FeeRates
		bid    OtherBest
		price  string
		setter bool
	}{
		{"steps one tick ahead of the best bid", rebate, other("49955"), "49955.1", true},
		{"won't go past what the rebate pays for", rebate, other("49965"), "49950", false},
		{"already the best: stays put", rebate, other("49940"), "49950", true},
		{"nobody else bidding: sets it", rebate, OtherBest{Known: true}, "49950", true},
		{"can't tell the best: stays put", rebate, unknown, "49950", false},
		{"no rebate: stays put", FeeRates{TakerBps: 5}, other("49955"), "49950", false},
	} {
		l := at(c.fees, c.bid, unknown)
		if b := l.Bids[0]; !b.Price.Equal(d(c.price)) || b.Setter != c.setter {
			t.Errorf("%s: bid %s setter %v, want %s %v", c.name, b.Price, b.Setter, c.price, c.setter)
		}
		if !l.Bids[1].Price.Equal(d("49900")) || l.Bids[1].Setter {
			t.Errorf("%s: L1 moved: %+v", c.name, l.Bids[1])
		}
	}

	// Setting dearer than making: an L0 that would set sits out at 10 + 3 bps (49935), whether
	// or not that still sets.
	dear := FeeRates{MakerBps: 0, TakerBps: 5, SetterBps: 3}
	for _, c := range []struct {
		bid    OtherBest
		price  string
		setter bool
	}{{other("49940"), "49935", false}, {other("49930"), "49935", true}, {OtherBest{Known: true}, "49935", true}, {other("49955"), "49950", false}} {
		if b := at(dear, c.bid, unknown).Bids[0]; !b.Price.Equal(d(c.price)) || b.Setter != c.setter {
			t.Errorf("setter dearer, other best %v: bid %s setter %v, want %s %v", c.bid.Price, b.Price, b.Setter, c.price, c.setter)
		}
	}

	// The ask mirrors it: 8 bps out is 50040, so stepping under 50045 is paid for.
	l := at(rebate, unknown, other("50045"))
	if a := l.Asks[0]; !a.Price.Equal(d("50044.9")) || !a.Setter {
		t.Fatalf("ask %s setter %v", a.Price, a.Setter)
	}
}

func TestTakeoutNeedsTheEdgePlusTheTakerFee(t *testing.T) {
	// Flat, takeout on, 25 bps take edge, 5 bps taker fee: the ask must sit 30 bps under fair.
	in := longBook("49000")
	in.Position, in.AvgCost = d("0"), d("0")
	in.Exposure = exposureOf(in.Params, in.Position, d("0"))
	in.Params.Takeout, in.Params.TakerFeeBps = true, 5
	in.BestAsk = dp("49855") // 29 bps under 50000
	view, got := evaluateTakes(in)
	if got != nil || view.Buy.Blocker != "no edge" || view.Buy.FeeBps != 5 || *view.Buy.EdgeBps != 24 {
		t.Fatalf("29 bps gross is 24 net, short of 25: %+v %+v", view.Buy, got)
	}
	in.BestAsk = dp("49850") // 30 bps under
	if _, got = evaluateTakes(in); got == nil || got.Kind != Takeout || got.Side != Buy {
		t.Fatalf("30 bps gross is 25 net: want a takeout, got %+v", got)
	}
}

func TestHaltKindIgnoresFigures(t *testing.T) {
	a := "reference guard: the book's best bid is 571 bps above the reference; check the reference for a corporate action or multiplier"
	b := "reference guard: the book's best bid is 560 bps above the reference; check the reference for a corporate action or multiplier"
	c := "reference guard: the book's best ask is 560 bps below the reference; check the reference for a corporate action or multiplier"
	if haltKind(a) != haltKind(b) {
		t.Fatal("the same halt with a different figure read as a new one")
	}
	if haltKind(b) == haltKind(c) || haltKind("reference stale (1.2s)") != haltKind("reference stale (13.75s)") || haltKind("") != "" {
		t.Fatal("halt kinds")
	}
}
