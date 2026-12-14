package quoter

import (
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// A size that drifts by an increment isn't worth a modify on its own; one that drifts past the
// tolerance is, and so is any shrink the position limit forces.
func TestPlanResizesOnlyPastTheTolerance(t *testing.T) {
	o := resting("a0", Sell, 0, "68.965", "2.196")
	plan := func(tg Target) []Step {
		return Plan(PlanInput{Asks: []Target{tg}, Orders: []Order{o}, ThresholdBps: 2})
	}
	if s := plan(Target{Side: Sell, Price: d("68.965"), Qty: d("2.197")}); len(s) != 0 {
		t.Fatalf("one increment more: %+v", s)
	}
	if s := plan(Target{Side: Sell, Price: d("68.965"), Qty: d("2.1")}); len(s) != 0 {
		t.Fatalf("4%% less: %+v", s)
	}
	if s := plan(Target{Side: Sell, Price: d("68.965"), Qty: d("2.5")}); len(s) != 1 || !s[0].Qty.Equal(d("2.5")) {
		t.Fatalf("14%% more: %+v", s)
	}
	if s := plan(Target{Side: Sell, Price: d("68.965"), Qty: d("2.19"), Capped: true}); len(s) != 1 || !s[0].Qty.Equal(d("2.19")) {
		t.Fatalf("over the position limit: %+v", s)
	}
	// A price move past the threshold takes the new size with it.
	if s := plan(Target{Side: Sell, Price: d("69.1"), Qty: d("2.197")}); len(s) != 1 || !s[0].Qty.Equal(d("2.197")) || !s[0].Price.Equal(d("69.1")) {
		t.Fatalf("price move: %+v", s)
	}
}

// What production did: a book sized in dollars, quoting with nearly all its budget, sent a modify
// per order nearly every cycle as the reference ticked and the free balance shifted, though no
// price moved past the threshold. Replays 300 cycles of that and counts the modifies.
func TestRequotesDontChaseEveryTick(t *testing.T) {
	p := testParams()
	p.SizeUnit, p.QuoteSize, p.Levels, p.LevelSizeMult = SizeInQuote, d("100"), 3, 1.5
	p.ModifyThresholdBps = 1_000 // no price ever moves far enough: every modify is for size alone
	var orders []Order
	modifies := 0
	mid := d("68")
	for i := 0; i < 300; i++ {
		mid = mid.Add(d("0.0007")) // 0.1 bp a tick: 300 ticks is 31 bps
		// Two thirds of the third bid is funded, give or take what other books are doing.
		budget := d("300").Add(decimal.NewFromInt(int64(i%7 - 3)).Div(d("10")))
		l := BuildLadder(LadderInput{Reference: mid, Params: p.InBase(mid), BudgetQuote: budget, BudgetBase: d("100")})
		for _, s := range Plan(PlanInput{Bids: l.Bids, Asks: l.Asks, Orders: orders, ThresholdBps: p.ModifyThresholdBps}) {
			switch s.Kind {
			case Create:
				orders = append(orders, resting(fmt.Sprint(s.Side, s.Level), s.Side, s.Level, s.Price.String(), s.Qty.String()))
			case Modify:
				modifies++
				for j := range orders {
					if orders[j].ExternalID == s.ExternalID {
						orders[j].Price, orders[j].Qty, orders[j].Leaves = s.Price, s.Qty, s.Qty
					}
				}
			}
		}
	}
	if len(orders) != 6 {
		t.Fatalf("orders %d", len(orders))
	}
	if modifies != 0 {
		t.Fatalf("%d modifies in 300 cycles with no price past the threshold", modifies)
	}
}

func balancesRead(asset, balance, unsettled, orderHold string) *tm.Balances {
	b := &tm.Balances{}
	b.Balances = append(b.Balances, struct {
		AssetID      tm.Str `json:"asset_id"`
		Balance      string `json:"balance"`
		Unsettled    string `json:"unsettled"`
		OrderHold    string `json:"order_hold"`
		TransferHold string `json:"transfer_hold"`
	}{AssetID: tm.Str(asset), Balance: balance, Unsettled: unsettled, OrderHold: orderHold})
	return b
}

// The 9:33 ANTC rejects: a fill the exchange's order check knew about and its balance read didn't
// yet. After one rejection the free balance is held back until a read shows the balance moved.
func TestLedgerHoldsBackAfterABalanceReject(t *testing.T) {
	l := NewLedger()
	l.OnBalances(balancesRead("antc", "0.49431395", "0", "0.412")) // the stale read: 0.041 sold isn't in it
	if !l.Free("antc").Equal(d("0.08231395")) {
		t.Fatalf("free %s", l.Free("antc"))
	}
	l.HoldBack("antc")
	if !l.Free("antc").IsZero() || !l.Due(time.Hour, time.Hour) {
		t.Fatalf("held back: free %s", l.Free("antc"))
	}
	l.OnBalances(balancesRead("antc", "0.49431395", "0", "0.412")) // still stale
	if !l.Free("antc").IsZero() {
		t.Fatalf("an unchanged read handed it back: %s", l.Free("antc"))
	}
	l.OnBalances(balancesRead("antc", "0.49431395", "-0.041", "0.412")) // caught up
	if !l.Free("antc").Equal(d("0.04131395")) {
		t.Fatalf("after the read moved: %s", l.Free("antc"))
	}
	// Trust lifts it at once; so does time.
	l.HoldBack("antc")
	l.Trust("antc")
	if !l.Free("antc").Equal(d("0.04131395")) {
		t.Fatalf("trusted: %s", l.Free("antc"))
	}
	l.HoldBack("antc")
	l.assets["antc"].heldBackUntil = time.Now().Add(-time.Second)
	if !l.Free("antc").Equal(d("0.04131395")) {
		t.Fatalf("expired: %s", l.Free("antc"))
	}
}

// What a top-up or an arb brought from DeFi isn't held back: its completed allocation lifts it.
func TestCompletedAllocationLiftsAHoldBack(t *testing.T) {
	fx := newFake(map[string]string{"btc": "0.1", "usdc": "100000"})
	defi := &fakeDefi{fx: fx, price: d("50000"), moves: map[string]decimal.Decimal{}}
	desk := startTopUpDesk(t, fx, defi, 4)
	e := addBook(t, desk, "BTC-USDC", testParams())
	waitFor(t, "balances", func() bool { return e.ledger.Fetched("btc", "usdc") })
	// Let the book's top-up loop read its tick before the desk's cleanup restores it.
	time.Sleep(5 * topUpTick)
	e.ledger.HoldBack("btc")
	if !e.ledger.Free("btc").IsZero() {
		t.Fatalf("held back: %s", e.ledger.Free("btc"))
	}
	e.mu.Lock()
	cur := &TopUp{Kind: TopUpKind, Qty: d("0.01"), StartedAt: time.Now()}
	e.topUp.current = cur
	e.allocationDoneLocked(cur, Allocation{Status: "completed"})
	e.mu.Unlock()
	if e.ledger.Free("btc").IsZero() {
		t.Fatal("the allocation didn't lift the hold-back")
	}
}
