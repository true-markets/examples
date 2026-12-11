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
