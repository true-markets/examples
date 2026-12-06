package quoter

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// DeFi arb: someone's CeFi bid sits over what the asset costs on DeFi. Sell into it from what the
// book holds on CeFi, buy the same amount back on DeFi, and allocate that to CeFi. The position
// ends where it started, so the max position change doesn't hold it back; the edge is the bid over
// the DeFi price, less the CeFi taker fee and the DeFi fee.
//
// It asks for a DeFi quote only when one is likely to pay, like the top-up (topup.go), and shares
// its check interval (topUpCheckSecs), the quote budget every book shares (DefiBudget), and its
// one-at-a-time slot:
//
//  1. Free pre-check: the CeFi best bid is at least the threshold over the reference: arbMinEdgeBps
//     plus the CeFi taker fee plus the DeFi fee (as this book's last DeFi quote charged; nothing
//     until one has). DeFi usually trades close to the reference, so a bid nearer it can't pay.
//  2. The bid has stood at one price over the threshold for arbLingerSecs. Most such bids are
//     someone's stuck order and stay; one that flickers would be gone before the quote is back.
//  3. One quote, for the least of the bid's size (ours excluded), arbMaxUsd, the base free on
//     CeFi and the USDC free to pay with.
//  4. Sell on CeFi first, an IOC at the bid, only if the DeFi price clears it by arbMinEdgeBps
//     after both fees. CeFi is the leg that can vanish; a DeFi quote holds for a minute.
//  5. Buy back on DeFi what the IOC sold: the quote as it is when the IOC filled nearly all of it
//     (a few percent over leaves the book a little long, bought cheap), or a fresh quote for what
//     it did sell. If that can't be had at an edge, the book is left short and says so; a top-up
//     can buy it back.
//  6. From there it is a top-up: follow the DeFi order, count it, allocate it to CeFi.
//
// The reference guard still applies: a bid past maxRefGapBps halts the book, and the arb with it.
// A bid that far over the reference more likely means the reference is wrong.

// ArbTake is how the arb's CeFi sell shows in the trade journal; ArbBuyKind its DeFi buy.
const (
	ArbTake    TakeKind = "arb sell"
	ArbBuyKind          = "arb buy"
)

// StageSelling is an arb's CeFi IOC in flight.
const StageSelling = "selling on CeFi"

const (
	arbIOCWait = 15 * time.Second // give up waiting on the IOC's last drop copy after this
	// arbFullFill is how much of the quote the IOC must sell for the quote to be bought as it is.
	arbFullFill = 0.95
	// arbSpendBufferBps is how much more than the DeFi fee the quote spends over the size at the
	// reference, so it buys at least what the IOC sells and the IOC isn't cut a size step short.
	arbSpendBufferBps = 10
)

// arbState is one book's arb, guarded by the engine's lock.
type arbState struct {
	seenAt     time.Time       // when the best bid first stood over the threshold at seenBid
	seenBid    decimal.Decimal // the price it stood at
	defiFeeBps *float64        // the fee this book's last DeFi quote charged, in bps of its spend
	run        *arbRun         // from the CeFi IOC until it has finished
	last       *ArbCheck
}

// arbRun is an arb between its DeFi quote and the end of its CeFi IOC.
type arbRun struct {
	quote        DefiQuote
	listing      DefiListing
	cefiID       string
	bid          decimal.Decimal
	sentAt       time.Time
	sold         decimal.Decimal // filled so far, from the drop copy
	soldNotional decimal.Decimal
	check        *ArbCheck
}

// ArbCheck is the last DeFi quote the arb asked for, and what came of it.
type ArbCheck struct {
	Time      time.Time       `json:"time"`
	Bid       decimal.Decimal `json:"bid"`       // the CeFi bid it was measured against
	Qty       decimal.Decimal `json:"qty"`       // what the DeFi quote would buy
	DefiPrice decimal.Decimal `json:"defiPrice"` // all in; zero when the quote failed
	EdgeBps   *float64        `json:"edgeBps"`   // after both fees
	Sold      decimal.Decimal `json:"sold"`      // what the CeFi IOC sold
	Decision  string          `json:"decision"`  // what happened, or why not
}

// ArbView is the book's arb for the management screen.
type ArbView struct {
	Enabled   bool `json:"enabled"`
	Available bool `json:"available"` // a DeFi venue is set up
	// ThresholdBps is how far over the reference the CeFi bid must be: the arb edge, the CeFi
	// taker fee (TakerFeeBps) and the DeFi fee (DefiFeeBps, nil until a quote has shown it).
	ThresholdBps  float64          `json:"thresholdBps"`
	TakerFeeBps   float64          `json:"takerFeeBps"`
	DefiFeeBps    *float64         `json:"defiFeeBps"`
	BidOverRefBps *float64         `json:"bidOverRefBps"`
	Bid           *decimal.Decimal `json:"bid"`
	StoodSecs     *float64         `json:"stoodSecs"` // how long the bid has stood over the threshold
	LingerSecs    int              `json:"lingerSecs"`
	Qty           decimal.Decimal  `json:"qty"`   // what an arb now would sell
	Spend         decimal.Decimal  `json:"spend"` // and the DeFi quote it would ask for
	// Blocker is why no quote goes out now ("" means one would).
	Blocker     string     `json:"blocker"`
	NextCheckAt *time.Time `json:"nextCheckAt,omitempty"`
	Stage       string     `json:"stage,omitempty"` // selling on CeFi, while the IOC is out
	// Current is the arb's buy-back on DeFi, once the CeFi leg has sold.
	Current *TopUp    `json:"current,omitempty"`
	Last    *ArbCheck `json:"last,omitempty"`
}

// --- the decision ----------------------------------------------------------------------------------

type arbInput struct {
	Params      Params // in base units
	RefMid      decimal.Decimal
	BestBid     *decimal.Decimal
	BidQty      decimal.Decimal // at the best bid, ours excluded
	FreeBase    decimal.Decimal
	FreeQuote   decimal.Decimal
	TakerFeeBps float64
	DefiFeeBps  float64
}

type arbPlan struct {
	Bid   decimal.Decimal
	Qty   decimal.Decimal // base to sell on CeFi and buy back on DeFi
	Spend decimal.Decimal // the DeFi quote: qty at the reference price, plus the fee and a buffer
}

// arbThreshold is how far over the reference the CeFi bid must sit: the edge plus both fees.
func arbThreshold(p Params, takerFeeBps, defiFeeBps float64) float64 {
	return p.ArbMinEdgeBps + takerFeeBps + defiFeeBps
}

// planArb decides from what's free to know whether a DeFi quote is worth asking for: the bid over
// the reference against the threshold, and the size. The linger and the quote budget come after.
func planArb(in arbInput) (plan *arbPlan, bidOverRef *float64, blocker string) {
	p := in.Params
	if in.BestBid != nil && in.RefMid.IsPositive() {
		v := in.BestBid.Sub(in.RefMid).Div(in.RefMid).Mul(tenK).InexactFloat64()
		bidOverRef = &v
	}
	need := arbThreshold(p, in.TakerFeeBps, in.DefiFeeBps)
	switch {
	case in.BestBid == nil || !in.BidQty.IsPositive():
		return nil, bidOverRef, "no CeFi bid but ours"
	case !in.RefMid.IsPositive():
		return nil, bidOverRef, "no reference price"
	case *bidOverRef < need:
		return nil, bidOverRef, fmt.Sprintf("CeFi bid %.0f bps over the reference; needs %.0f", *bidOverRef, need)
	case !p.ArbMaxUsd.IsPositive():
		return nil, bidOverRef, "max arb size is 0"
	}
	bid := *in.BestBid
	// The quote spends a little over qty at the reference, for the DeFi fee and a buffer, so what
	// it buys covers what the IOC sells.
	perUnit := in.RefMid.Mul(decimal.NewFromFloat(1 + (in.DefiFeeBps+arbSpendBufferBps)/10_000))
	qty := decimal.Min(in.BidQty, p.ArbMaxUsd.Div(bid), in.FreeBase, in.FreeQuote.Div(perUnit))
	qty = formatSize(bid, qty, IncrementsFor(bid))
	spend := qty.Mul(perUnit).Round(2)
	switch {
	case !in.FreeBase.IsPositive():
		return nil, bidOverRef, "no base free on CeFi to sell"
	case in.FreeQuote.LessThan(decimal.NewFromInt(minTopUpSpend)):
		return nil, bidOverRef, "no free USDC to buy back with"
	case !qty.IsPositive() || spend.LessThan(decimal.NewFromInt(minTopUpSpend)):
		return nil, bidOverRef, "arb would be under $1"
	}
	return &arbPlan{Bid: bid, Qty: qty, Spend: spend}, bidOverRef, ""
}

// arbEdge is what selling at bid and buying back at defiPrice (all in) keeps, in bps of the DeFi
// price, after the CeFi taker fee.
func arbEdge(bid, defiPrice decimal.Decimal, takerFeeBps float64) float64 {
	if !defiPrice.IsPositive() {
		return 0
	}
	net := bid.Mul(decimal.NewFromFloat(1 - takerFeeBps/10_000))
	return net.Sub(defiPrice).Div(defiPrice).Mul(tenK).InexactFloat64()
}

// judgeArbQuote decides on a DeFi quote against the bid: go, or why not.
func judgeArbQuote(q DefiQuote, bid decimal.Decimal, p Params, takerFeeBps float64) (edge *float64, reason string) {
	price := q.Price()
	if price.IsPositive() && bid.IsPositive() {
		v := arbEdge(bid, price, takerFeeBps)
		edge = &v
	}
	switch {
	case !q.Executable:
		return edge, "the gateway returned a quote it can't execute"
	case len(q.Issues) > 0:
		return edge, "the gateway flagged the quote: " + strings.Join(q.Issues, "; ")
	case !price.IsPositive():
		return edge, "the quote buys nothing"
	case !bid.IsPositive():
		return edge, "the CeFi bid is gone"
	case *edge < p.ArbMinEdgeBps:
		return edge, fmt.Sprintf("DeFi %s against the CeFi bid %s keeps %.0f bps after fees; needs %.0f", price.StringFixed(4), bid, *edge, p.ArbMinEdgeBps)
	}
	return edge, ""
}

// --- the loop ---------------------------------------------------------------------------------------

// arbInputLocked gathers what planArb needs.
func (e *Engine) arbInputLocked() arbInput {
	in := arbInput{BestBid: e.bestBid, FreeBase: e.ledger.Free(e.market.BaseAssetID), FreeQuote: e.ledger.Free(e.market.QuoteAssetID)}
	if e.ref != nil {
		in.RefMid = e.ref.Mid
	}
	in.Params = e.params.InBase(in.RefMid)
	in.TakerFeeBps = e.feesLocked(e.params).TakerBps
	if e.arb.defiFeeBps != nil {
		in.DefiFeeBps = *e.arb.defiFeeBps
	}
	in.BidQty = e.externalBidLocked()
	return in
}

// externalBidLocked is what other people show at the best bid: our own quotes there aren't
// liquidity an IOC can take.
func (e *Engine) externalBidLocked() decimal.Decimal {
	if e.bestBid == nil {
		return decimal.Zero
	}
	qty := e.bestBidQty
	for _, o := range e.book.Snapshot() {
		if !o.Take && o.Side == Buy && o.EffectivePrice().Equal(*e.bestBid) {
			qty = qty.Sub(o.EffectiveLeaves())
		}
	}
	return decimal.Max(qty, decimal.Zero)
}

// arbBlockerLocked is what holds the arb back before planning: off, no DeFi, the book, a top-up or
// an arb already in progress.
func (e *Engine) arbBlockerLocked() string {
	switch {
	case e.defi == nil:
		return "no DeFi venue: needs an API key (or paper mode)"
	case !e.params.Arb:
		return "off"
	case e.arb.run != nil:
		return "an arb is selling on CeFi"
	case e.topUp.current != nil:
		return "a DeFi " + e.topUp.current.label() + " is in progress"
	case e.topUp.listing == nil && e.topUp.listingErr != "":
		return e.topUp.listingErr
	}
	if halt, _ := e.haltReasonLocked(); halt != "" {
		return "book not quoting: " + halt
	}
	for _, o := range e.book.Snapshot() {
		if o.Take {
			return "a take is in flight"
		}
	}
	return ""
}

// lingerLocked keeps the clock on how long the best bid has stood over the threshold at one price,
// and says how long that is (zero when it isn't).
func (e *Engine) lingerLocked(over bool) time.Duration {
	st := &e.arb
	if !over || e.bestBid == nil {
		st.seenAt, st.seenBid = time.Time{}, decimal.Zero
		return 0
	}
	if st.seenAt.IsZero() || !st.seenBid.Equal(*e.bestBid) {
		st.seenAt, st.seenBid = time.Now(), *e.bestBid
	}
	return time.Since(st.seenAt)
}

// stepArb runs from the top-up loop, once a second, when no top-up holds the slot.
func (e *Engine) stepArb(ctx context.Context) {
	e.mu.Lock()
	run := e.arb.run
	e.mu.Unlock()
	if run != nil {
		e.followArbSell(ctx, run)
		return
	}
	e.checkArb(ctx)
}

func (e *Engine) checkArb(ctx context.Context) {
	e.mu.Lock()
	if e.defi == nil || !e.params.Arb {
		e.lingerLocked(false)
		e.mu.Unlock()
		return
	}
	e.ensureListingLocked(ctx)
	st := &e.arb
	in := e.arbInputLocked()
	plan, _, blocker := planArb(in)
	stood := e.lingerLocked(plan != nil)
	if blocker != "" || e.arbBlockerLocked() != "" || e.topUp.listing == nil ||
		stood < time.Duration(e.params.ArbLingerSecs)*time.Second ||
		time.Since(e.topUp.lastQuote) < time.Duration(e.params.TopUpCheckSecs)*time.Second {
		e.mu.Unlock()
		return
	}
	if ok, _ := e.defiBudget.Take(); !ok {
		e.mu.Unlock()
		return
	}
	e.topUp.lastQuote = time.Now()
	spend := e.ledger.SetAside(e.market.QuoteAssetID, plan.Spend)
	e.topUp.aside = spend
	listing := *e.topUp.listing
	e.stats.ArbQuotes++
	e.mu.Unlock()

	q, err := e.defi.QuoteBuy(ctx, listing, spend)

	e.mu.Lock()
	check := &ArbCheck{Time: time.Now()}
	st.last = check
	if err != nil {
		e.releaseAsideLocked()
		check.Decision = "quote failed: " + err.Error()
		if isRateLimitErr(err) {
			d := e.defiBudget.Limited()
			e.eventLocked("warn", fmt.Sprintf("DeFi quote rate limited (%v); every book's DeFi checks wait %s", err, d))
		} else {
			e.eventLocked("warn", "DeFi arb: "+check.Decision)
		}
		e.mu.Unlock()
		return
	}
	if q.Spend.IsPositive() {
		fee := q.Fee.Div(q.Spend).Mul(tenK).InexactFloat64()
		st.defiFeeBps = &fee
	}
	// Measured against the bid now, not when the quote was asked for.
	in = e.arbInputLocked()
	if in.BestBid != nil {
		check.Bid = *in.BestBid
	}
	check.Qty, check.DefiPrice = q.Receive, q.Price()
	edge, reason := judgeArbQuote(q, check.Bid, in.Params, in.TakerFeeBps)
	check.EdgeBps = edge
	// No more than planned (the max arb size), nor than the quote buys back.
	qty := formatSize(check.Bid, decimal.Min(q.Receive, plan.Qty, in.BidQty, in.FreeBase), IncrementsFor(check.Bid))
	if reason == "" && !qty.IsPositive() {
		reason = "nothing left to sell into at the bid"
	}
	if reason != "" {
		e.releaseAsideLocked()
		check.Decision = reason
		e.eventLocked("info", "DeFi arb: not trading: "+reason)
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	// Sell first: the bid is the leg that can vanish.
	if !e.pacer.Take() {
		e.mu.Lock()
		e.releaseAsideLocked()
		check.Decision = "rate limited on CeFi; the quote is left unexecuted"
		e.mu.Unlock()
		return
	}
	var o *Order
	e.ledger.Reserve(e.book, e.market.BaseAssetID, decimal.Zero, func(room decimal.Decimal) {
		if n := fit(Sell, check.Bid, qty, decimal.Zero, room); n.IsPositive() {
			o = e.book.BeginTake(Sell, check.Bid, n, ArbTake)
		}
	})
	e.mu.Lock()
	if o == nil {
		e.releaseAsideLocked()
		check.Decision = "no base free to sell when it came to it"
		e.mu.Unlock()
		return
	}
	e.arb.run = &arbRun{quote: q, listing: listing, cefiID: o.ExternalID, bid: check.Bid, sentAt: time.Now(), check: check}
	e.stats.Takes++
	check.Decision = "selling on CeFi"
	e.eventLocked("take", fmt.Sprintf("DeFi arb: SELL %s %s @ %s on CeFi, to buy back on DeFi at %s (%.0f bps after fees)",
		o.Qty, e.market.BaseSymbol, o.Price, check.DefiPrice.StringFixed(4), *edge))
	e.mu.Unlock()
	id, err := e.tx.Create(ctx, o)
	if err == nil && id != "" {
		e.book.SetOrderID(o.ExternalID, id)
	}
	e.after(Step{Kind: Create, Side: Sell, Level: TakeLevel, Price: o.Price, Qty: o.Qty}, o.ExternalID, err)
}

// ensureListingLocked finds the DeFi listing once (and again a minute after a failure). It drops
// the lock while it asks.
func (e *Engine) ensureListingLocked(ctx context.Context) {
	st := &e.topUp
	if st.listing != nil || time.Since(st.listingAt) <= listingRetry {
		return
	}
	st.listingAt = time.Now()
	e.mu.Unlock()
	l, err := e.defi.Listing(ctx, e.market)
	e.mu.Lock()
	if err != nil {
		st.listingErr = "no DeFi listing: " + err.Error()
	} else {
		st.listing, st.listingErr = &l, ""
	}
}

// arbHalfwayLocked reports an arb part way through: its CeFi leg has moved the position and its
// DeFi leg hasn't yet put it back. Takes wait, or the profit taker would close a short that the
// buy-back is about to close.
func (e *Engine) arbHalfwayLocked() bool {
	cur := e.topUp.current
	return e.arb.run != nil || (cur != nil && cur.Kind == ArbBuyKind && cur.Stage == StageBuying)
}

// arbFillLocked counts a fill of the arb's IOC toward what it has to buy back.
func (e *Engine) arbFillLocked(f Fill) {
	if r := e.arb.run; r != nil && f.ExternalID == r.cefiID {
		r.sold = r.sold.Add(f.Qty)
		r.soldNotional = r.soldNotional.Add(f.Qty.Mul(f.Price))
	}
}

// followArbSell waits for the IOC to finish, then buys back on DeFi what it sold.
func (e *Engine) followArbSell(ctx context.Context, r *arbRun) {
	e.mu.Lock()
	if _, live := e.book.Get(r.cefiID); live && time.Since(r.sentAt) < arbIOCWait {
		e.mu.Unlock()
		return
	}
	e.arb.run = nil
	check := r.check
	check.Sold = r.sold
	if !r.sold.IsPositive() {
		e.releaseAsideLocked()
		check.Decision = "the bid was gone: the IOC sold nothing, and the DeFi quote is left unexecuted"
		e.eventLocked("info", "DeFi arb: "+check.Decision)
		e.mu.Unlock()
		return
	}
	bid := r.soldNotional.Div(r.sold) // what it really sold at
	takerFee := e.feesLocked(e.params).TakerBps
	p := e.params
	e.mu.Unlock()

	q := r.quote
	if r.sold.LessThan(q.Receive.Mul(decimal.NewFromFloat(arbFullFill))) {
		// Sold less than the quote buys: ask again for what it did sell.
		fresh, why := e.requoteArb(ctx, r, bid, p, takerFee)
		if why != "" {
			e.mu.Lock()
			e.releaseAsideLocked()
			check.Decision = fmt.Sprintf("sold %s on CeFi but didn't buy it back: %s. The book is %s short until a top-up or the ladder buys it", r.sold, why, r.sold)
			e.eventLocked("warn", "DeFi arb: "+check.Decision)
			e.mu.Unlock()
			return
		}
		q = fresh
	}

	e.mu.Lock()
	cur := &TopUp{
		Kind: ArbBuyKind, OrderID: q.OrderID, Stage: StageBuying, StartedAt: time.Now(), checkedAt: time.Now(),
		Spend: q.Spend, Qty: q.Receive, Fee: q.Fee, CefiAsk: bid, EdgeBps: arbEdge(bid, q.Price(), takerFee),
	}
	cur.Price = cur.priceBeforeFee()
	e.topUp.current = cur
	e.mu.Unlock()

	err := e.defi.Execute(ctx, q)

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.releaseAsideLocked()
		check.Decision = fmt.Sprintf("sold %s on CeFi but the DeFi buy didn't execute: %v", r.sold, err)
		e.finishTopUpLocked(cur, StageFailed, check.Decision)
		return
	}
	e.stats.Arbs++
	check.Decision = fmt.Sprintf("sold %s at %s on CeFi; buying %s back on DeFi", r.sold, bid.StringFixed(4), cur.Qty.StringFixed(6))
	e.eventLocked("take", fmt.Sprintf("DeFi arb: buying %s %s for %s %s on %s, %.0f bps after fees",
		cur.Qty.StringFixed(6), e.market.BaseSymbol, cur.Spend.StringFixed(2), QuoteUnit(e.market.QuoteSymbol), chainName(r.listing), cur.EdgeBps))
}

// requoteArb asks for a DeFi quote for what the IOC sold, and judges it against what it sold at.
// It needs the quote budget but not the check interval: the short is already there.
func (e *Engine) requoteArb(ctx context.Context, r *arbRun, bid decimal.Decimal, p Params, takerFee float64) (DefiQuote, string) {
	if ok, _ := e.defiBudget.Take(); !ok {
		return DefiQuote{}, "no DeFi quote left in the budget"
	}
	e.mu.Lock()
	e.topUp.lastQuote = time.Now()
	e.stats.ArbQuotes++
	e.mu.Unlock()
	spend := r.sold.Mul(r.quote.Price()).Round(2)
	q, err := e.defi.QuoteBuy(ctx, r.listing, spend)
	if err != nil {
		if isRateLimitErr(err) {
			e.mu.Lock()
			e.defiBudget.Limited()
			e.mu.Unlock()
		}
		return DefiQuote{}, "the DeFi quote failed: " + err.Error()
	}
	if _, why := judgeArbQuote(q, bid, p, takerFee); why != "" {
		return DefiQuote{}, why
	}
	return q, ""
}

// arbViewLocked is the book's arb for the management screen.
func (e *Engine) arbViewLocked() *ArbView {
	st := &e.arb
	in := e.arbInputLocked()
	v := &ArbView{
		Enabled: e.params.Arb, Available: e.defi != nil, LingerSecs: e.params.ArbLingerSecs,
		TakerFeeBps: in.TakerFeeBps, Bid: e.bestBid,
		ThresholdBps: arbThreshold(in.Params, in.TakerFeeBps, in.DefiFeeBps),
	}
	// Copies: the arb goes on writing to its own after the lock is let go.
	if st.last != nil {
		c := *st.last
		v.Last = &c
	}
	if st.defiFeeBps != nil {
		f := *st.defiFeeBps
		v.DefiFeeBps = &f
	}
	if st.run != nil {
		v.Stage = StageSelling
	}
	if cur := e.topUp.current; cur != nil && cur.Kind == ArbBuyKind {
		c := *cur
		v.Current = &c
	}
	plan, bidOverRef, blocker := planArb(in)
	v.BidOverRefBps = bidOverRef
	if plan != nil {
		v.Qty, v.Spend = plan.Qty, plan.Spend
		if !st.seenAt.IsZero() {
			s := time.Since(st.seenAt).Seconds()
			v.StoodSecs = &s
		}
	}
	if b := e.arbBlockerLocked(); b != "" {
		blocker = b
	} else if blocker == "" && e.topUp.listing == nil {
		blocker = "looking up the DeFi listing"
	}
	if blocker == "" {
		linger := float64(e.params.ArbLingerSecs)
		next := e.topUp.lastQuote.Add(time.Duration(e.params.TopUpCheckSecs) * time.Second)
		budget := e.defiBudget.Status()
		switch {
		case v.StoodSecs == nil || *v.StoodSecs < linger:
			stood := 0.0
			if v.StoodSecs != nil {
				stood = *v.StoodSecs
			}
			blocker = fmt.Sprintf("bid has stood %.0fs of %.0fs", stood, linger)
		case time.Now().Before(next):
			v.NextCheckAt = &next
			blocker = fmt.Sprintf("next DeFi check in %ds", int(time.Until(next).Seconds()+0.999))
		case budget.PausedMs > 0:
			blocker = fmt.Sprintf("DeFi quotes rate limited (%s)", (time.Duration(budget.PausedMs) * time.Millisecond).Round(time.Second))
		case budget.PerMin <= 0:
			blocker = "DeFi quotes per minute is 0 (quoter settings)"
		case budget.UsedMin >= budget.PerMin:
			blocker = "DeFi quote budget used up this minute"
		}
	}
	v.Blocker = blocker
	return v
}
