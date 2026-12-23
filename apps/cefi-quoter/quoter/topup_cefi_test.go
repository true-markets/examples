package quoter

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestOfferFrom(t *testing.T) {
	p := topUpParams() // 20 bps of refill profit, at most 50 over
	fees := FeeRates{MakerBps: 2, TakerBps: 5}
	ref := d("100")
	lv := func(xs ...string) (out []depthLevel) {
		for i := 0; i < len(xs); i += 2 {
			out = append(out, depthLevel{price: d(xs[i]), qty: d(xs[i+1])})
		}
		return
	}
	for _, c := range []struct {
		name          string
		asks          []depthLevel
		ownBest       string
		qty, limit    string
		full          bool
		price, reason string
	}{
		{"one level", lv("100.1", "20"), "0", "10", "100.1", true, "100.15005", ""},
		{"two levels, averaged", lv("100.1", "5", "100.2", "20"), "0", "10", "100.2", true, "100.200075", ""},
		{"stops at the premium", lv("100.1", "5", "100.3", "20"), "0", "5", "100.1", false, "100.15005", ""},
		{"all too dear", lv("100.3", "20"), "0", "0", "0", false, "100.35015", "most allowed is 50"},
		{"stops below our own ask", lv("100.1", "5", "100.2", "20"), "100.2", "5", "100.1", false, "100.15005", ""},
		{"ours is ahead", lv("100.1", "0", "100.2", "20"), "100.1", "0", "0", false, "100.2501", "our own ask"},
		{"dust", lv("100.1", "0.001"), "0", "0", "100.1", false, "100.15005", "under $1"},
		{"empty", nil, "0", "0", "0", false, "0", "no asks"},
	} {
		o := offerFrom(c.asks, d(c.ownBest), d("10"), ref, p, fees)
		if !o.Qty.Equal(d(c.qty)) || !o.limit.Equal(d(c.limit)) || o.Full != c.full || !o.Price.Equal(d(c.price)) ||
			(c.reason == "") != (o.Blocker == "") || !strings.Contains(o.Blocker, c.reason) {
			t.Errorf("%s: %+v", c.name, o)
		}
	}
	if o := offerFrom(lv("100.1", "20"), decimal.Zero, d("10"), decimal.Zero, p, fees); o.Blocker != "no reference price" {
		t.Errorf("no reference: %+v", o)
	}
}

// cefiDesk is a book out of BTC with a CeFi ask at 50010 for 1 BTC (shortBook) and DeFi at defiPrice.
func cefiDesk(t *testing.T, defi *fakeDefi, perMin int, extQty, ask string, fromBook bool, full string) (*Desk, *Engine, *fakeExchange) {
	t.Helper()
	fx := newFake(map[string]string{"btc": "0", "usdc": "100000"})
	fx.extAsk, fx.extAskQty = d(ask), d(extQty)
	var venue DefiVenue
	if defi != nil {
		defi.fx, defi.moves = fx, map[string]decimal.Decimal{}
		venue = defi
	}
	desk := startTopUpDesk(t, fx, venue, perMin)
	p := topUpParams()
	p.TopUpBook, p.TopUpInventory, p.MaxPosition = fromBook, d(full), d(full)
	return desk, shortBook(t, desk, "BTC-USDC", "BTC-USD", "50000", ask, p), fx
}

func topUpDone(t *testing.T, e *Engine) TopUp {
	t.Helper()
	waitFor(t, "the top-up to finish", func() bool {
		v := e.Status().TopUp
		return len(v.History) == 1 && v.Current == nil
	})
	return e.Status().TopUp.History[0]
}

func TestTopUpBuysOnCefiWhenCheaper(t *testing.T) {
	defi := &fakeDefi{price: d("50100")}
	desk, e, fx := cefiDesk(t, defi, 4, "1", "50010", true, "0.01")
	h := topUpDone(t, e)
	s := e.Status()
	if h.Kind != string(CefiTopUp) || h.Stage != StageDone || !h.Qty.Equal(d("0.007")) || h.DefiPrice == nil || h.EdgeBps <= 0 {
		t.Fatalf("top-up %+v", h)
	}
	if defi.count("quote") != 1 || defi.count("execute") != 0 || defi.count("allocate") != 0 {
		t.Fatalf("defi calls %v", defi.log)
	}
	if !s.Position.Qty.Equal(d("-0.002")) || s.Stats.TopUps != 1 || s.Stats.Takes != 0 || s.Stats.TakeFills != 0 {
		t.Fatalf("position %s stats %+v", s.Position.Qty, s.Stats)
	}
	if l := s.TopUp.Last; !l.Bought || l.Source != SourceCefi || l.Cefi == nil || !l.Cefi.Full {
		t.Fatalf("check %+v", l)
	}
	if !aside(desk).IsZero() {
		t.Fatalf("%s USDC still set aside", aside(desk))
	}
	// Journaled against the DeFi price it beat, and out of the edge averages.
	r := desk.Trades(0)
	if len(r.Trades) != 1 || r.Trades[0].Kind != string(CefiTopUp) || r.Trades[0].Benchmark != BenchmarkDefi || r.Trades[0].OrderID == "" {
		t.Fatalf("journal %+v", r.Trades)
	}
	if r.Total.EdgeBps != nil || r.Total.TopUpSavings == nil || *r.Total.TopUpSavings <= 0 {
		t.Fatalf("summary %+v", r.Total)
	}
	// Nothing is left counted as on its way from DeFi, and one IOC did it.
	e.mu.Lock()
	stranded := e.topUp.stranded
	e.mu.Unlock()
	if !stranded.IsZero() || fx.counts()["take"] != 1 {
		t.Fatalf("stranded %s, log %v", stranded, fx.log)
	}
}

func TestTopUpStaysOnDefi(t *testing.T) {
	for _, c := range []struct {
		name, defi, full string
		fromBook         bool
	}{
		{"DeFi cheaper", "50000", "0.01", true},
		{"CeFi cheaper but short of the whole amount", "50100", "2", true}, // wants 1.4, and 1 is on offer
		{"the option off", "50100", "0.01", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			defi := &fakeDefi{price: d(c.defi)}
			_, e, fx := cefiDesk(t, defi, 4, "1", "50010", c.fromBook, c.full)
			if h := topUpDone(t, e); h.Kind != "" || defi.count("execute") != 1 {
				t.Fatalf("top-up %+v, defi %v", h, defi.log)
			}
			if fx.counts()["take"] != 0 {
				t.Fatalf("bought on CeFi too: %v", fx.log)
			}
		})
	}
}

func TestTopUpFallsBackToCefi(t *testing.T) {
	// DeFi too dear.
	defi := &fakeDefi{price: d("50800")}
	_, e, _ := cefiDesk(t, defi, 4, "1", "50010", true, "0.01")
	if h := topUpDone(t, e); h.Kind != string(CefiTopUp) || defi.count("execute") != 0 {
		t.Fatalf("too dear: %+v %v", h, defi.log)
	}
	// No DeFi quote in the budget, and no DeFi venue at all: nothing to measure it against.
	for name, v := range map[string]*fakeDefi{"no budget": {price: d("50000")}, "no venue": nil} {
		desk, e, _ := cefiDesk(t, v, 0, "1", "50010", true, "0.01")
		h := topUpDone(t, e)
		if h.Kind != string(CefiTopUp) || h.DefiPrice != nil || (v != nil && v.count("quote") != 0) {
			t.Fatalf("%s: %+v", name, h)
		}
		if tr := desk.Trades(0).Trades; len(tr) != 1 || !tr[0].Unpriced {
			t.Fatalf("%s: journal %+v", name, tr)
		}
		if s := e.Summary().TopUp; s == nil {
			t.Fatalf("%s: no summary", name)
		}
	}
}

// Both too dear: it buys nothing. And an ask that leaves before the IOC gets there costs nothing.
func TestTopUpCefiBuysNothing(t *testing.T) {
	defi := &fakeDefi{price: d("50800")}
	_, e, fx := cefiDesk(t, defi, 4, "1", "50500", true, "0.01")
	waitFor(t, "a check", func() bool { return e.Status().TopUp.Last != nil })
	time.Sleep(100 * time.Millisecond)
	if v := e.Status().TopUp; v.Last.Bought || v.Last.Cefi == nil || v.Last.Cefi.Blocker == "" || fx.counts()["take"] != 0 {
		t.Fatalf("too dear: %+v", v.Last)
	}

	_, e, _ = cefiDesk(t, &fakeDefi{price: d("50100")}, 4, "0", "50010", true, "0.01")
	waitFor(t, "the IOC to come back empty", func() bool {
		l := e.Status().TopUp.Last
		return l != nil && strings.Contains(l.Decision, "bought nothing")
	})
	if s := e.Status(); s.TopUp.Current != nil || len(s.TopUp.History) != 0 || s.Stats.TopUps != 0 || s.TopUp.NextCheckAt == nil {
		t.Fatalf("after an empty IOC: %+v", s.TopUp)
	}
}

// A CeFi top-up under way isn't saved as stock on its way from DeFi: its order is saved instead.
func TestCefiTopUpIsNotStranded(t *testing.T) {
	e := &Engine{book: NewBook("cq", "1"), topUp: topUpState{current: &TopUp{Kind: string(CefiTopUp), Qty: d("1")}}}
	if s := e.saveState(); !s.TopUpStranded.IsZero() {
		t.Fatalf("stranded %s", s.TopUpStranded)
	}
}
