package quoter

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/shopspring/decimal"
)

// The CeFi side of a top-up (topUpBook): buying from other people's asks on the exchange's own book
// when that's cheaper than DeFi, or when DeFi can't sell. See topup.go for when a top-up happens.
//
// The two are compared all in: DeFi's price with its fee, against the average of the asks a buy this
// size would take plus the taker fee. The book wins only if it has the whole amount for less, because
// a small cheap ask would leave the book nearly as empty and waste the DeFi quote. When DeFi can't
// sell, whatever the book has will do. Either way each ask taken must pass the same test as a DeFi
// quote: the ask that pays for it, taker fee and refill profit included, is within
// topUpMaxPremiumBps of the reference.
//
// It never reaches our own asks: the walk stops below the lowest of them, so a top-up doesn't trade
// with ourselves. It goes out as an IOC, and what it bought is on CeFi already: nothing to allocate.

// CefiTopUp is how a top-up bought on the exchange's book shows, as a take and in the journal.
const CefiTopUp TakeKind = "cefi top-up"

// CefiOffer is what other people's asks would charge for a top-up.
type CefiOffer struct {
	Qty   decimal.Decimal `json:"qty"`   // how much of it they have at a price worth paying
	Price decimal.Decimal `json:"price"` // all in, on average; the best ask's when none is worth paying; zero with no asks
	Full  bool            `json:"full"`  // the whole top-up
	// Blocker is why it can't be bought there; "" when it can.
	Blocker string          `json:"blocker,omitempty"`
	limit   decimal.Decimal // the dearest ask it takes: the IOC's price
}

// offerFrom walks other people's asks (best first, our own size left out) for want. ownBest is our
// lowest ask, zero with none. p is in any units: only its bps are used.
func offerFrom(asks []depthLevel, ownBest, want, refMid decimal.Decimal, p Params, fees FeeRates) CefiOffer {
	var o CefiOffer
	if !refMid.IsPositive() {
		o.Blocker = "no reference price"
		return o
	}
	withFee := decimal.NewFromFloat(1 + fees.TakerBps/10_000)
	notional := decimal.Zero
	stop := "no asks on CeFi"
	for _, l := range asks {
		if !l.qty.IsPositive() {
			continue
		}
		cost := l.price.Mul(withFee)
		if o.Price.IsZero() {
			o.Price = cost
		}
		if ownBest.IsPositive() && l.price.GreaterThanOrEqual(ownBest) {
			stop = fmt.Sprintf("our own ask at %s is ahead of the next one on CeFi", ownBest)
			break
		}
		if bps := bpsOver(payingAsk(cost, p, fees.MakerBps), refMid); bps > p.TopUpMaxPremiumBps {
			stop = fmt.Sprintf("the CeFi ask at %s needs an ask %.0f bps over the reference to pay for it; the most allowed is %.0f", l.price, bps, p.TopUpMaxPremiumBps)
			break
		}
		take := decimal.Min(l.qty, want.Sub(o.Qty))
		o.Qty, notional, o.limit = o.Qty.Add(take), notional.Add(take.Mul(l.price)), l.price
		if o.Qty.GreaterThanOrEqual(want) {
			o.Full = true
			break
		}
	}
	switch {
	case !o.Qty.IsPositive():
		o.Blocker = stop
	case notional.LessThan(minSpend):
		o.Blocker = "under $1 on offer on CeFi"
		o.Qty, o.Full = decimal.Zero, false
	default:
		o.Price = notional.Div(o.Qty).Mul(withFee)
	}
	return o
}

// cefiOfferLocked is what the exchange's book would charge for want: from the full book when it's
// in, else from the best ask alone.
func (e *Engine) cefiOfferLocked(want decimal.Decimal) CefiOffer {
	ref := decimal.Zero
	if e.ref != nil {
		ref = e.ref.Mid
	}
	own, ownBest := map[string]decimal.Decimal{}, decimal.Zero
	for _, o := range e.book.Snapshot() {
		if o.Take || o.Side != Sell {
			continue
		}
		at := o.EffectivePrice()
		own[at.String()] = own[at.String()].Add(o.EffectiveLeaves())
		// Mid-move an ask may rest at either price.
		if low := decimal.Min(at, o.Price); ownBest.IsZero() || low.LessThan(ownBest) {
			ownBest = low
		}
	}
	var asks []depthLevel
	if e.depth.ok {
		asks = e.depth.levels(Sell)
	} else if e.bestAsk != nil {
		asks = []depthLevel{{price: *e.bestAsk, qty: e.bestAskQty}}
	}
	others := make([]depthLevel, 0, len(asks))
	for _, l := range asks {
		others = append(others, depthLevel{price: l.price, qty: l.qty.Sub(own[l.price.String()])})
	}
	return offerFrom(others, ownBest, want, ref, e.params, e.feesLocked(e.params).FeeRates)
}

// notePremiumLocked keeps how far over the reference a refill costs, all in: what the asks are held
// to until the next check (refillAskLocked).
func (e *Engine) notePremiumLocked(cost decimal.Decimal) {
	if e.ref == nil || !e.ref.Mid.IsPositive() || !cost.IsPositive() {
		return
	}
	premium := bpsOver(cost, e.ref.Mid)
	e.topUp.premiumBps = &premium
}

// buyOnCefi sends a top-up's IOC for the asks offer found. check is the check that chose it, with
// the DeFi price it beat, if there was one.
func (e *Engine) buyOnCefi(ctx context.Context, offer CefiOffer, check *TopUpCheck) {
	e.mu.Lock()
	e.releaseAsideLocked() // the USDC kept for the DeFi quote pays for this instead
	// Sized again: the DeFi quote took a while, and the bids may have filled meanwhile.
	plan, _, why := planTopUp(e.topUpInputLocked())
	if halt, _ := e.haltReasonLocked(); halt != "" {
		why = "book not quoting: " + halt
	}
	if why == "" && !e.pacer.Take() {
		why = "rate limited on CeFi"
	}
	if why != "" {
		check.Decision = "not buying on CeFi: " + why
		e.eventLocked("info", "Top-up: "+check.Decision)
		e.mu.Unlock()
		return
	}
	qty := SizeUpToMin(offer.limit, decimal.Min(offer.Qty, plan.Qty))
	takerBps := e.feesLocked(e.params).TakerBps
	e.mu.Unlock()

	var o *Order
	e.ledger.Reserve(e.book, e.market.QuoteAssetID, decimal.Zero, func(room decimal.Decimal) {
		if n := fit(Buy, offer.limit, qty, decimal.Zero, room); n.IsPositive() {
			o = e.book.BeginTake(Buy, offer.limit, n, CefiTopUp)
		}
	})

	e.mu.Lock()
	if o == nil {
		check.Decision = "nothing free to buy on CeFi with when it came to it"
		e.eventLocked("info", "Top-up: "+check.Decision)
		e.mu.Unlock()
		return
	}
	cur := &TopUp{
		Kind: string(CefiTopUp), OrderID: o.ExternalID, Stage: StageBuyingCefi, StartedAt: time.Now(),
		Qty: o.Qty, Price: offer.Price.Div(decimal.NewFromFloat(1 + takerBps/10_000)), check: check, takerBps: takerBps,
	}
	cur.Spend = o.Qty.Mul(offer.Price)
	cur.Fee = cur.Spend.Sub(o.Qty.Mul(cur.Price))
	versus := "DeFi can't sell now"
	if check.Price.IsPositive() {
		price := check.Price
		cur.DefiPrice = &price
		cur.EdgeBps = bpsOver(price, offer.Price)
		versus = "DeFi asked " + price.StringFixed(4)
	}
	e.topUp.current = cur
	e.notePremiumLocked(offer.Price)
	check.Source, check.Decision = SourceCefi, StageBuyingCefi
	e.eventLocked("take", fmt.Sprintf("Top-up: buying %s %s on CeFi at up to %s, %s all in; %s",
		o.Qty, e.market.BaseSymbol, o.Price, offer.Price.StringFixed(4), versus))
	e.mu.Unlock()

	id, err := e.tx.Create(ctx, o)
	if err == nil && id != "" {
		e.book.SetOrderID(o.ExternalID, id)
	}
	e.after(Step{Kind: Create, Side: Buy, Level: TakeLevel, Price: o.Price, Qty: o.Qty}, o.ExternalID, err)
}

// cefiTopUpFillLocked journals a fill of a CeFi top-up, measured against the DeFi price it beat. The
// position, the balances and the fee go the way of any order's fill.
func (e *Engine) cefiTopUpFillLocked(f Fill) {
	cur := e.topUp.current
	ours := cur != nil && cur.Kind == string(CefiTopUp) && cur.OrderID == f.ExternalID
	if ours {
		cur.filled = cur.filled.Add(f.Qty)
		cur.filledNotional = cur.filledNotional.Add(f.Qty.Mul(f.Price))
	}
	switch {
	case e.journal == nil:
	case ours && cur.DefiPrice != nil:
		e.journal.AddDefi(e.market, f, *cur.DefiPrice, string(CefiTopUp), BenchmarkDefi)
	default:
		e.journal.AddUnpriced(e.market, f) // no DeFi price to measure it against
	}
}

// followCefiTopUp finishes a CeFi top-up once its IOC is done.
func (e *Engine) followCefiTopUp(cur *TopUp) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, live := e.book.Get(cur.OrderID); live && time.Since(cur.StartedAt) < arbIOCWait {
		return
	}
	if !cur.filled.IsPositive() {
		e.topUp.current = nil
		cur.check.Decision = "the CeFi asks were gone: the IOC bought nothing"
		e.eventLocked("info", "Top-up: "+cur.check.Decision)
		return
	}
	cur.Qty, cur.Price = cur.filled, cur.filledNotional.Div(cur.filled)
	cur.Fee = cur.filledNotional.Mul(decimal.NewFromFloat(cur.takerBps / 10_000))
	cur.Spend = cur.filledNotional.Add(cur.Fee)
	edge := "with no DeFi price to compare with"
	if cur.DefiPrice != nil {
		cur.EdgeBps = bpsOver(*cur.DefiPrice, cur.Spend.Div(cur.Qty))
		edge = fmt.Sprintf("%.0f bps %s DeFi after fees", math.Abs(cur.EdgeBps), map[bool]string{true: "over", false: "under"}[cur.EdgeBps < 0])
	}
	e.notePremiumLocked(cur.Spend.Div(cur.Qty))
	e.stats.TopUps++
	cur.check.Bought, cur.check.Decision = true, "bought on CeFi"
	e.ledger.MarkDirty() // read balances now, so the asks can use it
	e.finishTopUpLocked(cur, StageDone, fmt.Sprintf("bought %s %s at %s on CeFi, %s", cur.Qty, e.market.BaseSymbol, cur.Price.StringFixed(4), edge))
}
