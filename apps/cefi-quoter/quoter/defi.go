package quoter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// DefiVenue is what a DeFi top-up needs (see topup.go): a quote for buying the base asset on DeFi,
// executing it, following it to completion, and allocating what it bought to CeFi. Live, it's the
// True Markets gateway (GatewayDefi); in paper mode, a simulation priced off the reference.
type DefiVenue interface {
	// Listing finds the DeFi listing of a CeFi book's base asset.
	Listing(ctx context.Context, m Market) (DefiListing, error)
	// QuoteBuy asks what spend (in the quote currency) buys on DeFi. Nothing trades yet, and a
	// quote that's never executed costs nothing.
	QuoteBuy(ctx context.Context, l DefiListing, spend decimal.Decimal) (DefiQuote, error)
	Execute(ctx context.Context, q DefiQuote) error
	Order(ctx context.Context, orderID string) (DefiOrder, error)
	// Allocate moves amount of the listing's asset from the wallet to CeFi.
	Allocate(ctx context.Context, l DefiListing, amount decimal.Decimal) (Allocation, error)
	Allocation(ctx context.Context, id string) (Allocation, error)
}

// DefiListing is a book's base asset on DeFi.
type DefiListing struct {
	AssetID  string `json:"assetId"`
	Symbol   string `json:"symbol"`
	Chain    string `json:"chain"`
	Decimals int    `json:"decimals"` // -1 when the catalog doesn't say
}

// DefiQuote is a DeFi buy, priced and ready to execute. Spend and Receive are normalized so the
// price includes the DeFi fee, whichever asset it's charged in.
type DefiQuote struct {
	OrderID    string
	Spend      decimal.Decimal // quote currency in, fee included
	Receive    decimal.Decimal // base asset out, fee taken off
	Fee        decimal.Decimal // what the venue charges, in the quote currency; already in Spend or Receive
	Issues     []string        // what the gateway warns about (low liquidity, high price impact)
	Executable bool
	raw        any // the venue's own quote (the gateway's payloads to sign)
}

// Price is what one unit of the base asset costs, all in.
func (q DefiQuote) Price() decimal.Decimal {
	if !q.Receive.IsPositive() {
		return decimal.Zero
	}
	return q.Spend.Div(q.Receive)
}

// DefiOrder is an executed DeFi order's state.
type DefiOrder struct {
	Status      string          // pending, active, complete, failed, canceled
	Executed    decimal.Decimal // base asset received
	Vwap        decimal.Decimal
	TxHash      string
	ExplorerURL string
	Failure     string
}

func (o DefiOrder) Done() bool   { return o.Status == "complete" || o.Failed() }
func (o DefiOrder) Failed() bool { return o.Status == "failed" || o.Status == "canceled" }

// Allocation is a move from the wallet to CeFi.
type Allocation struct {
	ID      string
	Status  string // allocating, crediting, completed, rejected, stranded
	Failure string
}

func (a Allocation) Done() bool   { return a.Status == "completed" || a.Failed() }
func (a Allocation) Failed() bool { return a.Status == "rejected" || a.Status == "stranded" }

// --- the quote budget --------------------------------------------------------------------------

// DefiBudget limits DeFi quotes across every book. The gateway's DeFi quotes go to aggregators
// whose rate limit every True Markets user shares, so a quote this quoter takes is one a customer
// can't. Every book's top-ups draw on this one budget: no more than perMin quotes in any minute,
// counted back from each one, and none at all with perMin 0. A 429 stops all of them for a minute, doubling (up to 10 minutes)
// if another comes within 10 minutes of the last.
type DefiBudget struct {
	mu          sync.Mutex
	perMin      int
	sent        []time.Time
	pausedUntil time.Time
	pause       time.Duration
	lastHit     time.Time
	limited     int
}

const (
	defiPauseFirst = time.Minute
	defiPauseMax   = 10 * time.Minute
)

func NewDefiBudget(perMin int) *DefiBudget { return &DefiBudget{perMin: perMin} }

func (b *DefiBudget) SetLimit(perMin int) {
	b.mu.Lock()
	b.perMin = perMin
	b.mu.Unlock()
}

// Take uses one quote if the budget has one. If not, wait is how long until it might.
func (b *DefiBudget) Take() (ok bool, wait time.Duration) {
	if b == nil {
		return true, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if w := b.pausedUntil.Sub(now); w > 0 {
		return false, w
	}
	b.pruneLocked(now)
	if b.perMin <= 0 {
		return false, time.Minute // 0 means no DeFi quotes at all
	}
	if len(b.sent) >= b.perMin {
		return false, b.sent[0].Add(time.Minute).Sub(now)
	}
	b.sent = append(b.sent, now)
	return true, 0
}

// Limited records a 429 from the gateway and returns how long every top-up now waits.
func (b *DefiBudget) Limited() time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.limited++
	if b.pause == 0 || now.Sub(b.lastHit) > defiPauseMax {
		b.pause = defiPauseFirst
	} else {
		b.pause = min(b.pause*2, defiPauseMax)
	}
	b.lastHit = now
	b.pausedUntil = now.Add(b.pause)
	return b.pause
}

func (b *DefiBudget) pruneLocked(now time.Time) {
	kept := b.sent[:0]
	for _, t := range b.sent {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	b.sent = kept
}

// DefiBudgetStatus is the budget for the management screen.
type DefiBudgetStatus struct {
	Available bool  `json:"available"` // a DeFi venue is set up (live with a key, or paper)
	PerMin    int   `json:"perMin"`
	UsedMin   int   `json:"usedMin"` // quotes in the last minute
	PausedMs  int64 `json:"pausedMs,omitempty"`
	Limited   int   `json:"limited"` // 429s from the gateway this run
}

func (b *DefiBudget) Status() DefiBudgetStatus {
	if b == nil {
		return DefiBudgetStatus{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.pruneLocked(now)
	s := DefiBudgetStatus{PerMin: b.perMin, UsedMin: len(b.sent), Limited: b.limited}
	if w := b.pausedUntil.Sub(now); w > 0 {
		s.PausedMs = w.Milliseconds()
	}
	return s
}

// --- the gateway ---------------------------------------------------------------------------------

// GatewayDefi is the DeFi venue on the True Markets gateway.
type GatewayDefi struct {
	Gateway *tm.Gateway

	mu       sync.Mutex
	listings map[string]DefiListing // by CeFi instrument symbol, and by "base:" + base symbol
	readAt   time.Time
}

// Listing matches the CeFi listing to the DeFi listing of the same economic asset in the gateway's
// catalog, read at most every 10 minutes.
func (g *GatewayDefi) Listing(ctx context.Context, m Market) (DefiListing, error) {
	g.mu.Lock()
	stale := g.listings == nil || time.Since(g.readAt) > 10*time.Minute
	g.mu.Unlock()
	if stale {
		assets, err := g.Gateway.Assets(ctx)
		if err != nil {
			return DefiListing{}, err
		}
		defiByEconomic := map[string]tm.GatewayAsset{}
		for _, a := range assets {
			if a.Venue == "defi" && a.EconomicAssetID != "" && hasMarket(a.OrderTypes) {
				if _, seen := defiByEconomic[a.EconomicAssetID]; !seen {
					defiByEconomic[a.EconomicAssetID] = a
				}
			}
		}
		out := map[string]DefiListing{}
		for _, a := range assets {
			if a.Venue != "cefi" || a.EconomicAssetID == "" {
				continue
			}
			d, ok := defiByEconomic[a.EconomicAssetID]
			if !ok {
				continue
			}
			l := DefiListing{AssetID: d.ID, Symbol: d.Symbol, Decimals: -1}
			if d.Chain != nil {
				l.Chain = *d.Chain
			}
			if d.Decimals != nil {
				l.Decimals = *d.Decimals
			}
			if a.CefiInstrument != "" {
				out[a.CefiInstrument] = l
			}
			// A halted CeFi market loses its cefi_instrument in the catalog; its asset symbol stays.
			out["base:"+a.Symbol] = l
		}
		g.mu.Lock()
		g.listings, g.readAt = out, time.Now()
		g.mu.Unlock()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if l, ok := g.listings[m.Symbol]; ok {
		return l, nil
	}
	if l, ok := g.listings["base:"+m.BaseSymbol]; ok {
		return l, nil
	}
	return DefiListing{}, fmt.Errorf("%s has no DeFi listing that takes market orders", m.BaseSymbol)
}

func hasMarket(types []string) bool {
	for _, t := range types {
		if t == "market" {
			return true
		}
	}
	return false
}

func (g *GatewayDefi) QuoteBuy(ctx context.Context, l DefiListing, spend decimal.Decimal) (DefiQuote, error) {
	q, err := g.Gateway.QuoteDefiBuy(ctx, l.AssetID, spend.StringFixed(2))
	if err != nil {
		return DefiQuote{}, err
	}
	out := DefiQuote{
		OrderID: q.OrderID, Spend: dec(q.Quote.Qty), Receive: dec(q.Quote.QtyOut), Issues: q.Quote.Issues,
		Executable: q.OrderID != "" && len(q.Payloads) > 0, raw: q,
	}
	if !out.Spend.IsPositive() {
		out.Spend = spend
	}
	// The fee goes on whichever side it's charged in. Whether the quote's qty already includes it
	// isn't documented, so count it on top: the price comes out no better than it is.
	// Fee is in the quote currency either way: a fee in the base asset is valued at the price
	// before it.
	if fee := dec(q.Quote.Fee); fee.IsPositive() {
		if q.Quote.FeeAsset != "" && strings.EqualFold(q.Quote.FeeAsset, l.Symbol) {
			if out.Receive.IsPositive() {
				out.Fee = fee.Mul(out.Spend).Div(out.Receive)
			}
			out.Receive = out.Receive.Sub(fee)
		} else {
			out.Fee = fee
			out.Spend = out.Spend.Add(fee)
		}
	}
	return out, nil
}

func (g *GatewayDefi) Execute(ctx context.Context, q DefiQuote) error {
	raw, ok := q.raw.(*tm.DefiQuote)
	if !ok {
		return errors.New("not a gateway quote")
	}
	return g.Gateway.ExecuteDefi(ctx, raw)
}

func (g *GatewayDefi) Order(ctx context.Context, orderID string) (DefiOrder, error) {
	o, err := g.Gateway.DefiOrder(ctx, orderID)
	if err != nil {
		return DefiOrder{}, err
	}
	return DefiOrder{
		Status: o.Status, Executed: dec(o.ExecutedQty), Vwap: dec(o.ExecutedVwap),
		TxHash: o.TxHash, ExplorerURL: o.ExplorerURL, Failure: o.FailureReason,
	}, nil
}

func (g *GatewayDefi) Allocate(ctx context.Context, l DefiListing, amount decimal.Decimal) (Allocation, error) {
	if l.Decimals >= 0 {
		amount = amount.Truncate(int32(l.Decimals))
	}
	m, err := g.Gateway.Allocate(ctx, l.AssetID, amount.String())
	if err != nil {
		return Allocation{}, err
	}
	return Allocation{ID: m.ID, Status: m.Status, Failure: m.FailureReason}, nil
}

func (g *GatewayDefi) Allocation(ctx context.Context, id string) (Allocation, error) {
	m, err := g.Gateway.Allocation(ctx, id)
	if err != nil {
		return Allocation{}, err
	}
	return Allocation{ID: m.ID, Status: m.Status, Failure: m.FailureReason}, nil
}
