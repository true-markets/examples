package quoter

import (
	"fmt"
	"sort"
	"time"

	"github.com/shopspring/decimal"
)

// Manual fills: an order you place by hand on a book the quoter runs trades the same account, so
// the balance moves but the book's position doesn't: the quoter only counts its own orders. Left
// alone, a book that was short stays short after you bought it back, keeps skewing to buy, and
// never sees what the buy cost. Adding the fill to the book counts it like one of the quoter's:
// the position and its cost move, so the open PnL shows what the fill made against the reference,
// and selling it off realizes that.

// ManualLevel is the level a fill added by hand carries in the journal: not part of the ladder.
const ManualLevel = -3

// ManualFill is one fill from the account's fills, as the console lists them.
type ManualFill struct {
	ID        string          `json:"id"` // the account fill's id (match id plus order id)
	OrderID   string          `json:"orderId"`
	Side      Side            `json:"side"`
	Price     decimal.Decimal `json:"price"`
	Qty       decimal.Decimal `json:"qty"`
	FeeBps    *string         `json:"feeBps,omitempty"` // what the exchange charged, if known yet
	Liquidity string          `json:"liquidity,omitempty"`
	Time      time.Time       `json:"time"`
}

// ManualResult is what became of each fill offered (or would, for a dry run).
type ManualResult struct {
	Added   int               `json:"added"`
	DryRun  bool              `json:"dryRun,omitempty"`
	Skipped map[string]string `json:"skipped,omitempty"` // by fill id: why it wasn't added
}

// AddManualFills counts fills of yours from outside the quoter in the book's position, oldest
// first, so the cost and realized PnL come out as if the quoter had traded them. A fill already
// added, or from one of the quoter's own orders, is skipped. The ledger isn't debited: the
// balances already include it, and the next read picks that up. A dry run changes nothing and
// says what would be added and skipped.
func (e *Engine) AddManualFills(fills []ManualFill, dryRun bool) (ManualResult, error) {
	for _, f := range fills {
		if f.ID == "" {
			return ManualResult{}, fmt.Errorf("a fill without its id can't be told from one already added")
		}
		if f.Side != Buy && f.Side != Sell {
			return ManualResult{}, fmt.Errorf("fill %s: side %q isn't BUY or SELL", f.ID, f.Side)
		}
		if !f.Price.IsPositive() || !f.Qty.IsPositive() {
			return ManualResult{}, fmt.Errorf("fill %s: price and quantity must be above zero", f.ID)
		}
	}
	fills = append([]ManualFill(nil), fills...)
	sort.SliceStable(fills, func(i, j int) bool { return fills[i].Time.Before(fills[j].Time) })

	res := ManualResult{Skipped: map[string]string{}, DryRun: dryRun}
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{}
	for _, mf := range fills {
		if seen[mf.ID] {
			continue
		}
		seen[mf.ID] = true
		if e.journal != nil {
			if known, why := e.journal.Known(mf.ID, mf.OrderID); known {
				res.Skipped[mf.ID] = why
				continue
			}
		}
		if dryRun {
			res.Added++
			continue
		}
		f := Fill{OrderID: mf.OrderID, Side: mf.Side, Price: mf.Price, Qty: mf.Qty, Time: mf.Time, Level: ManualLevel}
		if f.Time.IsZero() {
			f.Time = time.Now()
		}
		if mf.FeeBps != nil {
			if bps, err := decimal.NewFromString(*mf.FeeBps); err == nil {
				fee := f.Qty.Mul(f.Price).Mul(bps).Div(tenK)
				f.Fee = &fee
			}
		}
		e.pos.apply(f.Side, f.Qty, f.Price)
		if f.Fee != nil {
			e.pos.fees = e.pos.fees.Add(*f.Fee)
		}
		if e.journal != nil {
			e.journal.AddManual(e.market, f, mf.ID, mf.Liquidity)
		}
		res.Added++
		e.eventLocked("fill", fmt.Sprintf("%s %s %s @ %s (added by hand, from order %s)", f.Side, f.Qty, e.market.BaseSymbol, f.Price, mf.OrderID))
	}
	if res.Added > 0 && !dryRun {
		e.ledger.MarkDirty()
	}
	if len(res.Skipped) == 0 {
		res.Skipped = nil
	}
	return res, nil
}

// AddManualFills counts fills of yours from outside the quoter in one book's position.
func (d *Desk) AddManualFills(symbol string, fills []ManualFill, dryRun bool) (ManualResult, error) {
	e := d.Engine(symbol)
	if e == nil {
		return ManualResult{}, fmt.Errorf("%s isn't added", symbol)
	}
	res, err := e.AddManualFills(fills, dryRun)
	if err == nil && res.Added > 0 && !dryRun {
		e.Nudge()
		d.SaveState(false)
	}
	return res, err
}
