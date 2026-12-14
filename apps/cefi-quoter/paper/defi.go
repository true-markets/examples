package paper

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/quoter"
)

// Defi simulates the gateway's DeFi orders and allocations for the paper exchange, so a book's DeFi
// top-up can be watched without funds. A DeFi buy is priced at the book's reference mid moved by
// GapBps (negative: DeFi cheaper), less FeeBps, and settles after Settle. Its USDC comes out of the
// paper account at once, like a gateway order that frees allocated funds to pay; what it buys sits
// in a simulated wallet until it's allocated, which takes AllocateAfter.
//
// In paper mode the CeFi book is the reference market, so its ask sits right on the reference and
// DeFi is only cheaper if GapBps says so. To see a top-up, set PAPER_DEFI_GAP_BPS=-150 and the
// book's top-up pre-check to 0.
type Defi struct {
	x             *Exchange
	GapBps        float64
	FeeBps        float64
	Settle        time.Duration
	AllocateAfter time.Duration

	mu     sync.Mutex
	n      int
	quotes map[string]defiQuote
	orders map[string]*defiOrder
	moves  map[string]*move
	wallet map[string]decimal.Decimal
}

type defiQuote struct {
	asset          string
	sell           bool
	spend, receive decimal.Decimal
}

type defiOrder struct {
	q       defiQuote
	settles time.Time
}

type move struct {
	asset  string
	amount decimal.Decimal
	lands  time.Time
	done   bool
}

// Defi returns the paper exchange's simulated DeFi venue.
func (x *Exchange) Defi(gapBps float64) *Defi {
	return &Defi{
		x: x, GapBps: gapBps, FeeBps: 5, Settle: 3 * time.Second, AllocateAfter: 2 * time.Second,
		quotes: map[string]defiQuote{}, orders: map[string]*defiOrder{}, moves: map[string]*move{}, wallet: map[string]decimal.Decimal{},
	}
}

func (d *Defi) Listing(_ context.Context, m quoter.Market) (quoter.DefiListing, error) {
	return quoter.DefiListing{AssetID: m.BaseAssetID, Symbol: m.BaseSymbol, Chain: "paper", Decimals: 8}, nil
}

func (d *Defi) QuoteBuy(_ context.Context, l quoter.DefiListing, spend decimal.Decimal) (quoter.DefiQuote, error) {
	d.x.mu.Lock()
	t, ok := d.x.last[l.AssetID+"-"+d.x.QuoteAsset]
	d.x.mu.Unlock()
	if !ok || !t.Mid.IsPositive() {
		return quoter.DefiQuote{}, fmt.Errorf("paper DeFi: no price for %s yet", l.Symbol)
	}
	price := t.Mid.Mul(decimal.NewFromFloat(1 + d.GapBps/10_000))
	receive := spend.Mul(decimal.NewFromFloat(1 - d.FeeBps/10_000)).Div(price).Truncate(8)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	id := fmt.Sprintf("paper-defi-%d", d.n)
	d.quotes[id] = defiQuote{asset: l.AssetID, spend: spend, receive: receive}
	fee := spend.Mul(decimal.NewFromFloat(d.FeeBps / 10_000))
	return quoter.DefiQuote{OrderID: id, Spend: spend, Receive: receive, Fee: fee, Executable: true}, nil
}

// QuoteSell prices a DeFi sell like a buy: at the reference moved by GapBps, less FeeBps.
func (d *Defi) QuoteSell(_ context.Context, l quoter.DefiListing, qty decimal.Decimal) (quoter.DefiQuote, error) {
	d.x.mu.Lock()
	t, ok := d.x.last[l.AssetID+"-"+d.x.QuoteAsset]
	d.x.mu.Unlock()
	if !ok || !t.Mid.IsPositive() {
		return quoter.DefiQuote{}, fmt.Errorf("paper DeFi: no price for %s yet", l.Symbol)
	}
	price := t.Mid.Mul(decimal.NewFromFloat(1 + d.GapBps/10_000))
	gross := qty.Mul(price)
	fee := gross.Mul(decimal.NewFromFloat(d.FeeBps / 10_000)).Round(6)
	receive := gross.Sub(fee).Truncate(6)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	id := fmt.Sprintf("paper-defi-%d", d.n)
	d.quotes[id] = defiQuote{asset: l.AssetID, sell: true, spend: qty, receive: receive}
	return quoter.DefiQuote{OrderID: id, Sell: true, Spend: qty, Receive: receive, Fee: fee, Executable: true}, nil
}

// QuoteListing is the paper account's quote currency.
func (d *Defi) QuoteListing(_ context.Context, m quoter.Market, _ quoter.DefiListing) (quoter.DefiListing, error) {
	return quoter.DefiListing{AssetID: d.x.QuoteAsset, Symbol: m.QuoteSymbol, Chain: "paper", Decimals: 6}, nil
}

func (d *Defi) Execute(_ context.Context, q quoter.DefiQuote) error {
	d.mu.Lock()
	dq, ok := d.quotes[q.OrderID]
	delete(d.quotes, q.OrderID)
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("paper DeFi: no quote %s", q.OrderID)
	}
	// What it pays with comes out of the paper account at once, like a gateway order freeing
	// allocated funds: USDC for a buy, the asset for a sell.
	pay := d.x.QuoteAsset
	if dq.sell {
		pay = dq.asset
	}
	d.x.mu.Lock()
	if d.x.freeLocked(pay).LessThan(dq.spend) {
		d.x.mu.Unlock()
		return fmt.Errorf("paper DeFi: insufficient %s", pay)
	}
	d.x.balances[pay] = d.x.balances[pay].Sub(dq.spend)
	d.x.mu.Unlock()
	d.mu.Lock()
	d.orders[q.OrderID] = &defiOrder{q: dq, settles: time.Now().Add(d.Settle)}
	d.mu.Unlock()
	return nil
}

func (d *Defi) Order(_ context.Context, orderID string) (quoter.DefiOrder, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o, ok := d.orders[orderID]
	if !ok {
		return quoter.DefiOrder{}, fmt.Errorf("paper DeFi: no order %s", orderID)
	}
	if time.Now().Before(o.settles) {
		return quoter.DefiOrder{Status: "pending"}, nil
	}
	if o.q.sell {
		if !o.settles.IsZero() {
			d.wallet[d.x.QuoteAsset] = d.wallet[d.x.QuoteAsset].Add(o.q.receive)
			o.settles = time.Time{} // credited once
		}
		return quoter.DefiOrder{Status: "complete", Executed: o.q.spend, Vwap: o.q.receive.Div(o.q.spend), TxHash: "paper"}, nil
	}
	if !o.settles.IsZero() {
		d.wallet[o.q.asset] = d.wallet[o.q.asset].Add(o.q.receive)
		o.settles = time.Time{} // credited once
	}
	return quoter.DefiOrder{Status: "complete", Executed: o.q.receive, Vwap: o.q.spend.Div(o.q.receive), TxHash: "paper"}, nil
}

func (d *Defi) Allocate(_ context.Context, l quoter.DefiListing, amount decimal.Decimal) (quoter.Allocation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wallet[l.AssetID].LessThan(amount) {
		return quoter.Allocation{}, fmt.Errorf("paper DeFi: only %s %s in the wallet", d.wallet[l.AssetID], l.Symbol)
	}
	d.wallet[l.AssetID] = d.wallet[l.AssetID].Sub(amount)
	d.n++
	id := fmt.Sprintf("paper-alloc-%d", d.n)
	d.moves[id] = &move{asset: l.AssetID, amount: amount, lands: time.Now().Add(d.AllocateAfter)}
	return quoter.Allocation{ID: id, Status: "allocating"}, nil
}

func (d *Defi) Allocation(_ context.Context, id string) (quoter.Allocation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m, ok := d.moves[id]
	if !ok {
		return quoter.Allocation{}, fmt.Errorf("paper DeFi: no allocation %s", id)
	}
	if time.Now().Before(m.lands) {
		return quoter.Allocation{ID: id, Status: "allocating"}, nil
	}
	if !m.done {
		m.done = true
		d.x.mu.Lock()
		d.x.balances[m.asset] = d.x.balances[m.asset].Add(m.amount)
		d.x.mu.Unlock()
	}
	return quoter.Allocation{ID: id, Status: "completed"}, nil
}
