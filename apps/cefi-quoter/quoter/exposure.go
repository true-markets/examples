package quoter

import (
	"slices"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

// Exposure is how far a book is from the inventory it should have, and how much further it may go.
//
// With a quoting inventory set (topUpInventory), the book is measured by what it has: the base asset
// on CeFi, less what it always keeps (minInventory). Under the quoting inventory it leans toward
// buying, over it toward selling, and the bids stop at the max position change over it. Nothing stops
// the asks but running out: stock is there to be sold, and what refills it has limits of its own.
//
// Without one there's no telling what it should have, so it's measured from where it started: what
// it has bought minus sold, limited each way by the max position change.
type Exposure struct {
	Target bool            // measured from the quoting inventory, not from the start
	Off    decimal.Decimal // base over (+) or under (-) it
	Ratio  float64         // Off as a share of the most it may be, -1 to 1: what the skew follows
	// How much more each side may trade; nil is no limit.
	BuyRoom, SellRoom *decimal.Decimal
}

// exposureOf measures a book. p is in base units; stock is what it has to quote with.
func exposureOf(p Params, position, stock decimal.Decimal) Exposure {
	limit := p.MaxPosition
	clamp := func(d, of decimal.Decimal) float64 {
		if !of.IsPositive() {
			return 0
		}
		return max(-1, min(1, d.Div(of).InexactFloat64()))
	}
	room := func(d decimal.Decimal) *decimal.Decimal {
		if !limit.IsPositive() {
			return nil
		}
		d = decimal.Max(d, decimal.Zero)
		return &d
	}
	if !p.TopUpInventory.IsPositive() {
		return Exposure{Off: position, Ratio: clamp(position, limit), BuyRoom: room(limit.Sub(position)), SellRoom: room(limit.Add(position))}
	}
	x := Exposure{Target: true, Off: stock.Sub(p.TopUpInventory), BuyRoom: room(p.TopUpInventory.Add(limit).Sub(stock))}
	if x.Off.IsNegative() {
		x.Ratio = clamp(x.Off, p.TopUpInventory) // -1 with nothing left
	} else {
		x.Ratio = clamp(x.Off, limit)
	}
	return x
}

// workingStockLocked is what the book has to quote with: the base asset on CeFi over what it always keeps.
// p is in base units.
func (e *Engine) workingStockLocked(p Params) decimal.Decimal {
	return decimal.Max(e.ledger.Inventory(e.market.BaseAssetID).Sub(p.MinInventory), decimal.Zero)
}

// exposureLocked measures the book now. Unlike the stock the asks can sell, it counts what's bought
// but not in a balance read yet, and what a top-up has on its way: in a falling market the bids fill
// faster than balances are read, and they must stop at the limit all the same.
func (e *Engine) exposureLocked(p Params) Exposure {
	coming := e.ledger.RecentlyBought(e.market.BaseAssetID).Add(e.topUp.stranded)
	if cur := e.topUp.current; cur != nil && (cur.Stage == StageBuying || cur.Stage == StageAllocating) && cur.Kind != ArbDefiSellKind {
		coming = coming.Add(cur.Qty)
	}
	stock := decimal.Max(e.ledger.Inventory(e.market.BaseAssetID).Add(coming).Sub(p.MinInventory), decimal.Zero)
	return exposureOf(p, e.pos.qty, stock)
}

// realizedDay is a book's realized PnL after fees by the hour, for the last day's total: what the
// top-up loss limit goes by. Keyed by Unix hour.
type realizedDay map[int64]decimal.Decimal

const dayHours = 24

func hourOf(t time.Time) int64 { return t.Unix() / 3600 }

func (r realizedDay) add(now time.Time, pnl decimal.Decimal) {
	h := hourOf(now)
	r[h] = r[h].Add(pnl)
	for k := range r {
		if k <= h-dayHours {
			delete(r, k)
		}
	}
}

func (r realizedDay) total(now time.Time) decimal.Decimal {
	sum := decimal.Zero
	for k, v := range r {
		if k > hourOf(now)-dayHours {
			sum = sum.Add(v)
		}
	}
	return sum
}

// recentBuy is base a fill bought that balance reads may not show yet.
type recentBuy struct {
	at  time.Time
	qty decimal.Decimal
}

// boughtSettles is how long after a buy a balance read is sure to include it: a read already on its
// way when the fill came may not. Until then the buy may be counted twice, which only makes the bids
// stop early.
const boughtSettles = 2 * time.Second

// recentBuys has a lock of its own: fills are applied inside the ledger's (Atomically).
type recentBuys struct {
	mu   sync.Mutex
	list map[string][]recentBuy
}

// Bought notes base just bought, for RecentlyBought.
func (l *Ledger) Bought(assetID string, qty decimal.Decimal) {
	l.bought.mu.Lock()
	defer l.bought.mu.Unlock()
	if l.bought.list == nil {
		l.bought.list = map[string][]recentBuy{}
	}
	l.bought.list[assetID] = append(l.bought.list[assetID], recentBuy{time.Now(), qty})
}

// RecentlyBought is what's been bought that the last balance read may not have shown.
func (l *Ledger) RecentlyBought(assetID string) decimal.Decimal {
	l.bought.mu.Lock()
	defer l.bought.mu.Unlock()
	sum := decimal.Zero
	for _, b := range l.bought.list[assetID] {
		sum = sum.Add(b.qty)
	}
	return sum
}

// settle forgets the buys a balance read taken now includes.
func (r *recentBuys) settle(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, list := range r.list {
		r.list[id] = slices.DeleteFunc(list, func(b recentBuy) bool { return now.Sub(b.at) > boughtSettles })
	}
}

// KeepBase keeps qty of a base asset out of every order: b's minimum inventory. Books on the same
// asset share its balance, so the most any of them keeps is kept from all of them.
func (l *Ledger) KeepBase(b *Book, assetID string, qty decimal.Decimal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keepBase[b] = keptBase{assetID, qty}
}

type keptBase struct {
	asset string
	qty   decimal.Decimal
}

// SetReserve keeps this much of every quote currency free: no bid, take, arb or top-up may use it.
func (l *Ledger) SetReserve(amount decimal.Decimal) {
	l.mu.Lock()
	l.reserve = amount
	l.mu.Unlock()
}

// keptLocked is how much of the asset is kept from every order.
func (l *Ledger) keptLocked(assetID string) decimal.Decimal {
	kept := decimal.Zero
	for _, k := range l.keepBase {
		if k.asset == assetID {
			kept = decimal.Max(kept, k.qty)
		}
	}
	for _, lb := range l.books {
		if lb.quote == assetID {
			return decimal.Max(kept, l.reserve)
		}
	}
	return kept
}
