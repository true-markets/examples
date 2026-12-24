package quoter

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// vwapPnl is a book's PnL after fees worked out from its VWAPs: the matched quantity at the gap
// between them, and the rest marked against its own side's.
func vwapPnl(v *Vwap, mid decimal.Decimal) decimal.Decimal {
	var buy, sell VwapSide
	if v.Buy != nil {
		buy = *v.Buy
	}
	if v.Sell != nil {
		sell = *v.Sell
	}
	pnl := decimal.Min(buy.Qty, sell.Qty).Mul(sell.Price.Sub(buy.Price))
	if open := buy.Qty.Sub(sell.Qty); open.IsPositive() {
		return pnl.Add(open.Mul(mid.Sub(buy.Price)))
	} else {
		return pnl.Add(open.Neg().Mul(sell.Price.Sub(mid)))
	}
}

func addsUp(t *testing.T, step string, e *Engine, mid string) PositionStatus {
	t.Helper()
	p := e.Status().Position
	if p.Vwap == nil {
		t.Fatalf("%s: no VWAPs", step)
	}
	want := d(mid).Sub(p.AvgCost).Mul(p.Qty).Add(p.RealizedPnl).Sub(p.Fees)
	if got := vwapPnl(p.Vwap, d(mid)); !got.Sub(want).Abs().LessThan(d("0.000001")) {
		t.Fatalf("%s: VWAPs make the PnL %s, the position %s (%+v)", step, got, want, p.Vwap)
	}
	return p
}

// Sold low, topped up higher on DeFi, sold again: the VWAPs show the top-up's price with its fee,
// and add up to the same PnL as the position, partial resets included.
func TestVwapsAddUpToThePnl(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	if p := e.Status().Position; p.Vwap == nil || p.Vwap.Buy != nil || p.Vwap.Sell != nil {
		t.Fatalf("a new book's VWAPs %+v", p.Vwap)
	}
	fillBook(e, Sell, "10", "120")
	e.mu.Lock()
	e.applyTopUpFillLocked(&TopUp{Kind: TopUpKind, Qty: d("7"), Price: d("150"), Fee: d("2.1"), CefiAsk: d("151")})
	e.mu.Unlock()
	p := addsUp(t, "topped up", e, "150")
	if !p.Vwap.Buy.Price.Equal(d("150.3")) || !p.Vwap.Buy.Qty.Equal(d("7")) || !p.Vwap.Sell.Price.Equal(d("120")) {
		t.Fatalf("VWAPs buy %+v sell %+v", p.Vwap.Buy, p.Vwap.Sell)
	}
	if !p.Vwap24h.Buy.Price.Equal(d("150.3")) || !p.Vwap24h.Sell.Price.Equal(d("120")) {
		t.Fatalf("24h VWAPs buy %+v sell %+v", p.Vwap24h.Buy, p.Vwap24h.Sell)
	}
	if m := e.Summary(); m.Vwap == nil || m.Vwap24h == nil || !m.Vwap.Buy.Price.Equal(p.Vwap.Buy.Price) || !m.Vwap24h.Sell.Price.Equal(d("120")) {
		t.Fatalf("the desk's summary has VWAPs %+v, 24h %+v", m.Vwap, m.Vwap24h)
	}
	fillBook(e, Sell, "7", "150.68")
	e.AddFee(FeeAt{Side: Sell, Fee: d("0.5"), At: time.Now()})
	addsUp(t, "sold again", e, "150")

	// What's held on a PnL reset counts at its cost; what's dropped on a position reset goes.
	e.ResetPosition(ResetParts{PnL: true})
	p = addsUp(t, "PnL reset", e, "150")
	if p.Vwap.Buy != nil || !p.Vwap.Sell.Qty.Equal(d("10")) || p.Vwap24h.Sell != nil {
		t.Fatalf("after a PnL reset %+v, 24h %+v", p.Vwap, p.Vwap24h)
	}
	fillBook(e, Buy, "14", "149")
	addsUp(t, "flipped long", e, "150")
	e.ResetPosition(ResetParts{Position: true})
	p = addsUp(t, "position reset", e, "150")
	if !p.Vwap.Buy.Qty.Equal(p.Vwap.Sell.Qty) {
		t.Fatalf("after a position reset %+v %+v", p.Vwap.Buy, p.Vwap.Sell)
	}
}

// The last day leaves older fills out, and says when the journal doesn't go back far enough.
func TestVwap24hWindow(t *testing.T) {
	now := time.Now()
	j := NewJournal()
	m := Market{Symbol: "BTC-USDC", QuoteSymbol: "USDC"}
	j.Add(m, Fill{Side: Buy, Qty: d("1"), Price: d("100"), Time: now.Add(-25 * time.Hour)}, d("100"))
	j.Add(m, Fill{Side: Buy, Qty: d("1"), Price: d("200"), Time: now.Add(-time.Hour)}, d("200"))
	j.Add(Market{Symbol: "ETH-USDC"}, Fill{Side: Buy, Qty: d("1"), Price: d("9"), Time: now}, d("9"))
	from := now.Add(-vwapWindow)
	s, since := j.SideTotals("BTC-USDC", from)
	if !s.Bought.Equal(d("1")) || !s.BoughtQuote.Equal(d("200")) || !since.Equal(from) {
		t.Fatalf("%+v since %s", s, since)
	}
	for range journalSize {
		j.Add(m, Fill{Side: Sell, Qty: d("1"), Price: d("210"), Time: now}, d("210"))
	}
	if s, since = j.SideTotals("BTC-USDC", from); !since.Equal(now) || s.Bought.IsPositive() {
		t.Fatalf("a full journal: %+v since %s", s, since)
	}
}

// The VWAPs carry across a restart. From a state file without them they're rebuilt from the
// journal, or start again from what was held when it no longer holds every fill.
func TestVwapsAcrossARestart(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	fillBook(e, Buy, "0.002", "49990")
	fillBook(e, Sell, "0.001", "50010")
	want, _ := json.Marshal(e.Status().Position.Vwap)

	restart := func(change func(*State)) PositionStatus {
		raw, err := json.Marshal(desk.State())
		if err != nil {
			t.Fatal(err)
		}
		var saved State
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		saved.SavedAt = time.Now()
		change(&saved)
		next := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
		if err := next.Restore(&saved); err != nil {
			t.Fatal(err)
		}
		return addBook(t, next, "BTC-USDC", testParams()).Status().Position
	}
	old := func(s *State) {
		b := s.Books["BTC-USDC"]
		b.Position.Sides = nil
		s.Books["BTC-USDC"] = b
	}
	for name, change := range map[string]func(*State){"saved": func(*State) {}, "rebuilt": old} {
		if got, _ := json.Marshal(restart(change).Vwap); string(got) != string(want) {
			t.Fatalf("%s: %s, want %s", name, got, want)
		}
	}
	p := restart(func(s *State) { old(s); s.Journal.Trades = s.Journal.Trades[1:] })
	if p.Vwap == nil || !p.Vwap.Since.After(p.Since) || p.Vwap.Sell != nil || !p.Vwap.Buy.Qty.Equal(p.Qty) || !p.Vwap.Buy.Price.Equal(p.AvgCost) {
		t.Fatalf("with a fill missing: %+v", p.Vwap)
	}
}

// A count that started late takes in what happens from then on, leaves out the fee of an earlier
// fill, keeps its start across restarts, and starts with the PnL again after a reset.
func TestVwapsCountedFromAnOldStateFile(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	start := time.Now().Add(-48 * time.Hour)
	upgraded := time.Now().Add(-time.Hour)
	e.restoreState(BookState{Since: start, Position: PositionState{Qty: d("-2"), AvgCost: d("100"), RealizedPnl: d("50"), Fees: d("1"), VolumeBase: d("40")}}, upgraded)
	fillBook(e, Buy, "1", "90")
	e.AddFee(FeeAt{Side: Buy, Fee: d("0.5"), At: time.Now()})
	e.AddFee(FeeAt{Side: Sell, Fee: d("3"), At: upgraded.Add(-time.Minute)})
	p := e.Status().Position
	if !p.Fees.Equal(d("4.5")) || !p.RealizedPnl.Equal(d("60")) {
		t.Fatalf("PnL %+v", p)
	}
	if v := p.Vwap; !v.Since.Equal(upgraded) || !v.Sell.Price.Equal(d("100")) || !v.Sell.Qty.Equal(d("2")) || !v.Buy.Price.Equal(d("90.5")) {
		t.Fatalf("VWAPs %+v %+v since %s", v.Buy, v.Sell, v.Since)
	}
	raw, _ := json.Marshal(e.saveState())
	var again BookState
	if err := json.Unmarshal(raw, &again); err != nil {
		t.Fatal(err)
	}
	e.restoreState(again, time.Now())
	if v := e.Status().Position.Vwap; !v.Since.Equal(upgraded) || !v.Buy.Price.Equal(d("90.5")) {
		t.Fatalf("after another restart %+v since %s", v.Buy, v.Since)
	}
	e.ResetPosition(ResetParts{PnL: true})
	if p := addsUp(t, "PnL reset", e, "95"); !p.Vwap.Since.Equal(p.Since) {
		t.Fatalf("after a reset the VWAPs count from %s, the PnL from %s", p.Vwap.Since, p.Since)
	}
}
