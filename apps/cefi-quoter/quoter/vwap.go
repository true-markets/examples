package quoter

import (
	"time"

	"github.com/shopspring/decimal"
)

// Buy and sell VWAPs: what a book paid on average and what it got, after fees, DeFi top-ups and
// arb legs included. They break the book's PnL down another way. With everything bought and sold
// since the position was flat:
//
//	PnL after fees = matched qty × (sell VWAP − buy VWAP) + the open rest marked against its side's VWAP
//
// They're for reading, not for quoting: nothing here moves a price.

// vwapWindow is how far back the recent VWAPs go.
const vwapWindow = 24 * time.Hour

// sideTotals adds up what was bought and what was sold.
type sideTotals struct {
	Bought      decimal.Decimal `json:"bought"`      // in base
	BoughtQuote decimal.Decimal `json:"boughtQuote"` // what it cost, before fees
	BuyFees     decimal.Decimal `json:"buyFees"`
	Sold        decimal.Decimal `json:"sold"`
	SoldQuote   decimal.Decimal `json:"soldQuote"`
	SellFees    decimal.Decimal `json:"sellFees"`
	// Since is when the count starts, if that's later than the position's own start: what was held
	// then counts at its average cost, and what had been made by then isn't in it (see restoredSides).
	Since time.Time `json:"since,omitzero"`
}

func (s *sideTotals) add(side Side, qty, quote decimal.Decimal) {
	if side == Sell {
		s.Sold, s.SoldQuote = s.Sold.Add(qty), s.SoldQuote.Add(quote)
	} else {
		s.Bought, s.BoughtQuote = s.Bought.Add(qty), s.BoughtQuote.Add(quote)
	}
}

func (s *sideTotals) addFee(side Side, fee decimal.Decimal) {
	if side == Sell {
		s.SellFees = s.SellFees.Add(fee)
	} else {
		s.BuyFees = s.BuyFees.Add(fee)
	}
}

// addHeld counts a position as if it had just been opened at avgCost.
func (s *sideTotals) addHeld(qty, avgCost decimal.Decimal) {
	side := Buy
	if qty.IsNegative() {
		side = Sell
	}
	s.add(side, qty.Abs(), qty.Abs().Mul(avgCost))
}

// dropHeld takes a position back out at its cost, leaving what was bought and sold back.
func (s *sideTotals) dropHeld(qty, avgCost decimal.Decimal) {
	side := Buy
	if qty.IsNegative() {
		side = Sell
	}
	s.add(side, qty.Abs().Neg(), qty.Abs().Mul(avgCost).Neg())
}

// Vwap is the average price on each side since a point in time; a side with nothing on it is nil.
type Vwap struct {
	Buy   *VwapSide `json:"buy"`
	Sell  *VwapSide `json:"sell"`
	Since time.Time `json:"since"`
}

// VwapSide is one side's quantity and its average price after the fees known so far: a buy's fee
// raises it, a sale's lowers it.
type VwapSide struct {
	Qty   decimal.Decimal `json:"qty"`
	Price decimal.Decimal `json:"price"`
}

func (s sideTotals) vwap(since time.Time) *Vwap {
	v := &Vwap{Since: since}
	if s.Bought.IsPositive() {
		v.Buy = &VwapSide{Qty: s.Bought, Price: s.BoughtQuote.Add(s.BuyFees).Div(s.Bought)}
	}
	if s.Sold.IsPositive() {
		v.Sell = &VwapSide{Qty: s.Sold, Price: s.SoldQuote.Sub(s.SellFees).Div(s.Sold)}
	}
	return v
}

// SideTotals adds up symbol's fills from since on. The second result is where the count really
// starts: later than since when the journal has dropped older trades.
func (j *Journal) SideTotals(symbol string, since time.Time) (sideTotals, time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var s sideTotals
	if len(j.trades) >= journalSize && j.trades[0].Time.After(since) {
		since = j.trades[0].Time
	}
	for _, t := range j.trades {
		if t.Symbol != symbol || t.Time.Before(since) {
			continue
		}
		s.add(t.Side, t.Qty, t.Notional)
		if t.Fee != nil {
			s.addFee(t.Side, *t.Fee)
		}
	}
	return s, since
}

// restoredSides is the buy and sell totals for a position from the state file. A file from before
// they were saved has them rebuilt from the journal, if the journal still holds every fill the
// position counted. Otherwise the count starts where that file left off, with what was held then
// at its average cost.
func (e *Engine) restoredSides(p PositionState, since, savedAt time.Time) *sideTotals {
	if p.Sides != nil {
		s := *p.Sides
		return &s
	}
	var s sideTotals
	if e.journal != nil {
		s, _ = e.journal.SideTotals(e.market.Symbol, since)
	}
	if !s.Bought.Add(s.Sold).Equal(p.VolumeBase) || !s.Bought.Sub(s.Sold).Equal(p.Qty) {
		s = sideTotals{Since: savedAt}
		s.addHeld(p.Qty, p.AvgCost)
	}
	return &s
}

// vwapsLocked is the book's VWAPs since its PnL last started from zero, or since they could first
// be counted, and over the last day.
func (e *Engine) vwapsLocked(now time.Time) (all, recent *Vwap) {
	if e.pos.sides != nil {
		since := e.since
		if s := e.pos.sides.Since; s.After(since) {
			since = s
		}
		all = e.pos.sides.vwap(since)
	}
	if e.journal != nil {
		from := now.Add(-vwapWindow)
		if e.since.After(from) {
			from = e.since
		}
		s, from := e.journal.SideTotals(e.market.Symbol, from)
		recent = s.vwap(from)
	}
	return all, recent
}
