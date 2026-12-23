package quoter

import (
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// Ledger is the one view of the account's balances that every book in the process shares.
//
// The exchange decides "insufficient balance" with simple arithmetic: an order's hold has to fit
// in the balance less everything already held. Every hold the quoter places is one it knows about
// the moment it sends the request, so the ledger doesn't wait for the next balance read to learn
// about them. It reads the exchange only for what it can't see itself:
//
//		free = spendable - foreign holds - our holds now
//
//	  - spendable: the last GET /balances, less transfer holds and anything leaving at settlement,
//	    less what fills have spent since. Never credited for what a fill bought: that can land
//	    unsettled, and the next read says when it's usable.
//	  - foreign holds: whatever of the exchange's order_hold at that read wasn't ours (orders placed
//	    from the console, or by another program on the same account). Counted until a read shows
//	    it gone.
//	  - our holds: summed live from every book's orders, so a cancel's funds are free for any book
//	    the moment the drop copy confirms it, and a new order's funds are taken from every book the
//	    moment it's registered.
//
// Two books quoting against the same USDC is where separate quoters go wrong: each reads the
// whole balance and spends it, and the exchange rejects whichever order arrives second. Here,
// Reserve hands out funds under one lock, and the order is registered before the lock is let go,
// so the next book to ask already sees it.
type Ledger struct {
	mu       sync.Mutex
	assets   map[string]*ledgerAsset
	books    []ledgerBook
	feeAsset string // the asset fee holds are charged in (USDC), if any book quotes in it
	readAt   time.Time
	dirty    bool
	// set aside: funds kept from every book that no exchange order holds. A DeFi top-up sets its
	// USDC aside while it's in flight, since the gateway may take it from CeFi to pay.
	aside map[string]decimal.Decimal
	// Kept from every order: see KeepBase and SetReserve (exposure.go).
	keepBase map[*Book]keptBase
	reserve  decimal.Decimal
	bought   recentBuys // see Bought
}

type ledgerAsset struct {
	spendable decimal.Decimal
	foreign   decimal.Decimal
	arriving  decimal.Decimal // bought but not settled at the last read: owned, not spendable yet
	fetched   bool
	// settled is what the last read showed the account owning, order holds aside: balance, less
	// transfer holds and anything leaving at settlement. A read that changes it is news.
	settled decimal.Decimal
	// heldBack is free balance the exchange just refused, kept out of reach until a read shows
	// settled has moved, or heldBackFor passes. See HoldBack.
	heldBack      decimal.Decimal
	heldBackBasis decimal.Decimal
	heldBackUntil time.Time
}

// heldBackFor is the longest HoldBack keeps funds out of reach without a read that's moved.
const heldBackFor = time.Minute

type ledgerBook struct {
	book        *Book
	base, quote string // asset ids
}

// AssetBalance is one asset as the ledger sees it, for the management screen.
type AssetBalance struct {
	AssetID     string          `json:"assetId"`
	Symbol      string          `json:"symbol"`
	Spendable   decimal.Decimal `json:"spendable"`
	ForeignHold decimal.Decimal `json:"foreignHold"`
	OurHold     decimal.Decimal `json:"ourHold"`
	// Aside is kept from every book without an exchange order holding it: a DeFi top-up's USDC.
	Aside decimal.Decimal `json:"aside"`
	// HeldBack is free balance kept out of reach after the exchange refused an order for it.
	HeldBack decimal.Decimal `json:"heldBack"`
	// Kept is what no order may use: the USDC reserve, or a book's minimum inventory.
	Kept decimal.Decimal `json:"kept"`
	Free decimal.Decimal `json:"free"`
	// Price is one unit in the quote currency (USDC): 1 for the quote itself, a book's reference
	// mid for a base asset, nil when no book prices it yet.
	Price *decimal.Decimal `json:"price"`
}

func NewLedger() *Ledger {
	return &Ledger{assets: map[string]*ledgerAsset{}, aside: map[string]decimal.Decimal{}, keepBase: map[*Book]keptBase{}}
}

// SetAside keeps up to want of the asset from every book, out of what's free now, and returns how
// much it kept. Give it back with Release.
func (l *Ledger) SetAside(assetID string, want decimal.Decimal) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	got := decimal.Min(want, decimal.Max(l.freeLocked(assetID), decimal.Zero))
	if got.IsPositive() {
		l.aside[assetID] = l.aside[assetID].Add(got)
	}
	return got
}

// Release gives back what SetAside kept.
func (l *Ledger) Release(assetID string, amount decimal.Decimal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	left := decimal.Max(l.aside[assetID].Sub(amount), decimal.Zero)
	if left.IsZero() {
		delete(l.aside, assetID)
	} else {
		l.aside[assetID] = left
	}
}

// SetFeeAsset names the asset the exchange holds fees in (USDC).
func (l *Ledger) SetFeeAsset(assetID string) {
	l.mu.Lock()
	l.feeAsset = assetID
	l.mu.Unlock()
}

// Register adds a book whose orders hold funds in base and quote.
func (l *Ledger) Register(b *Book, base, quote string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.books = append(l.books, ledgerBook{book: b, base: base, quote: quote})
	l.dirty = true // re-read soon, so a new asset has a balance
}

// Unregister removes a book. Only call it once the book has no orders.
func (l *Ledger) Unregister(b *Book) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.keepBase, b)
	for i, lb := range l.books {
		if lb.book == b {
			l.books = append(l.books[:i], l.books[i+1:]...)
			return
		}
	}
}

// OnBalances takes a GET /balances read.
func (l *Ledger) OnBalances(b *tm.Balances) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range b.Balances {
		id := string(a.AssetID)
		spendable := dec(a.Balance).Sub(dec(a.TransferHold))
		// Negative unsettled is an amount leaving at settlement: it can't be spent now.
		spendable = spendable.Add(decimal.Min(dec(a.Unsettled), decimal.Zero))
		if id == l.feeAsset {
			// Fees settle in USDC, and the exchange holds against them at the account level.
			spendable = spendable.Sub(dec(b.FeesHold)).Sub(decimal.Max(dec(b.UnsettledFees), decimal.Zero))
		}
		la := l.assets[id]
		if la == nil {
			la = &ledgerAsset{}
			l.assets[id] = la
		}
		la.spendable = spendable
		la.foreign = decimal.Max(dec(a.OrderHold).Sub(l.oursLocked(id)), decimal.Zero)
		la.arriving = decimal.Max(dec(a.Unsettled), decimal.Zero)
		la.fetched = true
		la.settled = dec(a.Balance).Sub(dec(a.TransferHold)).Add(decimal.Min(dec(a.Unsettled), decimal.Zero))
		if la.heldBack.IsPositive() && !la.settled.Equal(la.heldBackBasis) {
			la.heldBack = decimal.Zero // the exchange's figures moved: trust them again
		}
	}
	l.readAt = time.Now()
	l.bought.settle(l.readAt)
	l.dirty = false
}

// Debit takes what a fill spent off the spendable balance. The filled order's hold shrinks at the
// same moment, so a resting order filling moves no free balance.
func (l *Ledger) Debit(assetID string, amount decimal.Decimal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if la := l.assets[assetID]; la != nil {
		la.spendable = decimal.Max(la.spendable.Sub(amount), decimal.Zero)
	}
}

// Atomically runs fn under the ledger's lock, with a debit that works inside it. A drop copy that
// fills an order changes two things the ledger reads: the order's hold (in its Book) and the
// spendable balance. Applying both inside one call means no other book sees the hold released
// before the fill's cost is debited. fn must not call back into the ledger.
func (l *Ledger) Atomically(fn func(debit func(assetID string, amount decimal.Decimal))) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fn(func(assetID string, amount decimal.Decimal) {
		if la := l.assets[assetID]; la != nil {
			la.spendable = decimal.Max(la.spendable.Sub(amount), decimal.Zero)
		}
	})
}

// HoldBack follows a rejection for insufficient balance on the asset. The exchange's order check
// knew something its last balance read didn't: a fill not yet in the read is the usual cause. The
// read is unchanged, so the next read would hand out the same funds and the same order would be
// refused again, every couple of seconds until the read caught up. Instead, whatever the ledger
// counts as free right now (after the refused order's hold is let go) is held back, until a read
// shows the account's settled balance has moved, or for heldBackFor. Funds that orders release
// after this are free as usual, and Trust lifts it at once.
func (l *Ledger) HoldBack(assetID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	la := l.assets[assetID]
	if la == nil || !la.fetched {
		return
	}
	free := l.freeLocked(assetID).Add(l.heldBackLocked(la))
	la.heldBack = decimal.Max(free, decimal.Zero)
	la.heldBackBasis = la.settled
	la.heldBackUntil = time.Now().Add(heldBackFor)
	l.dirty = true
}

// Trust lifts a HoldBack on the asset: something we know was added to it, like an allocation from
// the wallet that's completed, so its funds are real however the last read looked.
func (l *Ledger) Trust(assetID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if la := l.assets[assetID]; la != nil {
		la.heldBack = decimal.Zero
	}
	l.dirty = true
}

func (l *Ledger) heldBackLocked(la *ledgerAsset) decimal.Decimal {
	if la.heldBack.IsPositive() && time.Now().After(la.heldBackUntil) {
		la.heldBack = decimal.Zero
	}
	return la.heldBack
}

// MarkDirty asks for a balance read as soon as possible (after a balance rejection).
func (l *Ledger) MarkDirty() {
	l.mu.Lock()
	l.dirty = true
	l.mu.Unlock()
}

// Due reports whether balances should be read now. A read is better taken while no request is in
// flight, so the exchange's holds and ours agree on which orders exist.
func (l *Ledger) Due(every, maxStale time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	age := time.Since(l.readAt)
	if l.readAt.IsZero() || l.dirty || age > maxStale {
		return true
	}
	if age < every {
		return false
	}
	for _, lb := range l.books {
		if len(lb.book.Stuck(0)) > 0 {
			return false
		}
	}
	return true
}

// Retry pushes the next read back a few seconds after a failed one.
func (l *Ledger) Retry() {
	l.mu.Lock()
	if l.readAt.IsZero() {
		l.readAt = time.Now().Add(-balanceMaxStale + 5*time.Second)
	} else {
		l.readAt = l.readAt.Add(5 * time.Second)
	}
	l.dirty = false
	l.mu.Unlock()
}

func (l *Ledger) ReadAt() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.readAt
}

// Fetched reports whether every given asset has had a balance read.
func (l *Ledger) Fetched(assetIDs ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range assetIDs {
		if la := l.assets[id]; la == nil || !la.fetched {
			return false
		}
	}
	return true
}

// Free is what a new hold on the asset could take, across every book. Never negative.
func (l *Ledger) Free(assetID string) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return decimal.Max(l.freeLocked(assetID), decimal.Zero)
}

// Kept is how much of the asset no order may use: the USDC reserve, or a minimum inventory.
func (l *Ledger) Kept(assetID string) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.keptLocked(assetID)
}

// Inventory is how much of the asset the account has on the exchange, whatever holds it: what's
// spendable as of now plus what's bought and still settling. Unlike Free it doesn't drop when an
// order takes a hold or the exchange refuses one, only when the asset is sold or moved out.
func (l *Ledger) Inventory(assetID string) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	la := l.assets[assetID]
	if la == nil {
		return decimal.Zero
	}
	return decimal.Max(la.spendable.Add(la.arriving), decimal.Zero)
}

// Budget is the most this book's orders on the asset may hold in total: what they hold now plus
// what's free, capped by the book's allocation (0 means no cap).
func (l *Ledger) Budget(b *Book, assetID string, alloc decimal.Decimal) decimal.Decimal {
	l.mu.Lock()
	defer l.mu.Unlock()
	held, free := l.bookHeldLocked(b, assetID), l.freeLocked(assetID)
	budget := held.Add(decimal.Max(free, decimal.Zero))
	// Orders already resting hold some of what's to be kept (it was raised, or funds left): each
	// book gives up its share, so between them they free exactly that.
	if kept, ours := l.keptLocked(assetID), l.oursLocked(assetID); free.IsNegative() && kept.IsPositive() && ours.IsPositive() {
		short := decimal.Min(free.Neg(), kept, ours)
		budget = held.Mul(one.Sub(short.Div(ours)))
	}
	if alloc.IsPositive() {
		budget = decimal.Min(budget, alloc)
	}
	return budget
}

// Reserve calls begin with how much more this book may hold on the asset right now (free, and
// within its allocation), while holding the ledger's lock. begin decides how much of that to use
// and registers the order in its Book before returning, so no other book can be handed the same
// funds in between. begin must not call back into the ledger.
func (l *Ledger) Reserve(b *Book, assetID string, alloc decimal.Decimal, begin func(room decimal.Decimal)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	room := decimal.Max(l.freeLocked(assetID), decimal.Zero)
	if alloc.IsPositive() {
		room = decimal.Min(room, decimal.Max(alloc.Sub(l.bookHeldLocked(b, assetID)), decimal.Zero))
	}
	begin(room)
}

// Snapshot lists every asset the ledger knows, for display. names maps asset ids to symbols.
func (l *Ledger) Snapshot(names map[string]string) []AssetBalance {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []AssetBalance{}
	for id, la := range l.assets {
		ours := l.oursLocked(id)
		if names[id] == "" && ours.IsZero() {
			continue // an asset no book trades
		}
		out = append(out, AssetBalance{
			AssetID: id, Symbol: names[id], Spendable: la.spendable, ForeignHold: la.foreign, OurHold: ours, Aside: l.aside[id], HeldBack: l.heldBackLocked(la), Kept: l.keptLocked(id),
			Free: decimal.Max(l.freeLocked(id), decimal.Zero),
		})
	}
	return out
}

func (l *Ledger) freeLocked(assetID string) decimal.Decimal {
	la := l.assets[assetID]
	if la == nil {
		return decimal.Zero
	}
	return la.spendable.Sub(la.foreign).Sub(l.oursLocked(assetID)).Sub(l.aside[assetID]).Sub(l.heldBackLocked(la)).Sub(l.keptLocked(assetID))
}

func (l *Ledger) oursLocked(assetID string) decimal.Decimal {
	total := decimal.Zero
	for _, lb := range l.books {
		buy, sell := lb.book.Holds()
		if lb.quote == assetID {
			total = total.Add(buy)
		}
		if lb.base == assetID {
			total = total.Add(sell)
		}
	}
	return total
}

func (l *Ledger) bookHeldLocked(b *Book, assetID string) decimal.Decimal {
	for _, lb := range l.books {
		if lb.book != b {
			continue
		}
		buy, sell := b.Holds()
		switch assetID {
		case lb.quote:
			return buy
		case lb.base:
			return sell
		}
	}
	return decimal.Zero
}
