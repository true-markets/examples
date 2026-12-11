package reference

import (
	"math"
	"time"

	"github.com/shopspring/decimal"
)

// Auto-adjusting multipliers: a source that prices something related but not the same (a perp on
// the index an ETF holds) needs a ratio that moves, with dividends, fees and the perp's funding
// premium. Marked to auto-adjust, its multiplier follows the other sources slowly: each tick moves
// it a little of the way toward lining up with them, so a lasting change is taken up within a few
// hours and a brief one barely shows.
//
// It only learns from sources that aren't auto-adjusting themselves, and only while at least one
// of those is in the price (fresh, and in line). When they go stale (a thin token at the
// weekend), the multiplier holds where it was and the source carries the price on its own. A
// source further off than the max deviation is left out and not chased: that's a bad price or a
// corporate action, and needs a person.

// AutoAdjustTau is the time constant: after this long, a lasting gap is about 63% taken up.
const AutoAdjustTau = time.Hour

// AutoAdjust moves each auto-adjusting source's multiplier toward the others, for dt of time
// since the last call. It returns the config, changed or not, and whether anything moved.
func AutoAdjust(c BlendConfig, v BlendView, dt time.Duration) (BlendConfig, bool) {
	if dt <= 0 || len(v.Sources) != len(c.Sources) {
		return c, false
	}
	var others []float64
	for i, s := range c.Sources {
		sv := v.Sources[i]
		if !s.AutoMultiplier && sv.State == "in" && sv.Adjusted != nil {
			others = append(others, sv.Adjusted.InexactFloat64())
		}
	}
	if len(others) == 0 {
		return c, false
	}
	yard := median(others)
	k := 1 - math.Exp(-dt.Seconds()/AutoAdjustTau.Seconds()) // the share of the gap taken up
	changed := false
	var out []Source
	for i, s := range c.Sources {
		sv := v.Sources[i]
		if s.AutoMultiplier && (sv.State == "in" || sv.State == "watch") && sv.Adjusted != nil && yard > 0 {
			ratio := sv.Adjusted.InexactFloat64() / yard
			if ratio > 0 && math.Abs(ratio-1)*10_000 <= c.MaxDeviationBps {
				if out == nil {
					out = append([]Source(nil), c.Sources...)
				}
				m := s.Multiplier.InexactFloat64() * math.Pow(ratio, -k)
				next := decimal.NewFromFloat(m).Round(10)
				if !next.Equal(s.Multiplier) {
					out[i].Multiplier = next
					changed = true
				}
			}
		}
	}
	if !changed {
		return c, false
	}
	c.Sources = out
	return c, true
}
