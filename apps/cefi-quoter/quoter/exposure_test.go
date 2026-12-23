package quoter

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func TestExposure(t *testing.T) {
	p := testParams()
	p.MaxPosition = d("10")
	// With no quoting inventory: from where it started, limited both ways.
	x := exposureOf(p, d("-10"), d("50"))
	if x.Target || x.Ratio != -1 || !x.SellRoom.IsZero() || !x.BuyRoom.Equal(d("20")) {
		t.Fatalf("from the start: %+v", x)
	}
	// With one: by what it has. The same position, sold well past the limit, doesn't stop the asks.
	p.TopUpInventory = d("20")
	for _, c := range []struct {
		stock string
		ratio float64
		room  string
	}{{"0", -1, "30"}, {"15", -0.25, "15"}, {"20", 0, "10"}, {"25", 0.5, "5"}, {"40", 1, "0"}} {
		x := exposureOf(p, d("-15"), d(c.stock))
		if !x.Target || x.Ratio != c.ratio || !x.BuyRoom.Equal(d(c.room)) || x.SellRoom != nil {
			t.Fatalf("stock %s: %+v", c.stock, x)
		}
	}
	// No limit: the bids run on, and it still leans toward buying when low.
	p.MaxPosition = decimal.Zero
	if x := exposureOf(p, d("0"), d("5")); x.BuyRoom != nil || x.Ratio != -0.75 {
		t.Fatalf("no limit: %+v", x)
	}
}

// The case that started this: a book that had more than its quoting inventory, sold past the max
// position change, and stopped its asks with plenty left to sell.
func TestAsksKeepQuotingPastTheMaxPositionChange(t *testing.T) {
	desk := startDesk(t, newFake(map[string]string{"btc": "0.0076", "usdc": "100000"}))
	p := testParams()
	p.MaxPosition, p.TopUpInventory, p.TopUpTriggerPct, p.TopUpTargetPct, p.SkewBps = d("0.01"), d("0"), 80, 20, 5
	e := addBook(t, desk, "BTC-USDC", p)
	e.mu.Lock()
	e.pos.qty, e.pos.avgCost = d("-0.0107"), d("49000")
	e.mu.Unlock()
	tick(desk, "BTC-USD", "50000")
	waitFor(t, "the asks to stop", func() bool {
		s := e.Status()
		return len(s.Warnings) == 1 && strings.Contains(s.Warnings[0], "no asks: the max position change is reached")
	})
	e.mu.Lock()
	e.params.TopUpInventory = d("0.01")
	e.mu.Unlock()
	e.Nudge()
	waitFor(t, "both sides", func() bool {
		s := e.Status()
		sells := 0
		for _, x := range s.Targets {
			if x.Side == Sell {
				sells++
			}
		}
		return sells > 0 && len(s.Warnings) == 0 && s.Position.Limit.Target && s.Position.Limit.Ratio > -0.25 && s.Position.Limit.Ratio < -0.23
	})
}

func balances(usdc, btc string) *tm.Balances {
	var b tm.Balances
	if err := json.Unmarshal([]byte(`{"balances":[{"asset_id":"usdc","balance":"`+usdc+`"},{"asset_id":"btc","balance":"`+btc+`"}]}`), &b); err != nil {
		panic(err)
	}
	return &b
}

func TestLedgerKeepsTheReserveAndTheMinimum(t *testing.T) {
	l := NewLedger()
	a, b := NewBook("a", "1"), NewBook("b", "2")
	l.Register(a, "btc", "usdc")
	l.Register(b, "eth", "usdc")
	l.OnBalances(balances("1000", "2"))
	l.SetReserve(d("400"))
	l.KeepBase(a, "btc", d("1.5"))
	if got := l.Free("usdc"); !got.Equal(d("600")) {
		t.Fatalf("free USDC %s", got)
	}
	if got := l.Free("btc"); !got.Equal(d("0.5")) {
		t.Fatalf("free BTC %s", got)
	}
	if got := l.SetAside("usdc", d("900")); !got.Equal(d("600")) {
		t.Fatalf("a top-up could set aside %s", got)
	}
	l.Release("usdc", d("600"))
	l.Reserve(a, "btc", decimal.Zero, func(room decimal.Decimal) {
		if !room.Equal(d("0.5")) {
			t.Fatalf("room to sell %s", room)
		}
	})

	// Resting bids hold 300 and 100. Raising the reserve to 800 leaves them 200 between them, each
	// cut by its share, and no more than that.
	a.BeginCreate(Buy, 0, d("100"), d("3"))
	b.BeginCreate(Buy, 0, d("100"), d("1"))
	l.SetReserve(d("800"))
	if x, y := l.Budget(a, "usdc", decimal.Zero), l.Budget(b, "usdc", decimal.Zero); !x.Equal(d("150")) || !y.Equal(d("50")) {
		t.Fatalf("budgets %s and %s, want 150 and 50", x, y)
	}
	// Taking a book away lets go of what it kept.
	l.Unregister(a)
	if got := l.Free("btc"); !got.Equal(d("2")) {
		t.Fatalf("free BTC after the book left %s", got)
	}
}

// Fills count toward the limit at once, not at the next balance read.
func TestBuysCountBeforeBalancesShowThem(t *testing.T) {
	l := NewLedger()
	l.OnBalances(balances("1000", "1"))
	l.Bought("btc", d("0.5"))
	if got := l.RecentlyBought("btc"); !got.Equal(d("0.5")) {
		t.Fatalf("recently bought %s", got)
	}
	l.OnBalances(balances("1000", "1")) // on its way when the fill came: may not have it
	if got := l.RecentlyBought("btc"); !got.Equal(d("0.5")) {
		t.Fatalf("forgotten too soon: %s", got)
	}
	l.bought.list["btc"][0].at = time.Now().Add(-3 * time.Second)
	l.OnBalances(balances("1000", "1.5"))
	if got := l.RecentlyBought("btc"); !got.IsZero() {
		t.Fatalf("still counted: %s", got)
	}
}

func TestTopUpMaxLoss(t *testing.T) {
	p := topUpParams() // 0.01 BTC to quote with
	p.TopUpMaxLoss = d("5")
	in := topUpInput{Params: p, Inventory: decimal.Zero, RefMid: d("50000"), FreeQuote: d("100000"), Position: d("-0.01"), AvgCost: d("49500")}
	// 0.007 at $500 a coin over what it sold for would lose $3.50: fine.
	if plan, _, _ := planTopUp(in); !plan.Qty.Equal(d("0.007")) {
		t.Fatalf("within the limit: %+v", plan)
	}
	// $2 lost today leaves $3: 0.006.
	in.Day = d("-2")
	if plan, _, _ := planTopUp(in); !plan.Qty.Equal(d("0.006")) {
		t.Fatalf("part of it: %+v", plan)
	}
	in.Day = d("-5")
	if plan, _, why := planTopUp(in); plan != nil || !strings.Contains(why, "has lost $5.00") {
		t.Fatalf("spent: %+v %q", plan, why)
	}
	// Too far gone for even $1's worth.
	in.Day, in.AvgCost = d("-4.99"), d("25000")
	if plan, _, why := planTopUp(in); plan != nil || !strings.Contains(why, "would lose more") {
		t.Fatalf("too dear: %+v %q", plan, why)
	}
	// Buying under what it sold for loses nothing.
	in.AvgCost = d("51000")
	if plan, _, _ := planTopUp(in); !plan.Qty.Equal(d("0.007")) {
		t.Fatalf("a gain: %+v", plan)
	}
}

func TestRealizedDayForgetsAfterADay(t *testing.T) {
	now := time.Now()
	r := realizedDay{}
	r.add(now.Add(-25*time.Hour), d("-9"))
	r.add(now.Add(-3*time.Hour), d("-2"))
	r.add(now, d("1"))
	if got := r.total(now); !got.Equal(d("-1")) {
		t.Fatalf("total %s", got)
	}
}

// A one-way market through the real decisions: every step the market trades through one side of the
// ladder, and the top-up runs whenever it's allowed to.
func TestOneWayMarkets(t *testing.T) {
	run := func(stepBps float64) (stock, cash, worst decimal.Decimal, topUps int) {
		p := testParams()
		p.Levels, p.QuoteSize, p.SkewBps, p.SpreadBps = 3, d("0.1"), 5, 10
		p.MinInventory, p.TopUpInventory, p.MaxPosition = d("1"), d("1"), d("1")
		p.TopUp, p.TopUpTriggerPct, p.TopUpTargetPct, p.TopUpMaxLoss = true, 80, 30, d("5")
		reserve := d("500")
		stock, cash = d("2"), d("1000") // 1 always kept
		var pos position
		px := d("100")
		for i := 0; i < 400; i++ {
			px = px.Mul(decimal.NewFromFloat(1 + stepBps/10_000))
			have := stock.Sub(p.MinInventory)
			in := topUpInput{Params: p, Inventory: have, Position: pos.qty, AvgCost: pos.avgCost, Day: pos.day.total(time.Now()), RefMid: px, FreeQuote: cash.Sub(reserve)}
			if plan, _, _ := planTopUp(in); plan != nil {
				pos.apply(Buy, plan.Qty, px)
				stock, cash = stock.Add(plan.Qty), cash.Sub(plan.Qty.Mul(px))
				topUps++
			}
			have = stock.Sub(p.MinInventory)
			l := BuildLadder(LadderInput{Reference: px, Params: p, Exposure: exposureOf(p, pos.qty, have), BudgetQuote: decimal.Max(cash.Sub(reserve), decimal.Zero), BudgetBase: have})
			fills := l.Asks
			if stepBps < 0 {
				fills = l.Bids
			}
			for _, f := range fills {
				pos.apply(f.Side, f.Qty, f.Price)
				if f.Side == Sell {
					stock, cash = stock.Sub(f.Qty), cash.Add(f.Qty.Mul(f.Price))
				} else {
					stock, cash = stock.Add(f.Qty), cash.Sub(f.Qty.Mul(f.Price))
				}
			}
			worst = decimal.Min(worst, pos.day.total(time.Now()))
			if stock.LessThan(p.MinInventory) || cash.LessThan(reserve) {
				t.Fatalf("step %d: stock %s cash %s", i, stock, cash)
			}
		}
		return stock, cash, worst, topUps
	}
	// Up 1% a step, many times over: it goes on refilling until the day's loss is spent, then stops.
	stock, cash, worst, n := run(100)
	t.Logf("rally: stock %s cash %s worst day %s top-ups %d", stock, cash.StringFixed(2), worst.StringFixed(2), n)
	if n == 0 || worst.LessThan(d("-5.01")) || worst.GreaterThan(d("-4.9")) {
		t.Fatalf("rally: %d top-ups, worst day %s", n, worst)
	}
	// Down: the bids stop at the quoting inventory plus the max position change, over what's kept.
	stock, cash, _, n = run(-10)
	t.Logf("crash: stock %s cash %s top-ups %d", stock, cash.StringFixed(2), n)
	if n != 0 || stock.GreaterThan(d("3")) {
		t.Fatalf("crash: %d top-ups, stock %s", n, stock)
	}
}
