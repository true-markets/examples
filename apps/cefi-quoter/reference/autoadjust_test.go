package reference

import (
	"math"
	"testing"
	"time"
)

// A perp on the index, 20 bps rich against the token: its multiplier follows the token, slowly,
// and holds while the token is stale or the gap is beyond the max deviation.
func TestAutoAdjust(t *testing.T) {
	c := blend(t, BlendConfig{Sources: []Source{
		{Ref: "kraken:SPYx/USD", Weight: 1},
		{Ref: "hyperliquid:xyz:SP500", Weight: 1, Multiplier: d("0.1"), AutoMultiplier: true},
	}})
	live := ticks(tick("kraken:SPYx/USD", "724.9", "725.1", "4"), tick("hyperliquid:xyz:SP500", "7264", "7266", "10")) // 7265 × 0.1 = 726.5: +20.7 bps
	v := Evaluate(c, live, now, 3*time.Second)
	if p := source(v, "hyperliquid:xyz:SP500"); p.Action != nil || !p.AutoMultiplier {
		t.Fatalf("an auto-adjusting source isn't flagged for drift: %+v", p)
	}
	if k := source(v, "kraken:SPYx/USD"); k.Action != nil {
		t.Fatalf("nor is one measured only against it: %+v", k.Action)
	}

	// An hour takes up about 63% of the gap; several hours, nearly all of it.
	next, moved := AutoAdjust(c, v, AutoAdjustTau)
	gapAfter := func(m float64) float64 { return (7265*m/725 - 1) * 10_000 }
	g := gapAfter(next.Sources[1].Multiplier.InexactFloat64())
	if !moved || math.Abs(g-20.69*math.Exp(-1)) > 0.1 || !next.Sources[0].Multiplier.Equal(d("1")) {
		t.Fatalf("after an hour: moved %v, gap %.2f bps, %+v", moved, g, next.Sources)
	}
	if c.Sources[1].Multiplier.Equal(next.Sources[1].Multiplier) {
		t.Fatal("the config passed in was changed in place")
	}
	cur := next
	for range 20 {
		cur, _ = AutoAdjust(cur, Evaluate(cur, live, now, 3*time.Second), 15*time.Minute)
	}
	if g := gapAfter(cur.Sources[1].Multiplier.InexactFloat64()); math.Abs(g) > 0.2 {
		t.Fatalf("after five hours the gap is still %.2f bps", g)
	}

	// The token goes stale: nothing to learn from, so it holds.
	quiet := ticks(live["hyperliquid:xyz:SP500"], func() Tick { k := live["kraken:SPYx/USD"]; k.Time = now.Add(-2 * time.Minute); return k }())
	if _, moved := AutoAdjust(c, Evaluate(c, quiet, now, 3*time.Second), time.Hour); moved {
		t.Fatal("moved with the token stale")
	}

	// 3% off: a bad price or a corporate action, not chased.
	far := ticks(live["kraken:SPYx/USD"], tick("hyperliquid:xyz:SP500", "7479", "7481", "10"))
	if _, moved := AutoAdjust(c, Evaluate(c, far, now, 3*time.Second), time.Hour); moved {
		t.Fatal("chased a source beyond the max deviation")
	}
}
