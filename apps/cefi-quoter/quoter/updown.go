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
	Levels          int             `json:"levels" param:"Levels||Orders per side|1|10"`
	PMin            decimal.Decimal `json:"pMin" param:"Price floor|price|No bid below this and no ask above 1 minus it|0.0001|0.49"`

	// Quoting. Position is YES - NO shares in one period.
	Size             decimal.Decimal `json:"size" param:"Quote size|shares|Shares at each level|1|"`
	MaxPosition      decimal.Decimal `json:"maxPosition" param:"Max position|shares|Most YES (or NO) shares one period may hold. A side stops quoting at the limit. 0 turns the limit and skew off|0|"`
	Skew             decimal.Decimal `json:"skew" param:"Inventory skew|price|How far fair value is moved toward getting flat at the max position (scaled in between)|0|0.5"`
	MaxLoss          decimal.Decimal `json:"maxLoss" param:"Max loss|quote|Most one period may lose if it settles against the position, counting what it has already made or lost. 0 turns it off|0|"`
	ChainMaxPosition decimal.Decimal `json:"chainMaxPosition" param:"Chain cap|shares|Most the chain's live periods may hold together, net: they all bet on the same move. 0 turns it off|0|"`
	PullBufferSecs   int             `json:"pullBufferSecs" param:"Pull buffer|s|Quotes come down this long before the settlement window starts, and stay down to expiry|0|3600"`
	WidenSecs        int             `json:"widenSecs" param:"Widen below|s|With less than this to expiry the spread widens in proportion: at half of it, twice as wide. 0 never widens|0|86400"`
	RequoteTicks     int             `json:"requoteTicks" param:"Requote after|ticks|Leave an order alone until its price is this many 0.0001 ticks off. Lower tracks fair value closer, higher sends fewer modifies|0|1000"`
}

// DefaultChainParams are what a new chain starts with.
func DefaultChainParams() ChainParams {
	return ChainParams{
		WindowSecs: 60, VolFloorPct: 20, VolHalfLifeSecs: 1800, MaxIndexGapBps: 50,
		Spread: decimal.RequireFromString("0.02"), Step: decimal.RequireFromString("0.01"), Levels: 3,
		PMin: decimal.RequireFromString("0.02"),
		Size: decimal.NewFromInt(50), MaxPosition: decimal.NewFromInt(300), Skew: decimal.RequireFromString("0.02"),
		MaxLoss: decimal.NewFromInt(150), ChainMaxPosition: decimal.NewFromInt(600), PullBufferSecs: 10, WidenSecs: 150, RequoteTicks: 10,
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

// outcomeLadderInput is everything one period's ladder depends on.
type outcomeLadderInput struct {
	Fair    float64
	TauSecs float64
	Params  ChainParams
	Yes, No decimal.Decimal // shares owned
	// Cost is the average price of the net position, nil when it isn't known (the loss limit
	// then assumes the worst). Realized is what the period has made or lost so far.
	Cost     *decimal.Decimal
	Realized decimal.Decimal
	ChainNet decimal.Decimal // the chain's other live periods' net position
	// What this period's orders may hold on each asset: what they hold now plus what's free.
	BudgetQuote, BudgetYes, BudgetNo decimal.Decimal
}

// flagFor is the flag each side's orders carry for the shares owned.
//
//   - Asks sell YES held, plainly. With no YES held they are OPEN_ON_FILL: they take the NO side.
//     The exchange refuses OPEN_ON_FILL while any YES is held.
//   - Bids buy back against NO held with CLOSE_ON_FILL, which merges each pair into 1 of the
//     quote. With no NO held they are plain buys. A plain buy while NO is held would leave both
//     sides held, tying up a pair's collateral until settlement, so it's never sent.
//
// Each side is capped at what it can do with its flag (the YES or NO held), so the position never
// crosses zero in one cycle; once it reaches zero, the next cycle's flag carries it on.
func flagFor(side Side, yes, no decimal.Decimal) Flag {
	switch {
	case side == Sell && !yes.IsPositive():
		return OpenOnFill
	case side == Buy && no.IsPositive():
		return CloseOnFill
	}
	return Plain
}

// buildOutcomeLadder turns a period's fair value into a ladder of flagged orders. It also says
// why a side quotes less than its levels, if it does.
//
//  1. Skew: holding YES moves the center down (and NO up), by Skew at MaxPosition.
//  2. Spread: Spread, widened by WidenSecs / τ once τ is below WidenSecs, then Step per level.
//  3. Room: each side may add to the position until MaxPosition, ChainMaxPosition or MaxLoss
//     stops it, and no further than its flag allows (see flagFor).
//  4. Funds: plain bids and OPEN_ON_FILL asks both hold the quote, so with both quoting each gets
//     half; plain asks hold YES and CLOSE_ON_FILL bids NO.
func buildOutcomeLadder(in outcomeLadderInput) (Ladder, string, string) {
	p := in.Params
	net := in.Yes.Sub(in.No)
	center := in.Fair
	if p.MaxPosition.IsPositive() {
		ratio := math.Max(-1, math.Min(1, net.Div(p.MaxPosition).InexactFloat64()))
		center -= p.Skew.InexactFloat64() * ratio
	}
	widen := 1.0
	if p.WidenSecs > 0 && in.TauSecs > 0 && in.TauSecs < float64(p.WidenSecs) {
		widen = float64(p.WidenSecs) / in.TauSecs
	}
	priced := p
	priced.Spread = p.Spread.Mul(decimal.NewFromFloat(widen)).Round(4)
	bidPx, askPx := shadowLadder(center, priced)
	out := Ladder{Mid: decimal.NewFromFloat(center).Round(4)}

	bidFlag, askFlag := flagFor(Buy, in.Yes, in.No), flagFor(Sell, in.Yes, in.No)
	bidRoom, bidWhy := sideRoom(Buy, net, in)
	askRoom, askWhy := sideRoom(Sell, net, in)
	if bidFlag == CloseOnFill && in.No.LessThan(bidRoom) {
		bidRoom, bidWhy = in.No, "up to the NO shares held (CLOSE_ON_FILL)"
	}
	if askFlag == Plain && in.Yes.LessThan(askRoom) {
		askRoom, askWhy = in.Yes, "up to the YES shares held"
	}

	bidFunds, askFunds := in.BudgetQuote, in.BudgetQuote
	if bidFlag == CloseOnFill {
		bidFunds = in.BudgetNo
	}
	if askFlag == Plain {
		askFunds = in.BudgetYes
	}
	if bidFlag == Plain && askFlag == OpenOnFill {
		half := in.BudgetQuote.Div(decimal.NewFromInt(2))
		bidFunds, askFunds = half, half
	}

	var bidNote, askNote string
	out.Bids, bidNote = outcomeSide(Buy, bidFlag, bidPx, p.Size, bidRoom, bidWhy, bidFunds)
	out.Asks, askNote = outcomeSide(Sell, askFlag, askPx, p.Size, askRoom, askWhy, askFunds)
	return out, bidNote, askNote
}

// outcomeSide sizes one side's levels, innermost first, until the room or the funds run out.
func outcomeSide(side Side, flag Flag, prices []decimal.Decimal, size, room decimal.Decimal, why string, funds decimal.Decimal) ([]Target, string) {
	var out []Target
	note := ""
	for i, px := range prices {
		per := holdPerShare(side, flag, px)
		qty := decimal.Min(size, room)
		if q := funds.Div(per).Floor(); q.LessThan(qty) {
			qty, why = q, "out of funds"
		}
		qty = qty.Floor() // whole shares
		if qty.LessThan(one) {
			note = why
			break
		}
		if qty.LessThan(size) {
			note = why
		}
		out = append(out, Target{Side: side, Level: i, Price: px, Qty: qty, Flag: flag})
		room = room.Sub(qty)
		funds = funds.Sub(per.Mul(qty))
	}
	if len(prices) == 0 {
		note = "no price inside the price floor"
	}
	return out, note
}

// sideRoom is how many more shares one side may trade before a position limit stops it, and the
// limit that binds. A buy moves the position up, a sell down.
func sideRoom(side Side, net decimal.Decimal, in outcomeLadderInput) (decimal.Decimal, string) {
	p := in.Params
	dir := one
	if side == Sell {
		dir = one.Neg()
	}
	room, why := decimal.NewFromInt(1_000_000_000), ""
	limit := func(r decimal.Decimal, w string) {
		if r = decimal.Max(r, decimal.Zero); r.LessThan(room) {
			room, why = r, w
		}
	}
	// Each limit L bounds the signed position: -L <= x <= L, so the room toward dir is L - dir*x.
	if p.MaxPosition.IsPositive() {
		limit(p.MaxPosition.Sub(net.Mul(dir)), "at the max position")
	}
	if p.ChainMaxPosition.IsPositive() {
		limit(p.ChainMaxPosition.Sub(in.ChainNet.Add(net).Mul(dir)), "at the chain cap")
	}
	if p.MaxLoss.IsPositive() {
		limit(lossRoom(side, net, in), "at the max loss")
	}
	return room, why
}

// lossRoom is how many shares one side may still trade before the period's loss, if it settles
// against the position, would pass MaxLoss.
//
// Holding L shares long at an average cost c loses L·c if it settles NO; short S at c loses
// S·(1 - c) if it settles YES. What's already realized counts against the limit. A new share is
// counted at fair value, which every bid is under and every ask over, so it's an upper bound.
// Trading toward flat only lowers the loss: that much is free, then new shares start from flat.
func lossRoom(side Side, net decimal.Decimal, in outcomeLadderInput) decimal.Decimal {
	fair := decimal.NewFromFloat(in.Fair)
	left := in.Params.MaxLoss.Add(in.Realized) // what may still be lost
	per := fair                                // a YES share bought loses its price on NO
	if side == Sell {
		per = one.Sub(fair) // a YES share sold short loses 1 - its price on YES
	}
	if !per.IsPositive() {
		return decimal.Zero
	}
	growing := (side == Buy && !net.IsNegative()) || (side == Sell && !net.IsPositive())
	if !growing {
		return net.Abs().Add(decimal.Max(left, decimal.Zero).Div(per))
	}
	// The open position's worst case, at its cost if known, else the worst cost there could be.
	held := net.Abs()
	worst := held // long at 1, or short at 0: every share lost
	if in.Cost != nil {
		if net.IsPositive() {
			worst = held.Mul(*in.Cost)
		} else {
			worst = held.Mul(one.Sub(*in.Cost))
		}
	}
	return left.Sub(worst).Div(per)
}
