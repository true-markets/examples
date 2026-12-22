package quoter

import (
	"math"

	"github.com/shopspring/decimal"
)

// Target is one order the strategy wants resting: a side, a level (0 is the innermost), a price
// and a size. Size is what should rest, not counting anything already filled.
type Target struct {
	Side  Side            `json:"side"`
	Level int             `json:"level"`
	Price decimal.Decimal `json:"price"`
	Qty   decimal.Decimal `json:"qty"`
	// Setter: at this price the order would set the best bid or ask (strictly better than every
	// other order on its side), so a fill is charged the setter fee. Only the first level is checked.
	Setter bool `json:"setter,omitempty"`
	// Capped: the position limit cut this level's size. An order over it shrinks at once, however
	// little; other size changes wait until they're worth a request (see resizeTolerance).
	Capped bool `json:"capped,omitempty"`
}

// OtherBest is the best price other people show on one side of the exchange's book, our own
// orders left out. Known is false when it can't be told (our own order is the best price and the
// full book isn't in). Price is nil when the side has no other orders.
type OtherBest struct {
	Price *decimal.Decimal
	Known bool
}

// LadderInput is everything the ladder depends on for one cycle.
type LadderInput struct {
	Reference   decimal.Decimal // fair value, from the reference feed
	Params      Params
	Position    decimal.Decimal // base bought minus base sold since start
	BudgetQuote decimal.Decimal // quote the bids may hold in total
	BudgetBase  decimal.Decimal // base the asks may hold in total
	Fees        FeeRates        // what a fill pays: see fees.go
	OtherBid    OtherBest       // the best bid and ask without ours, for the setter check
	OtherAsk    OtherBest
	// AskFloor is the least the first ask may be priced at, zero for none: what it costs to replace
	// what the ask sells (see topup.go). The levels behind it keep their distance from it.
	AskFloor decimal.Decimal
	// ThinAsks caps each ask at half the budget, to make the last of the inventory go further.
	ThinAsks bool
}

// Ladder is the target book for one cycle.
type Ladder struct {
	Mid     decimal.Decimal // the reference after inventory skew
	SkewBps float64
	Bids    []Target
	Asks    []Target
}

var (
	tenK = decimal.NewFromInt(10_000)
	two  = decimal.NewFromInt(2)
)

// BuildLadder turns the reference price into a ladder of bids and asks.
//
//  1. Skew: when we hold inventory, shift the mid toward getting flat. Long means a lower mid,
//     so our asks get hit more readily and our bids less. Scaled by position / maxPosition (the max position change).
//  2. Levels: level i sits spreadBps × levelSpreadMult^i plus the maker fee from the mid, sized
//     quoteSize × levelSizeMult^i. Spread is the edge after the fee.
//  3. Setter: when a setter fill pays less than a maker fill (a setter rebate), the first level
//     may move in by up to the difference to set the best price. See setterPrice.
//  4. Replacement cost: with the DeFi top-up on and inventory down, the asks move out to where a
//     sale pays for the refill (AskFloor), and shrink as it runs low (ThinAsks).
//  5. Caps, inside out, so the inner levels get funded first: stop a side when its position
//     limit or its budget runs out.
func BuildLadder(in LadderInput) Ladder {
	p := in.Params
	out := Ladder{Mid: in.Reference}
	if !in.Reference.IsPositive() {
		return out
	}
	if p.MaxPosition.IsPositive() && p.SkewBps > 0 {
		ratio := in.Position.Div(p.MaxPosition).InexactFloat64()
		ratio = math.Max(-1, math.Min(1, ratio))
		out.SkewBps = p.SkewBps * ratio
		out.Mid = in.Reference.Mul(one.Sub(decimal.NewFromFloat(out.SkewBps).Div(tenK)))
	}

	// How much more each side may add to the position before hitting the limit. A buy grows a
	// long; a sell grows a short.
	var buyRoom, sellRoom *decimal.Decimal
	if p.MaxPosition.IsPositive() {
		b := decimal.Max(p.MaxPosition.Sub(in.Position), decimal.Zero)
		s := decimal.Max(p.MaxPosition.Add(in.Position), decimal.Zero)
		buyRoom, sellRoom = &b, &s
	}

	out.Bids = buildSide(Buy, out.Mid, p, in.Fees, in.OtherBid, buyRoom, in.BudgetQuote)
	askMid := out.Mid
	if in.AskFloor.IsPositive() {
		// The mid the first ask would need to land on the floor, so every level and the setter
		// check move with it.
		askMid = decimal.Max(askMid, in.AskFloor.Div(priceAt(Sell, one, p.SpreadBps+in.Fees.MakerBps)))
	}
	if in.ThinAsks {
		p.QuoteSize = decimal.Min(p.QuoteSize, decimal.Max(in.BudgetBase.Div(two), MinSize(askMid)))
		p.LevelSizeMult = min(p.LevelSizeMult, 1)
	}
	out.Asks = buildSide(Sell, askMid, p, in.Fees, in.OtherAsk, sellRoom, in.BudgetBase)
	return out
}

func buildSide(side Side, mid decimal.Decimal, p Params, fees FeeRates, other OtherBest, room *decimal.Decimal, budget decimal.Decimal) []Target {
	var out []Target
	usedSize := decimal.Zero  // toward the position limit
	usedFunds := decimal.Zero // toward the budget, in the budget's asset
	spread := p.SpreadBps
	size := p.QuoteSize
	format := FormatBid
	if side == Sell {
		format = FormatAsk
	}
	for level := 0; level < p.Levels; level++ {
		raw := priceAt(side, mid, spread+fees.MakerBps)
		setter := false
		if level == 0 {
			raw, setter = setterPrice(side, mid, raw, spread, fees, other)
		}
		price, qty := format(raw, size)

		capped := false
		if room != nil {
			left := room.Sub(usedSize)
			if qty.GreaterThan(left) {
				_, qty = format(raw, left)
				capped = true
			}
		}
		// A bid ties up quote (price × qty); an ask ties up base (qty).
		cost := qty
		if side == Buy {
			cost = qty.Mul(price)
		}
		if usedFunds.Add(cost).GreaterThan(budget) {
			left := budget.Sub(usedFunds)
			if side == Buy && price.IsPositive() {
				left = left.Div(price)
			}
			_, qty = format(raw, decimal.Max(left, decimal.Zero))
			cost = qty
			if side == Buy {
				cost = qty.Mul(price)
			}
		}
		if !qty.IsPositive() {
			break
		}
		out = append(out, Target{Side: side, Level: level, Price: price, Qty: qty, Setter: setter, Capped: capped})
		usedSize = usedSize.Add(qty)
		usedFunds = usedFunds.Add(cost)
		spread *= p.LevelSpreadMult
		size = size.Mul(decimal.NewFromFloat(p.LevelSizeMult))
	}
	return out
}

// priceAt is the price offsetBps from the mid on one side: below it for a bid, above for an ask.
// A fee rebate bigger than the spread doesn't take a quote past the mid.
func priceAt(side Side, mid decimal.Decimal, offsetBps float64) decimal.Decimal {
	offset := decimal.NewFromFloat(math.Max(offsetBps, 0)).Div(tenK)
	if side == Sell {
		return mid.Mul(one.Add(offset))
	}
	return mid.Mul(one.Sub(offset))
}

// setterPrice decides the first level's price given the setter fee, and whether it would set the
// best price there. normal is where it sits by the maker fee.
//
// A setter fill pays the setter fee instead of the maker fee, so when that's less (a rebate), the
// level can sit closer to the mid by the difference and still make Spread after fees. It moves in
// only as far as it needs to: one tick better than everyone else's best, and never past the
// tighter price. If the normal price already sets the best, it stays there and the rebate is
// extra edge. When setting costs more than the maker fee, a level that would set sits at Spread
// plus the setter fee instead, so it still makes Spread after whichever fee it pays.
func setterPrice(side Side, mid, normal decimal.Decimal, spread float64, fees FeeRates, other OtherBest) (decimal.Decimal, bool) {
	if !other.Known {
		return normal, false
	}
	better := func(a, b decimal.Decimal) bool { // a is a better price than b on this side
		if side == Sell {
			return a.LessThan(b)
		}
		return a.GreaterThan(b)
	}
	format := FormatBid
	if side == Sell {
		format = FormatAsk
	}
	normalPx, _ := format(normal, one)
	if other.Price == nil || better(normalPx, *other.Price) {
		// It sets the best price, so it fills at the setter rate: when that's dearer than the
		// maker rate, sit far enough out to keep Spread after it.
		if fees.SetterBps > fees.MakerBps {
			wide, _ := format(priceAt(side, mid, spread+fees.SetterBps), one)
			return wide, other.Price == nil || better(wide, *other.Price)
		}
		return normal, true
	}
	if fees.SetterBps >= fees.MakerBps {
		return normal, false // no rebate to pay for moving in
	}
	tight, _ := format(priceAt(side, mid, spread+fees.SetterBps), one)
	tick := IncrementsFor(*other.Price).Tick
	step := other.Price.Add(tick)
	if side == Sell {
		step = other.Price.Sub(tick)
	}
	if !step.IsPositive() || better(step, tight) {
		return normal, false // setting the best would cost more than the rebate makes up
	}
	return step, true
}
