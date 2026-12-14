package quoter

import (
	"math"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %v, want %v ± %v", what, got, want, tol)
	}
}

func phi(x float64) float64 { return 0.5 * math.Erfc(-x/math.Sqrt2) }

func TestFairYes(t *testing.T) {
	const s, sigma, w = 100_000.0, 5.0, 60.0 // 5 points per √s is about 50%/yr at 100k
	// Four minutes out the window is all ahead: sd = σ√(τ − 2W/3).
	sd := sigma * math.Sqrt(240-40)
	near(t, "at the money", fairYes(s, s, sigma, 240, w, 0, 0), 0.5, 1e-12)
	near(t, "one sd up", fairYes(s, s-sd, sigma, 240, w, 0, 0), phi(1), 1e-12)
	near(t, "deep in the money", fairYes(s, s-10*sd, sigma, 240, w, 0, 0), 1, 1e-9)
	near(t, "deep out of the money", fairYes(s, s+10*sd, sigma, 240, w, 0, 0), 0, 1e-9)
	// Before open the strike is taken as S: a coin flip.
	near(t, "K = S before open", fairYes(s, s, sigma, 300, w, 0, 0), 0.5, 1e-12)
	// Exactly W out: the variance is that of a mean over W, σ²W/3.
	near(t, "τ = W", fairYes(s, s-sigma*math.Sqrt(w/3), sigma, w, w, 0, 0), phi(1), 1e-12)
}

func TestFairYesInsideTheWindow(t *testing.T) {
	const s, sigma, w = 100_000.0, 5.0, 60.0
	// 15 s left, 45 s of the window printed 20 points above the strike, S now 10 below it: the
	// settlement mean is (45·(K+20) + 15·(K−10)) / 60 = K + 12.5, with only the last quarter moving.
	k := 100_010.0
	mean := (45*(k+20) + 15*(k-10)) / 60
	sd := 15.0 / 60 * sigma * math.Sqrt(15.0/3)
	near(t, "partly printed", fairYes(s, k, sigma, 15, w, k+20, 45), phi((mean-k)/sd), 1e-12)
	if p := fairYes(s, k, sigma, 15, w, k+20, 45); p < 0.99 {
		t.Fatalf("a mean already well above the strike should be near certain, got %v", p)
	}
	// Seconds of the window that weren't seen count as S.
	half := (20*(k+20) + 40*s) / 60
	near(t, "partly seen", fairYes(s, k, sigma, 15, w, k+20, 20), phi((half-k)/sd), 1e-12)
	// τ → 0: the price closes on the verdict.
	if p := fairYes(s, k, sigma, 0.001, w, k+5, 59.999); p < 0.999999 {
		t.Fatalf("just before expiry above the strike: %v", p)
	}
	if p := fairYes(s, k, sigma, 0, w, k-5, 60); p != 0 {
		t.Fatalf("expired below the strike: %v", p)
	}
	if p := fairYes(s, k, sigma, 0, w, k, 60); p != 0 {
		t.Fatalf("expired on the strike is NO, as the exchange resolves a tie: %v", p)
	}
}

func TestWindowMean(t *testing.T) {
	t0 := time.Unix(1_000, 0)
	bar := func(from, to int, twap float64) indexBar {
		return indexBar{start: t0.Add(time.Duration(from) * time.Second), end: t0.Add(time.Duration(to) * time.Second), twap: twap}
	}
	bars := []indexBar{bar(0, 1, 10), bar(1, 2, 20), bar(2, 3, 30), bar(3, 4, 40)}
	// Half of the first bar, all of the next two.
	a, cov := windowMean(bars, t0.Add(500*time.Millisecond), t0.Add(3*time.Second))
	near(t, "covered", cov, 2.5, 1e-9)
	near(t, "mean", a, (0.5*10+20+30)/2.5, 1e-9)
	if _, cov := windowMean(bars, t0.Add(10*time.Second), t0.Add(20*time.Second)); cov != 0 {
		t.Fatalf("no bars in the span covered %v", cov)
	}
}

func TestVolEstimate(t *testing.T) {
	p := DefaultChainParams()
	var v volEstimate
	t0 := time.Unix(1_000, 0)
	// A move of 0.1% every second, up and down: σ = 0.001 per √s.
	px := 100.0
	for i := 0; i <= 600; i++ {
		v.add(t0.Add(time.Duration(i)*time.Second), px, 300)
		if i%2 == 0 {
			px *= 1.001
		} else {
			px /= 1.001
		}
	}
	near(t, "σ", v.sigma(p), 0.001, 1e-5)
	// Ticks closer than a second apart are skipped, not counted as quiet seconds.
	n := v.n
	v.add(t0.Add(600*time.Second+300*time.Millisecond), px, 300)
	if v.n != n {
		t.Fatal("a sub-second tick was sampled")
	}
	// Fresh, with a still first second and a minute of 0.1% moves after: the first sample doesn't
	// stand in for half an hour of history, so σ is near the minute's 0.001 straight away.
	var fresh volEstimate
	q := 100.0
	fresh.add(t0, q, 1800)
	fresh.add(t0.Add(time.Second), q, 1800)
	for i := 2; i <= 61; i++ {
		q *= 1.001
		fresh.add(t0.Add(time.Duration(i)*time.Second), q, 1800)
	}
	near(t, "σ after a minute", fresh.sigma(DefaultChainParams()), 0.001*math.Sqrt(60.0/61), 2e-5)
	// The floor holds when the index is quiet; the override wins over both.
	var quiet volEstimate
	near(t, "floor", quiet.sigma(p)*math.Sqrt(secondsPerYear), 0.20, 1e-12)
	p.VolOverridePct = 60
	near(t, "override", v.sigma(p)*math.Sqrt(secondsPerYear), 0.60, 1e-12)
}

func TestShadowLadder(t *testing.T) {
	p := DefaultChainParams() // spread 0.02, step 0.01, 3 levels, floor 0.02
	bids, asks := shadowLadder(0.53337, p)
	want := func(side string, got []decimal.Decimal, prices ...string) {
		t.Helper()
		if len(got) != len(prices) {
			t.Fatalf("%s = %v, want %v", side, got, prices)
		}
		for i, s := range prices {
			if !got[i].Equal(decimal.RequireFromString(s)) {
				t.Fatalf("%s = %v, want %v", side, got, prices)
			}
		}
	}
	// Rounded away from fair onto the 0.0001 tick.
	want("bids", bids, "0.5133", "0.5033", "0.4933")
	want("asks", asks, "0.5534", "0.5634", "0.5734")
	// Near the edge the levels past the floor are left out, not stacked on it.
	bids, asks = shadowLadder(0.05, p)
	want("bids near 0", bids, "0.03", "0.02")
	want("asks near 0", asks, "0.07", "0.08", "0.09")
	bids, asks = shadowLadder(0.995, p)
	want("bids near 1", bids, "0.975", "0.965", "0.955")
	want("asks near 1", asks)
}

func TestChainParamsMerge(t *testing.T) {
	p, err := DefaultChainParams().Merge([]byte(`{"spread": "0.03", "levels": 5}`))
	if err != nil || !p.Spread.Equal(decimal.RequireFromString("0.03")) || p.Levels != 5 || p.WindowSecs != 60 {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []string{`{"levels": 0}`, `{"pMin": "0.5"}`, `{"spreadBps": 3}`, `[]`} {
		if _, err := DefaultChainParams().Merge([]byte(bad)); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
}

func TestBrier(t *testing.T) {
	var b brierSum
	if b.score() != nil {
		t.Fatal("a score with nothing scored")
	}
	b.add(CalRecord{Outcome: "YES", Samples: []CalSample{{Fair: 0.8}, {Fair: 0.6}}})
	b.add(CalRecord{Outcome: "NO", Samples: []CalSample{{Fair: 0.3}}})
	b.add(CalRecord{Outcome: "VOID", Samples: []CalSample{{Fair: 0.9}}}) // no verdict, not scored
	near(t, "brier", *b.score(), (0.04+0.16+0.09)/3, 1e-12)
}

func TestFlagFor(t *testing.T) {
	cases := []struct {
		yes, no  string
		bid, ask Flag
	}{
		{"0", "0", Plain, OpenOnFill},        // flat: buy YES, sell by taking the NO side
		{"10", "0", Plain, Plain},            // long YES: sell what's held
		{"0", "10", CloseOnFill, OpenOnFill}, // long NO: buy back against it
		{"5", "5", CloseOnFill, Plain},       // both held (a race at zero): unwind each
	}
	for _, c := range cases {
		if b, a := flagFor(Buy, d(c.yes), d(c.no)), flagFor(Sell, d(c.yes), d(c.no)); b != c.bid || a != c.ask {
			t.Errorf("yes %s no %s: bid %q ask %q, want %q %q", c.yes, c.no, b, a, c.bid, c.ask)
		}
	}
}

func outcomeInputAt(fair float64, yes, no string) outcomeLadderInput {
	return outcomeLadderInput{
		Fair: fair, TauSecs: 600, Params: DefaultChainParams(), Yes: d(yes), No: d(no),
		BudgetQuote: d("100000"), BudgetYes: d(yes), BudgetNo: d(no),
	}
}

func sum(ts []Target) decimal.Decimal {
	s := decimal.Zero
	for _, t := range ts {
		s = s.Add(t.Qty)
	}
	return s
}

func TestOutcomeLadderFlat(t *testing.T) {
	l, bidNote, askNote := buildOutcomeLadder(outcomeInputAt(0.5, "0", "0"))
	if len(l.Bids) != 3 || len(l.Asks) != 3 || bidNote != "" || askNote != "" {
		t.Fatalf("%+v %q %q", l, bidNote, askNote)
	}
	for i, b := range l.Bids {
		if b.Flag != Plain || b.Level != i || !b.Qty.Equal(d("50")) {
			t.Fatalf("bid %+v", b)
		}
	}
	for _, a := range l.Asks {
		if a.Flag != OpenOnFill {
			t.Fatalf("ask %+v", a)
		}
	}
	if !l.Bids[0].Price.Equal(d("0.48")) || !l.Asks[0].Price.Equal(d("0.52")) || !l.Asks[2].Price.Equal(d("0.54")) {
		t.Fatalf("prices %v %v", l.Bids, l.Asks)
	}
}

func TestOutcomeLadderCapsEachSideAtItsFlag(t *testing.T) {
	// Long 70 YES: asks are plain sells of exactly what's held (50 + 20), and the skew lowers
	// every price.
	l, _, askNote := buildOutcomeLadder(outcomeInputAt(0.5, "70", "0"))
	if len(l.Asks) != 2 || !sum(l.Asks).Equal(d("70")) || l.Asks[0].Flag != Plain || askNote != "up to the YES shares held" {
		t.Fatalf("asks %+v %q", l.Asks, askNote)
	}
	if want := 0.5 - 0.02*70.0/300; !l.Mid.Equal(decimal.NewFromFloat(want).Round(4)) || !l.Asks[0].Price.LessThan(d("0.52")) {
		t.Fatalf("skew: mid %s ask %s", l.Mid, l.Asks[0].Price)
	}
	// Long 30 NO: bids are CLOSE_ON_FILL, 30 in all; asks take more NO.
	l, bidNote, _ := buildOutcomeLadder(outcomeInputAt(0.5, "0", "30"))
	if len(l.Bids) != 1 || !l.Bids[0].Qty.Equal(d("30")) || l.Bids[0].Flag != CloseOnFill || l.Asks[0].Flag != OpenOnFill ||
		bidNote != "up to the NO shares held (CLOSE_ON_FILL)" {
		t.Fatalf("%+v %q", l, bidNote)
	}
}

func TestOutcomeLadderLimits(t *testing.T) {
	// Max position: long 280 of 300, so 20 more may be bought.
	in := outcomeInputAt(0.5, "280", "0")
	in.Params.MaxLoss = decimal.Zero
	l, note, _ := buildOutcomeLadder(in)
	if !sum(l.Bids).Equal(d("20")) || note != "at the max position" {
		t.Fatalf("max position: %v %q", l.Bids, note)
	}
	// The chain cap counts the other periods: 550 long elsewhere leaves 50 of 600 to buy. Selling
	// has 1150 before the cap, so the asks are their three full levels.
	in = outcomeInputAt(0.5, "0", "0")
	in.Params.MaxLoss, in.ChainNet = decimal.Zero, d("550")
	l, note, _ = buildOutcomeLadder(in)
	if !sum(l.Bids).Equal(d("50")) || note != "at the chain cap" || !sum(l.Asks).Equal(d("150")) {
		t.Fatalf("chain cap: %v %q %v", l.Bids, note, l.Asks)
	}
	// Max loss: long 200 at 0.6 loses 120 on NO, leaving 30 to lose: 60 more shares at fair 0.5.
	in = outcomeInputAt(0.5, "200", "0")
	in.Params.MaxPosition = decimal.Zero
	cost := d("0.6")
	in.Cost = &cost
	l, note, _ = buildOutcomeLadder(in)
	if !sum(l.Bids).Equal(d("60")) || note != "at the max loss" {
		t.Fatalf("max loss: %v %q", l.Bids, note)
	}
	// Funds: plain bids and OPEN_ON_FILL asks share the quote, 15 each: 31 bids at 0.48.
	in = outcomeInputAt(0.5, "0", "0")
	in.BudgetQuote = d("30")
	l, note, askNote := buildOutcomeLadder(in)
	if !sum(l.Bids).Equal(d("31")) || note != "out of funds" || askNote != "out of funds" {
		t.Fatalf("funds: %v %v %q %q", l.Bids, l.Asks, note, askNote)
	}
}

func TestLossRoom(t *testing.T) {
	in := outcomeInputAt(0.4, "0", "0")
	// Flat: 150 / 0.4 YES may be bought, 150 / 0.6 sold.
	if r := lossRoom(Buy, d("0"), in); !r.Equal(d("375")) {
		t.Fatalf("flat buy %s", r)
	}
	if r := lossRoom(Sell, d("0"), in); !r.Equal(d("250")) {
		t.Fatalf("flat sell %s", r)
	}
	// Long 100 with no known cost: assumed all lost, so (150 - 100) / 0.4 more.
	if r := lossRoom(Buy, d("100"), in); !r.Equal(d("125")) {
		t.Fatalf("long, cost unknown %s", r)
	}
	// Selling from long 100 first flattens it: 100, then 250 short.
	if r := lossRoom(Sell, d("100"), in); !r.Equal(d("350")) {
		t.Fatalf("long, selling %s", r)
	}
	// A realized loss of 50 leaves 100 to lose.
	in.Realized = d("-50")
	if r := lossRoom(Buy, d("0"), in); !r.Equal(d("250")) {
		t.Fatalf("after a loss %s", r)
	}
}

func TestOutcomeLadderWidensNearExpiry(t *testing.T) {
	in := outcomeInputAt(0.5, "0", "0")
	in.TauSecs = 75 // half of WidenSecs: twice the spread
	l, _, _ := buildOutcomeLadder(in)
	if !l.Bids[0].Price.Equal(d("0.46")) || !l.Asks[0].Price.Equal(d("0.54")) {
		t.Fatalf("%v %v", l.Bids, l.Asks)
	}
}

func TestOutcomeIncrements(t *testing.T) {
	// Whole shares, and the minimum is one share whatever the price.
	if p, q := formatWith(OutcomeIncrements, Buy, d("0.03456"), d("7.9")); !p.Equal(d("0.0345")) || !q.Equal(d("7")) {
		t.Fatalf("%s %s", p, q)
	}
	if _, q := formatWith(OutcomeIncrements, Sell, d("0.02"), d("0.5")); !q.IsZero() {
		t.Fatalf("under a share: %s", q)
	}
	// An OPEN_ON_FILL ask holds 1 - p of the quote: 100 of room at 0.75 fits 400 shares.
	if q := fit(OutcomeIncrements, Sell, OpenOnFill, d("0.75"), d("1000"), decimal.Zero, d("100").Div(feeHeadroom)); !q.Equal(d("400")) {
		t.Fatalf("open fit %s", q)
	}
	// A CLOSE_ON_FILL bid holds one NO share per share.
	if q := fit(OutcomeIncrements, Buy, CloseOnFill, d("0.4"), d("1000"), decimal.Zero, d("30")); !q.Equal(d("30")) {
		t.Fatalf("close fit %s", q)
	}
}
