package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

const periodSym = "BTC-UD5M-2612102200"

// periodDesk runs a desk following one ACTIVE period (YES y1, NO n1) on the fake exchange, with
// the reference and the index streaming. The chain starts stopped. saved, if any, is the state a
// last run left.
func periodDesk(t *testing.T, fx *fakeExchange, open time.Time, saved ...*State) *Desk {
	t.Helper()
	fx.noOf = map[string]string{"y1": "n1"}
	inst := instrument(t, periodJSON(periodSym, "1", "ACTIVE", "100000", "INVALID", open))
	listed := []tm.Instrument{inst}
	desk := NewDesk(DeskConfig{
		Mode: "live", Environment: "test", IDPrefix: "cq", Defaults: testParams(),
		Venue: fx, NewTransport: fx.transport, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Instruments: func(context.Context) ([]tm.Instrument, error) { return listed, nil },
	})
	fx.desk = desk
	for _, st := range saved {
		if err := desk.Restore(st); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go desk.Run(ctx)
	for _, c := range []string{ConnDropCopy, ConnMarket, ConnReference} {
		desk.SetConn(c, true, "")
	}
	if err := desk.AddChain(ctx, "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	// BTC at 100,000 against a 100,000 strike: fair is near one half all test long.
	go func() {
		for ctx.Err() == nil {
			now := time.Now()
			m := decimal.NewFromInt(100_000)
			desk.OnTick(reference.Tick{Reference: "BTC-USD", Mid: m, Bid: m, Ask: m, Time: now, Seen: now})
			desk.OnMarket(tm.Message{Channel: "INDEX", Data: json.RawMessage(fmt.Sprintf(
				`{"observable_id": "77", "interval_start": "%d", "interval_end": "%d", "last": "100000", "twap": "100000", "state": "ACTIVE"}`,
				now.Add(-time.Second).UnixNano(), now.UnixNano()))})
			desk.OnMarket(tm.Message{Channel: "EBBO", Data: json.RawMessage(`{"symbol": "` + periodSym + `", "info": {}}`)})
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return desk
}

func periodEngine(desk *Desk) *Engine {
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if c := desk.chains["BTC-UD5M"]; c != nil {
		if db := c.engines["1"]; db != nil {
			return db.engine
		}
	}
	return nil
}

// restingBy is the quantity resting on the fake exchange for one side and flag.
func (f *fakeExchange) restingBy(side Side, flag Flag) decimal.Decimal {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := decimal.Zero
	for _, o := range f.orders {
		if o.dc.Side == string(side) && o.flag == flag {
			total = total.Add(d(o.dc.LeavesQty))
		}
	}
	return total
}

func (f *fakeExchange) balance(asset string) decimal.Decimal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.balances[asset]
}

// The whole flag cycle on one period: flat it bids plain YES and asks OPEN_ON_FILL; once it holds
// NO its bids buy that back with CLOSE_ON_FILL, never past what's held; once flat again they're
// plain; and holding YES its asks sell it plainly. The exchange refuses nothing for coverage, and
// no plain buy is ever sent while NO is held.
func TestPeriodQuotesWithTheRightFlags(t *testing.T) {
	fx := newFake(map[string]string{"usdc": "10000"})
	open := time.Now().Add(-time.Minute)
	desk := periodDesk(t, fx, open)
	full := DefaultChainParams().Size.Mul(decimal.NewFromInt(3))

	waitFor(t, "a period engine", func() bool { return periodEngine(desk) != nil })
	e := periodEngine(desk)
	waitFor(t, "a priced ladder while stopped", func() bool { return len(e.Status().Targets) == 6 })
	if fx.resting("") != 0 {
		t.Fatal("quoted a stopped chain")
	}

	if err := desk.SetChainQuoting("BTC-UD5M", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "flat: plain bids and OPEN_ON_FILL asks", func() bool {
		return fx.restingBy(Buy, Plain).Equal(full) && fx.restingBy(Sell, OpenOnFill).Equal(full) && settled(e)
	})
	// The asks' hold is 1 - price of the quote: about half of each share here, not the share.
	if held := fx.held("usdc"); held.LessThan(d("120")) || held.GreaterThan(d("170")) {
		t.Fatalf("usdc held %s", held)
	}

	// An ask fills: the period holds 50 NO. The plain bids come down and CLOSE_ON_FILL bids for
	// exactly the 50 NO held go up.
	fx.fill(periodSym, Sell)
	waitFor(t, "CLOSE_ON_FILL bids for the NO held", func() bool {
		return fx.restingBy(Buy, CloseOnFill).Equal(d("50")) && fx.restingBy(Buy, Plain).IsZero() && settled(e)
	})
	if s := e.Status(); !s.Outcome.No.Equal(d("50")) || !s.Outcome.Net.Equal(d("-50")) || s.Outcome.BidNote == "" {
		t.Fatalf("outcome status %+v", s.Outcome)
	}

	// The CLOSE_ON_FILL bid fills: flat again, so plain bids.
	fx.fill(periodSym, Buy)
	waitFor(t, "plain bids again", func() bool {
		return fx.restingBy(Buy, Plain).Equal(full) && fx.restingBy(Buy, CloseOnFill).IsZero() && settled(e)
	})
	if !fx.balance("n1").IsZero() || !e.Net().IsZero() {
		t.Fatalf("NO left %s, net %s", fx.balance("n1"), e.Net())
	}

	// A plain bid fills: long 50 YES. The OPEN_ON_FILL asks come down; plain asks for the 50 go up.
	fx.fill(periodSym, Buy)
	waitFor(t, "plain asks for the YES held", func() bool {
		return fx.restingBy(Sell, Plain).Equal(d("50")) && fx.restingBy(Sell, OpenOnFill).IsZero() && settled(e)
	})

	if c := fx.counts(); c["coverage"] != 0 || c["both"] != 0 || c["reject"] != 0 {
		t.Fatalf("exchange counts %v", c)
	}
	if s := e.Status(); s.Stats.Fills != 3 || s.Stats.Rejects != 0 {
		t.Fatalf("stats %+v", s.Stats)
	}

	// Stopping the chain pulls every quote.
	if err := desk.SetChainQuoting("BTC-UD5M", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "quotes pulled", func() bool { return fx.resting("") == 0 })
}

// Quotes come down when the period can't be priced, and go back up when it can; and they come
// down for good once the settlement window is within the pull buffer.
func TestPeriodPullsQuotes(t *testing.T) {
	fx := newFake(map[string]string{"usdc": "10000"})
	open := time.Now().Add(-time.Minute)
	desk := periodDesk(t, fx, open)
	if err := desk.SetChainQuoting("BTC-UD5M", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "quoting", func() bool { return fx.resting("") == 6 })
	e := periodEngine(desk)

	// The exchange's index goes stale: the period can't be priced.
	desk.mu.Lock()
	desk.indexes["77"].seen = time.Now().Add(-time.Minute)
	desk.indexes["77"].state = "STALE"
	desk.mu.Unlock()
	// The feed sends ACTIVE again within 100ms; the pull happens if a desk cycle sees STALE first.
	// Either way the engine must not be left quoting a period that can't be priced, so check the
	// guard directly as well.
	desk.mu.Lock()
	c := desk.chains["BTC-UD5M"]
	pr := desk.priceLocked(c, c.periods["1"], time.Now())
	desk.mu.Unlock()
	if pr.Fair != nil {
		t.Fatalf("priced a stale index: %+v", pr)
	}
	e.OnReferenceProblem("can't price the period: test")
	waitFor(t, "back to quoting once priceable", func() bool { return fx.resting("") == 6 && e.Status().State == "quoting" })

	// The pull buffer now reaches past the expiry: everything comes down and stays down.
	if _, err := desk.UpdateChainParams("BTC-UD5M", []byte(`{"pullBufferSecs": 3600}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pulled before the settlement window", func() bool { return fx.resting("") == 0 })
	if s := e.Status(); s.State != "waiting" || s.Reason != "within 3600s of the settlement window" {
		t.Fatalf("state %s reason %q", s.State, s.Reason)
	}
}

// A period that has paid out is dropped, and its engine with it once its orders are gone.
func TestPeriodEngineRetiresWithItsPeriod(t *testing.T) {
	fx := newFake(map[string]string{"usdc": "10000"})
	open := time.Now().Add(-time.Minute)
	desk := periodDesk(t, fx, open)
	waitFor(t, "a period engine", func() bool { return periodEngine(desk) != nil })
	if err := desk.RemoveChain("BTC-UD5M"); err == nil {
		t.Fatal("removed a chain whose period still has an engine")
	}
	desk.OnInstrument(instrument(t, periodJSON(periodSym, "1", "SETTLED", "100000", "YES", time.Now().Add(-time.Minute))))
	waitFor(t, "engine retired", func() bool { return periodEngine(desk) == nil })
	desk.mu.Lock()
	_, routed := desk.byInstrument["1"]
	desk.mu.Unlock()
	if routed {
		t.Fatal("drop copies still routed to a retired engine")
	}
	if err := desk.RemoveChain("BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
}

// A restart keeps a period's fills and PnL (which its max loss counts), and the engine reads its
// shares back from the balances.
func TestPeriodStateCarriesAcrossARestart(t *testing.T) {
	fx := newFake(map[string]string{"usdc": "10000"})
	open := time.Now().Add(-time.Minute)
	desk := periodDesk(t, fx, open)
	if err := desk.SetChainQuoting("BTC-UD5M", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "quoting", func() bool { return fx.resting("") == 6 })
	fx.fill(periodSym, Sell)
	e := periodEngine(desk)
	waitFor(t, "the fill counted", func() bool { return e.Status().Stats.Fills == 1 })
	saved := desk.State()
	if _, ok := saved.Periods[periodSym]; !ok {
		t.Fatalf("no period in the state: %+v", saved.Periods)
	}

	fx2 := newFake(map[string]string{"usdc": "10000", "n1": "50"})
	next := periodDesk(t, fx2, open, &saved)
	waitFor(t, "a period engine", func() bool { return periodEngine(next) != nil })
	e2 := periodEngine(next)
	waitFor(t, "shares from the balances", func() bool { o := e2.Status().Outcome; return o != nil && o.No.Equal(d("50")) })
	if st := e2.Status(); st.Stats.Fills != 1 || !st.Position.Qty.Equal(d("-50")) {
		t.Fatalf("restored stats %+v position %+v", st.Stats, st.Position)
	}
	if next.State().Periods[periodSym].Stats.Fills != 1 {
		t.Fatal("the restored period isn't saved again")
	}
}
