package quoter

import (
	"encoding/json"
	"math"
	"reflect"
	"time"

	"github.com/shopspring/decimal"
)

// Pricing an up/down period: the chance it resolves YES, which is what one YES share is worth.
//
// A period resolves YES when its settlement value, the index's mean over the last W seconds before
// expiry, ends above its strike, the index's mean over the W seconds before open. The pricer takes
// the settlement value as normal around the index's level now, S, with the variance still to come:
//
//   - more than W before expiry, the window is all ahead: σ²(τ − 2W/3), the variance of a mean over
//     W seconds that starts τ − W from now;
//   - inside the window, part of the mean is already printed (A, over what the index has shown since
//     the window began) and only the rest moves: the mean is (elapsed·A + τ·S) / W and the variance
//     (τ/W)²·σ²τ/3;
//   - at or after expiry nothing moves: the price is 1 or 0.
//
// σ is in index points per √second. Over minutes this is the same as the ln(S/K) / (σ√τ) form, and
// it handles the window directly.

// ChainParams are one chain's pricing knobs. Like Params, each can be changed while the quoter runs.
type ChainParams struct {
	WindowSecs      int             `json:"windowSecs" param:"Settlement window|s|The stretch of index the strike and the verdict are each the mean of: the observable's W. 60 on UAT|1|3600"`
	VolFloorPct     float64         `json:"volFloorPct" param:"Volatility floor|%/yr|The least volatility fair value is priced with, however quiet the index has been|0|1000"`
	VolOverridePct  float64         `json:"volOverridePct" param:"Volatility override|%/yr|Price with this volatility instead of the measured one. 0 measures it|0|1000"`
	VolHalfLifeSecs int             `json:"volHalfLifeSecs" param:"Volatility half-life|s|How fast the measured volatility forgets: a move this long ago counts half as much as one now|10|86400"`
	MaxIndexGapBps  float64         `json:"maxIndexGapBps" param:"Index guard|bps|Don't price while the exchange's index and the reference sit further apart than this: one of them is wrong|1|10000"`
	Spread          decimal.Decimal `json:"spread" param:"Spread|price|Distance from fair value to the first bid and the first ask|0.0001|0.5"`
	Step            decimal.Decimal `json:"step" param:"Level step|price|How much further out each next level sits|0.0001|0.5"`
	Levels          int             `json:"levels" param:"Levels||Prices per side in the shadow ladder|1|10"`
	PMin            decimal.Decimal `json:"pMin" param:"Price floor|price|No bid below this and no ask above 1 minus it|0.0001|0.49"`
}

// DefaultChainParams are what a new chain starts with.
func DefaultChainParams() ChainParams {
	return ChainParams{
		WindowSecs: 60, VolFloorPct: 20, VolHalfLifeSecs: 1800, MaxIndexGapBps: 50,
		Spread: decimal.RequireFromString("0.02"), Step: decimal.RequireFromString("0.01"), Levels: 3,
		PMin: decimal.RequireFromString("0.02"),
	}
}

// ChainSchema lists every chain parameter, in declaration order.
func ChainSchema() []ParamSpec { return schemaOf(reflect.TypeFor[ChainParams]()) }

// Validate checks every value against its schema bounds.
func (p ChainParams) Validate() error { return validateFields(reflect.ValueOf(p), ChainSchema()) }

// Merge applies a partial JSON update (only the keys present change) and validates the result.
func (p ChainParams) Merge(patch []byte) (ChainParams, error) {
	if err := checkKeys(patch, ChainSchema()); err != nil {
		return p, err
	}
	next := p
	if err := json.Unmarshal(patch, &next); err != nil {
		return p, err
	}
	if err := next.Validate(); err != nil {
		return p, err
	}
	return next, nil
}

const secondsPerYear = 365 * 24 * 3600

// fairYes is the chance a period resolves YES. s is the index now, k the strike, sigma the index's
// volatility in points per √second, tau the seconds to expiry and w the window. a is the mean of
// what the index has printed so far inside the window, over covered seconds of it.
func fairYes(s, k, sigma, tau, w, a, covered float64) float64 {
	covered = math.Min(math.Max(covered, 0), math.Min(w, math.Max(w-tau, 0)))
	var mean, variance float64
	switch {
	case tau >= w:
		mean, variance = s, sigma*sigma*(tau-2*w/3)
	default:
		// Seconds of the window that are past but weren't seen are taken as S, the best guess.
		mean = (covered*a + (w-covered)*s) / w
		if tau > 0 {
			variance = (tau / w) * (tau / w) * sigma * sigma * tau / 3
		}
	}
	if variance <= 0 {
		// Strictly above is YES; a tie is NO, as the exchange resolves it.
		if mean > k {
			return 1
		}
		return 0
	}
	return 0.5 * math.Erfc(-(mean-k)/math.Sqrt(variance)/math.Sqrt2)
}

// volEstimate is realized volatility: an EWMA of squared log returns per second, sampled at most
// once a second. The EWMA is divided by the sum of its weights, so the first samples count
// equally instead of the very first one standing in for a whole half-life of history.
type volEstimate struct {
	at        time.Time
	last      float64
	varPerSec float64 // the weighted sum; the estimate is varPerSec / weight
	weight    float64
	n         int
}

func (v *volEstimate) add(t time.Time, px, halfLifeSecs float64) {
	if px <= 0 {
		return
	}
	if v.at.IsZero() {
		v.at, v.last = t, px
		return
	}
	dt := t.Sub(v.at).Seconds()
	if dt < 1 {
		return
	}
	r := math.Log(px / v.last)
	lam := math.Exp(-dt * math.Ln2 / halfLifeSecs)
	v.varPerSec = lam*v.varPerSec + (1-lam)*r*r/dt
	v.weight = lam*v.weight + (1 - lam)
	v.n++
	v.at, v.last = t, px
}

// sigma is the volatility to price with, as a fraction per √second: the override if set, else the
// measured one, never under the floor.
func (v *volEstimate) sigma(p ChainParams) float64 {
	if p.VolOverridePct > 0 {
		return p.VolOverridePct / 100 / math.Sqrt(secondsPerYear)
	}
	measured := 0.0
	if v.weight > 0 {
		measured = math.Sqrt(v.varPerSec / v.weight)
	}
	return math.Max(measured, p.VolFloorPct/100/math.Sqrt(secondsPerYear))
}

// outcomeTick is the price increment of every outcome market.
var outcomeTick = decimal.RequireFromString("0.0001")

// shadowLadder is the ladder the chain would quote around fair: level i sits Spread + i·Step from
// it, rounded away from fair onto the tick. A level that would land under PMin or over 1 − PMin
// is left out rather than moved, so no bid ever sits above fair or ask below it.
func shadowLadder(fair float64, p ChainParams) (bids, asks []decimal.Decimal) {
	f := decimal.NewFromFloat(fair)
	lo, hi := p.PMin, decimal.NewFromInt(1).Sub(p.PMin)
	for i := 0; i < p.Levels; i++ {
		off := p.Spread.Add(p.Step.Mul(decimal.NewFromInt(int64(i))))
		if b := f.Sub(off).Div(outcomeTick).Floor().Mul(outcomeTick); b.GreaterThanOrEqual(lo) && b.LessThanOrEqual(hi) {
			bids = append(bids, b)
		}
		if a := f.Add(off).Div(outcomeTick).Ceil().Mul(outcomeTick); a.GreaterThanOrEqual(lo) && a.LessThanOrEqual(hi) {
			asks = append(asks, a)
		}
	}
	return bids, asks
}

// indexBar is one applied bar of the exchange's index.
type indexBar struct {
	start, end time.Time
	twap       float64
}

// windowMean is the duration-weighted mean of the bars over (from, to], and the seconds of that
// span they cover.
func windowMean(bars []indexBar, from, to time.Time) (mean, covered float64) {
	var sum float64
	for _, b := range bars {
		s, e := b.start, b.end
		if s.Before(from) {
			s = from
		}
		if e.After(to) {
			e = to
		}
		if d := e.Sub(s).Seconds(); d > 0 {
			sum += b.twap * d
			covered += d
		}
	}
	if covered == 0 {
		return 0, 0
	}
	return sum / covered, covered
}

// Calibration: fair value is noted at open and each whole minute after, and scored against the
// verdict once the period resolves.

// CalSample is fair value noted AtSecs after a period opened.
type CalSample struct {
	AtSecs int     `json:"atSecs"`
	Fair   float64 `json:"fair"`
}

// CalRecord is one resolved period's line in the calibration log.
type CalRecord struct {
	Chain   string      `json:"chain"`
	Symbol  string      `json:"symbol"`
	Expiry  time.Time   `json:"expiry"`
	Outcome string      `json:"outcome"`
	Samples []CalSample `json:"samples"`
}

// brierSum adds a record's squared errors to a running score.
type brierSum struct {
	sum float64
	n   int
}

func (b *brierSum) add(r CalRecord) {
	y := 0.0
	switch r.Outcome {
	case "YES":
		y = 1
	case "NO":
	default:
		return
	}
	for _, s := range r.Samples {
		b.sum += (s.Fair - y) * (s.Fair - y)
		b.n++
	}
}

func (b brierSum) score() *float64 {
	if b.n == 0 {
		return nil
	}
	v := b.sum / float64(b.n)
	return &v
}
