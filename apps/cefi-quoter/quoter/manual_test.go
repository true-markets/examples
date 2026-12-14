package quoter

import (
	"testing"
	"time"
)

// Each part of a reset starts only its own counts again.
func TestResetParts(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	fillBook(e, Buy, "0.002", "50000")
	fillBook(e, Sell, "0.001", "51000") // realizes 1
	since := e.Status().Position.Since
	time.Sleep(2 * time.Millisecond)

	if err := desk.ResetPosition("BTC-USDC", ResetParts{Position: true}); err != nil {
		t.Fatal(err)
	}
	s := e.Status()
	if !s.Position.Qty.IsZero() || !s.Position.AvgCost.IsZero() || !s.Position.RealizedPnl.Equal(d("1")) || s.Stats.Fills != 2 || !s.Position.Since.Equal(since) {
		t.Fatalf("position only: %+v %+v", s.Position, s.Stats)
	}

	fillBook(e, Buy, "0.001", "50000")
	if err := desk.ResetPosition("BTC-USDC", ResetParts{PnL: true}); err != nil {
		t.Fatal(err)
	}
	s = e.Status()
	if !s.Position.Qty.Equal(d("0.001")) || !s.Position.AvgCost.Equal(d("50000")) || !s.Position.RealizedPnl.IsZero() || !s.Position.VolumeQuote.IsZero() || !s.Position.Since.After(since) || s.Stats.Fills != 3 {
		t.Fatalf("PnL only: %+v %+v", s.Position, s.Stats)
	}

	if err := desk.ResetPosition("BTC-USDC", ResetParts{Activity: true}); err != nil {
		t.Fatal(err)
	}
	if s = e.Status(); s.Stats.Fills != 0 || !s.Position.Qty.Equal(d("0.001")) {
		t.Fatalf("activity only: %+v %+v", s.Position, s.Stats)
	}
}

func TestParseResetParts(t *testing.T) {
	for in, want := range map[string]ResetParts{
		"":                      ResetAll,
		"all":                   ResetAll,
		"position":              {Position: true},
		"pnl, activity":         {PnL: true, Activity: true},
		"position,pnl,activity": ResetAll,
	} {
		got, err := ParseResetParts(in)
		if err != nil || got != want {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	if _, err := ParseResetParts("orders"); err == nil {
		t.Error("an unknown part should be refused")
	}
}

// A fill placed by hand, added to the book, moves the position and its cost like one of the
// quoter's own: buying back a short below where it was sold realizes the difference. It's kept
// out of the edge averages, and can't be added twice.
func TestManualFillsCountInThePosition(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	fillOrder(e, Sell, "0.002", "50000", "q1")

	bps := "10"
	buy := ManualFill{ID: "m1-o9", OrderID: "o9", Side: Buy, Price: d("48000"), Qty: d("0.002"), FeeBps: &bps, Liquidity: "TAKER", Time: time.Now()}
	own := ManualFill{ID: "m2-q1", OrderID: "q1", Side: Sell, Price: d("50000"), Qty: d("0.002"), Time: time.Now()}

	// A dry run says what would be added, and changes nothing.
	res, err := desk.AddManualFills("BTC-USDC", []ManualFill{buy, own}, true)
	if err != nil || res.Added != 1 || res.Skipped["m2-q1"] == "" || !res.DryRun {
		t.Fatalf("dry run %+v %v", res, err)
	}
	if p := e.Status().Position; !p.Qty.Equal(d("-0.002")) {
		t.Fatalf("a dry run moved the position: %+v", p)
	}

	res, err = desk.AddManualFills("BTC-USDC", []ManualFill{buy}, false)
	if err != nil || res.Added != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	p := e.Status().Position
	if !p.Qty.IsZero() || !p.RealizedPnl.Equal(d("4")) || !p.Fees.Equal(d("0.096")) {
		t.Fatalf("position %+v", p)
	}

	r := desk.journal.Report(0)
	tr := r.Trades[0]
	if !tr.Manual || tr.Kind != ManualKind || tr.FillID != "m1-o9" || tr.Liquidity != "TAKER" || tr.Fee == nil || !tr.Fee.Equal(d("0.096")) {
		t.Fatalf("trade %+v", tr)
	}
	if r.Total.Trades != 2 || r.Total.ByKind[ManualKind] != 1 {
		t.Fatalf("summary %+v", r.Total)
	}

	// Again, and one of the quoter's own fills offered as if it were manual: both skipped.
	res, err = desk.AddManualFills("BTC-USDC", []ManualFill{buy, own}, false)
	if err != nil || res.Added != 0 || len(res.Skipped) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if p := e.Status().Position; !p.Qty.IsZero() {
		t.Fatalf("position moved on a skipped fill: %+v", p)
	}

	if _, err := desk.AddManualFills("BTC-USDC", []ManualFill{{ID: "x", Side: "HOLD", Price: d("1"), Qty: d("1")}}, false); err == nil {
		t.Fatal("a bad side should be refused")
	}
}

// Fills added together count oldest first, so the cost comes out as it would have.
func TestManualFillsApplyOldestFirst(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "1", "usdc": "100000"}))
	e := addBook(t, desk, "BTC-USDC", testParams())
	now := time.Now()
	_, err := desk.AddManualFills("BTC-USDC", []ManualFill{
		{ID: "b", OrderID: "o2", Side: Sell, Price: d("51000"), Qty: d("0.001"), Time: now},
		{ID: "a", OrderID: "o1", Side: Buy, Price: d("50000"), Qty: d("0.002"), Time: now.Add(-time.Minute)},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if p := e.Status().Position; !p.Qty.Equal(d("0.001")) || !p.RealizedPnl.Equal(d("1")) {
		t.Fatalf("position %+v", p)
	}
}
