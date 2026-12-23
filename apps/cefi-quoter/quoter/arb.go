package quoter

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// DeFi arb: the CeFi book is far enough from what the asset trades at on DeFi to trade one against
// the other. It runs both ways:
//
//   - Sell: someone's CeFi bid sits over the DeFi price. Sell into it from what the book holds on
//     CeFi, buy the same amount back on DeFi, and allocate that to CeFi.
//   - Buy: someone's CeFi ask sits under the DeFi price. Lift it, sell the same amount on DeFi (the
//     gateway frees it from CeFi to pay), and allocate the USDC that brings to CeFi.
//
// Either way the position ends where it started, so the max position change doesn't hold it back,
// and the edge is the gap between the two prices less the CeFi taker fee and the DeFi fee.
//
// It asks for a DeFi quote only when one is likely to pay, like the top-up (topup.go). It has its
// own check interval (arbCheckSecs), and shares with the top-up the quote budget every book shares
// (DefiBudget) and its one-at-a-time slot:
//
//  1. Free pre-check: the CeFi best bid is over the reference, or the best ask under it, by at
//     least the threshold: arbMinEdgeBps plus the CeFi taker fee plus the DeFi fee (as this book's
//     last DeFi quote charged; nothing until one has). DeFi usually trades close to the reference,
//     so a price nearer it can't pay.
//  2. That price has stood over the threshold for arbLingerSecs. Most such prices are someone's
//     stuck order and stay; one that flickers would be gone before the quote is back.
//  3. One quote, for the least of the order's size (ours excluded), arbMaxUsd, and what's free:
//     the base on CeFi and the USDC to buy back with (sell), or the USDC on CeFi to lift with and
//     the base the DeFi sale draws on (buy). A sell counts the base the book's own asks hold too:
//     a bid just under our ask is when the ladder holds the base it needs.
//  3a. A sell that needs base our asks hold takes the book's asks down first (the ladder leaves
//     them down meanwhile) and sends the IOC once the cancels have freed it, within arbFreeWait.
//     If the bid leaves meanwhile, it doesn't trade; if not enough came free, it sells what did.
//  4. The CeFi leg first, an IOC at that price, only if the DeFi price clears it by arbMinEdgeBps
//     after both fees. CeFi is the leg that can vanish; a DeFi quote holds for a minute.
//  5. The DeFi leg for what the IOC filled: the quote as it is when the IOC filled nearly all of
//     it, or a fresh quote for what it did fill. If that can't be had at an edge, the book is left
//     with the position and says so; a top-up or the ladder can close it.
//  6. From there it runs as a top-up does: follow the DeFi order, count it, allocate what it brought
//     (the asset for a buy-back, USDC for a sale) to CeFi.
//
// The reference guard still applies: a price past maxRefGapBps halts the book, and the arb with it.
// A price that far from the reference more likely means the reference is wrong.

// How the arb's legs show in the trade journal: the CeFi IOC as a take (ArbTake when it sells
// into a bid, ArbBuyTake when it lifts an ask), the DeFi leg as ArbDefiBuyKind or ArbDefiSellKind.
const (
	ArbTake         TakeKind = "arb sell"
	ArbBuyTake      TakeKind = "arb buy"
	ArbDefiBuyKind           = "arb defi buy"
	ArbDefiSellKind          = "arb defi sell"
)

// The arb's CeFi IOC in flight, and its DeFi sale settling.
const (
	StageSelling       = "selling on CeFi"
	StageBuyingCefi    = "buying on CeFi"
	StageSellingOnDefi = "selling on DeFi"
	StageFreeingBase   = "taking our asks down to free the base"
)

const (
	arbIOCWait = 15 * time.Second // give up waiting on the IOC's last drop copy after this
	// arbFullFill is how much of the quote the IOC must fill for the quote to be taken as it is.
	arbFullFill = 0.95
	// arbSpendBufferBps is how much more than the DeFi fee a buy-back spends over the size at the
	// reference, so it buys at least what the IOC sells and the IOC isn't cut a size step short.
	arbSpendBufferBps = 10
	// arbFreeWait is how long a sell arb waits for our asks' cancels to free the base it needs.
	arbFreeWait = 5 * time.Second
)

// arbState is one book's arb, guarded by the engine's lock.
type arbState struct {
	seen       map[Side]arbSeen // when each side's best price first stood over the threshold
	defiFeeBps *float64         // the fee this book's last DeFi quote charged, in bps of its notional
	run        *arbRun          // from the CeFi IOC until it has finished
	freeing    *arbFreeing      // a sell waiting for our asks' cancels, before its IOC
	lastQuote  time.Time        // this book's last arb DeFi quote, for arbCheckSecs
	force      bool             // check now: the next step quotes without the pre-check, linger or interval
	last       *ArbCheck
}

type arbSeen struct {
	at    time.Time
	price decimal.Decimal
}

// arbRun is an arb between its DeFi quote and the end of its CeFi IOC.
type arbRun struct {
	side           Side // the CeFi leg's
	quote          DefiQuote
	listing        DefiListing
	cefiID         string
	price          decimal.Decimal
	sentAt         time.Time
	filled         decimal.Decimal // so far, from the drop copy
	filledNotional decimal.Decimal
	check          *ArbCheck
}

// arbFreeing is a sell arb, quoted and judged, waiting for the base our own asks held. While it's
// set the ladder keeps the book's asks down.
type arbFreeing struct {
	quote   DefiQuote
	listing DefiListing
	price   decimal.Decimal // the bid it sells into
	qty     decimal.Decimal // what the IOC is to sell
	check   *ArbCheck
	since   time.Time
}

// ArbCheck is the last DeFi quote the arb asked for, and what came of it.
type ArbCheck struct {
	Time      time.Time       `json:"time"`
	Side      Side            `json:"side"`      // the CeFi leg: SELL into a bid, BUY an ask
	CefiPrice decimal.Decimal `json:"cefiPrice"` // the CeFi bid or ask it was measured against
	Qty       decimal.Decimal `json:"qty"`       // what the DeFi quote would buy or sell
	DefiPrice decimal.Decimal `json:"defiPrice"` // all in; zero when the quote failed
	EdgeBps   *float64        `json:"edgeBps"`   // after both fees
	Filled    decimal.Decimal `json:"filled"`    // what the CeFi IOC filled
	Decision  string          `json:"decision"`  // what happened, or why not
}

// ArbSideView is one way the arb could trade, for the management screen.
type ArbSideView struct {
	// Price is the CeFi best bid (sell) or ask (buy); GapBps how far it sits past the reference
	// toward an arb: the bid over it, the ask under it.
	Price     *decimal.Decimal `json:"price"`
	GapBps    *float64         `json:"gapBps"`
	StoodSecs *float64         `json:"stoodSecs"` // how long it has stood over the threshold
	Qty       decimal.Decimal  `json:"qty"`       // what an arb now would trade
	Usd       decimal.Decimal  `json:"usd"`       // the DeFi quote it would ask for (sell), or what the CeFi buy costs (buy)
	Blocker   string           `json:"blocker"`   // what stops this side, before the linger
}

// ArbView is the book's arb for the management screen.
type ArbView struct {
	Enabled   bool `json:"enabled"`
	Available bool `json:"available"` // a DeFi venue is set up
	// ThresholdBps is how far past the reference a CeFi price must be: the arb edge, the CeFi
	// taker fee (TakerFeeBps) and the DeFi fee (DefiFeeBps, nil until a quote has shown it).
	ThresholdBps float64     `json:"thresholdBps"`
	TakerFeeBps  float64     `json:"takerFeeBps"`
	DefiFeeBps   *float64    `json:"defiFeeBps"`
	LingerSecs   int         `json:"lingerSecs"`
	Sell         ArbSideView `json:"sell"`
	Buy          ArbSideView `json:"buy"`
	// Near is the side nearer to an arb, which Blocker is about: why no quote goes out now ("" means
	// one would).
	Near        Side       `json:"near"`
	Blocker     string     `json:"blocker"`
	NextCheckAt *time.Time `json:"nextCheckAt,omitempty"`
	Stage       string     `json:"stage,omitempty"` // the CeFi IOC in flight
	// Current is the arb's DeFi leg, once the CeFi leg has filled.
	Current *TopUp    `json:"current,omitempty"`
	Last    *ArbCheck `json:"last,omitempty"`
}

// --- the decision ----------------------------------------------------------------------------------

type arbInput struct {
	Params      Params // in base units
	RefMid      decimal.Decimal
	BestBid     *decimal.Decimal
	BidQty      decimal.Decimal // at the best bid, ours excluded
	BestAsk     *decimal.Decimal
	AskQty      decimal.Decimal // at the best ask, ours excluded
	FreeBase    decimal.Decimal
	FreeQuote   decimal.Decimal
	OurAskBase  decimal.Decimal // the base this book's own asks hold: a sell takes them down to use it
	Force       bool            // check now: no threshold on the CeFi price; the quote still has to pay
	TakerFeeBps float64
	DefiFeeBps  float64
}

type arbPlan struct {
	Side  Side
	Price decimal.Decimal // the CeFi bid or ask
	Qty   decimal.Decimal // base the IOC trades, and the DeFi leg the other way
	// For a sell, the USDC the buy-back spends (qty at the reference, plus the fee and a buffer);
	// for a buy, what the CeFi buy costs.
	Usd decimal.Decimal
}

// arbThreshold is how far past the reference the CeFi price must sit: the edge plus both fees.
func arbThreshold(p Params, takerFeeBps, defiFeeBps float64) float64 {
	return p.ArbMinEdgeBps + takerFeeBps + defiFeeBps
}

// planArb decides from what's free to know whether a DeFi quote is worth asking for on one side:
// the CeFi price past the reference against the threshold, and the size. The linger and the quote
// budget come after.
func planArb(in arbInput, side Side) (plan *arbPlan, gap *float64, blocker string) {
	p := in.Params
	px, avail, word, past := in.BestBid, in.BidQty, "bid", "over"
	if side == Buy {
		px, avail, word, past = in.BestAsk, in.AskQty, "ask", "under"
	}
	if px != nil && in.RefMid.IsPositive() {
		v := px.Sub(in.RefMid).Div(in.RefMid).Mul(tenK).InexactFloat64()
		if side == Buy {
			v = -v
		}
		gap = &v
	}
	need := arbThreshold(p, in.TakerFeeBps, in.DefiFeeBps)
	switch {
	case px == nil || !avail.IsPositive():
		return nil, gap, fmt.Sprintf("no CeFi %s but ours", word)
	case !in.RefMid.IsPositive():
		return nil, gap, "no reference price"
	case !in.Force && *gap < need:
		return nil, gap, fmt.Sprintf("CeFi %s %.0f bps %s the reference; needs %.0f", word, *gap, past, need)
	case !p.ArbMaxUsd.IsPositive():
		return nil, gap, "max arb size is 0"
	}
	price := *px
	if side == Sell {
		// The buy-back spends a little over qty at the reference, for the DeFi fee and a buffer, so
		// what it buys covers what the IOC sells.
		perUnit := in.RefMid.Mul(decimal.NewFromFloat(1 + (in.DefiFeeBps+arbSpendBufferBps)/10_000))
		base := in.FreeBase.Add(in.OurAskBase)
		// What it can sell, and the IOC for it: sized up to the $1 minimum when that's less (the
		// IOC fills what's there), with a buy-back of at least $1 too.
		fill := decimal.Min(avail, p.ArbMaxUsd.Div(price), base, in.FreeQuote.Div(perUnit))
		qty := SizeUpToMin(price, fill)
		lot := IncrementsFor(price).Lot
		spend := decimal.Max(fill.Div(lot).Floor().Mul(lot).Mul(perUnit), minSpend).Round(2)
		switch {
		case !base.IsPositive():
			return nil, gap, "no base on CeFi to sell"
		case in.FreeQuote.LessThan(minSpend):
			return nil, gap, "no free USDC to buy back with"
		case !qty.IsPositive():
			return nil, gap, "nothing to sell"
		case qty.GreaterThan(base):
			return nil, gap, fmt.Sprintf("the $1 minimum is %s, more than the %s on CeFi", qty, base)
		case spend.GreaterThan(in.FreeQuote):
			return nil, gap, "not $1 free to buy back with"
		}
		return &arbPlan{Side: Sell, Price: price, Qty: qty, Usd: spend}, gap, ""
	}
	// Lifting the ask pays the taker fee on top. The DeFi sale draws on the base the book holds
	// (the gateway frees it from CeFi), which the IOC puts back.
	perUnit := price.Mul(decimal.NewFromFloat(1 + in.TakerFeeBps/10_000))
	// What it can buy, and the IOC for it: sized up to the $1 minimum when that's less (the IOC
	// fills what's there). The DeFi sale is the same size, so $1 at least too.
	fill := decimal.Min(avail, p.ArbMaxUsd.Div(price), in.FreeQuote.Div(perUnit), in.FreeBase)
	qty := SizeUpToMin(price, fill)
	cost := qty.Mul(price).Round(2)
	switch {
	case in.FreeQuote.LessThan(minSpend):
		return nil, gap, "no free USDC on CeFi to buy with"
	case !in.FreeBase.IsPositive():
		return nil, gap, "no base free for the DeFi sale to draw on"
	case !qty.IsPositive():
		return nil, gap, "nothing to buy"
	case qty.Mul(perUnit).GreaterThan(in.FreeQuote):
		return nil, gap, "not $1 free on CeFi to buy with"
	case qty.GreaterThan(in.FreeBase):
		return nil, gap, fmt.Sprintf("the $1 minimum DeFi sale is %s, more than the %s free", qty, in.FreeBase)
	}
	return &arbPlan{Side: Buy, Price: price, Qty: qty, Usd: cost}, gap, ""
}

// pickArbPlan is check now's side: of the sides it could size, the one further past the reference
// toward an arb. With neither, it says why for the nearer side.
func pickArbPlan(in arbInput) (*arbPlan, string) {
	var best *arbPlan
	var bestGap *float64
	why, whyGap := "", (*float64)(nil)
	for _, side := range []Side{Sell, Buy} {
		pl, gap, blocker := planArb(in, side)
		further := func(than *float64) bool { return than == nil || (gap != nil && *gap > *than) }
		if pl != nil && (best == nil || further(bestGap)) {
			best, bestGap = pl, gap
		}
		if pl == nil && (why == "" || further(whyGap)) {
			why, whyGap = blocker, gap
		}
	}
	return best, why
}

// arbEdge is what the two legs keep, in bps, after the CeFi taker fee: selling at the CeFi bid and
// buying back at the DeFi price (all in), or buying at the CeFi ask and selling at the DeFi price.
func arbEdge(side Side, cefi, defiPrice decimal.Decimal, takerFeeBps float64) float64 {
	if !defiPrice.IsPositive() || !cefi.IsPositive() {
		return 0
	}
	if side == Sell {
		net := cefi.Mul(decimal.NewFromFloat(1 - takerFeeBps/10_000))
		return net.Sub(defiPrice).Div(defiPrice).Mul(tenK).InexactFloat64()
	}
	cost := cefi.Mul(decimal.NewFromFloat(1 + takerFeeBps/10_000))
	return defiPrice.Sub(cost).Div(cost).Mul(tenK).InexactFloat64()
}

// judgeArbQuote decides on a DeFi quote against the CeFi price: go, or why not.
func judgeArbQuote(side Side, q DefiQuote, cefi decimal.Decimal, p Params, takerFeeBps float64) (edge *float64, reason string) {
	price := q.Price()
	if price.IsPositive() && cefi.IsPositive() {
		v := arbEdge(side, cefi, price, takerFeeBps)
		edge = &v
	}
	word := "bid"
	if side == Buy {
		word = "ask"
	}
	switch {
	case !q.Executable:
		return edge, "the gateway returned a quote it can't execute"
	case len(q.Issues) > 0:
		return edge, "the gateway flagged the quote: " + strings.Join(q.Issues, "; ")
	case !price.IsPositive():
		return edge, "the quote trades nothing"
	case !cefi.IsPositive():
		return edge, "the CeFi " + word + " is gone"
	case *edge < p.ArbMinEdgeBps:
		return edge, fmt.Sprintf("DeFi %s against the CeFi %s %s keeps %.0f bps after fees; needs %.0f", price.StringFixed(4), word, cefi, *edge, p.ArbMinEdgeBps)
	}
	return edge, ""
}

// --- the loop ---------------------------------------------------------------------------------------

// arbInputLocked gathers what planArb needs.
func (e *Engine) arbInputLocked() arbInput {
	in := arbInput{
		BestBid: e.bestBid, BestAsk: e.bestAsk,
		FreeBase: e.ledger.Free(e.market.BaseAssetID), FreeQuote: e.ledger.Free(e.market.QuoteAssetID),
	}
	_, in.OurAskBase = e.book.Holds()
	if e.ref != nil {
		in.RefMid = e.ref.Mid
	}
	in.Params = e.params.InBase(in.RefMid)
	in.TakerFeeBps = e.feesLocked(e.params).TakerBps
	if e.arb.defiFeeBps != nil {
		in.DefiFeeBps = *e.arb.defiFeeBps
	}
	in.BidQty, in.AskQty = e.externalLocked(Buy), e.externalLocked(Sell)
	return in
}

// externalLocked is what other people show at the best price on one side of the book (Buy: the
// bid): our own quotes there aren't liquidity an IOC can take.
func (e *Engine) externalLocked(side Side) decimal.Decimal {
	px, qty := e.bestBid, e.bestBidQty
	if side == Sell {
		px, qty = e.bestAsk, e.bestAskQty
	}
	if px == nil {
		return decimal.Zero
	}
	for _, o := range e.book.Snapshot() {
		if !o.Take && o.Side == side && o.EffectivePrice().Equal(*px) {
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
		return "an arb is " + arbStage(e.arb.run.side)
	case e.arb.freeing != nil:
		return "an arb is " + StageFreeingBase
	case e.topUp.current != nil:
		return "a " + e.topUp.current.name() + " is in progress"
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

func arbStage(side Side) string {
	if side == Buy {
		return StageBuyingCefi
	}
	return StageSelling
}

// lingerLocked keeps the clock on how long one side's best price has stood over the threshold at
// one price, and says how long that is (zero when it isn't).
func (e *Engine) lingerLocked(side Side, over bool) time.Duration {
	st := &e.arb
	if st.seen == nil {
		st.seen = map[Side]arbSeen{}
	}
	px := e.bestBid
	if side == Buy {
		px = e.bestAsk
	}
	if !over || px == nil {
		delete(st.seen, side)
		return 0
	}
	s, ok := st.seen[side]
	if !ok || !s.price.Equal(*px) {
		s = arbSeen{at: time.Now(), price: *px}
		st.seen[side] = s
	}
	return time.Since(s.at)
}

// stoodLocked is how long one side has stood, without moving the clock: nil when it isn't over.
func (e *Engine) stoodLocked(side Side) *float64 {
	s, ok := e.arb.seen[side]
	if !ok {
		return nil
	}
	v := time.Since(s.at).Seconds()
	return &v
}

// stepArb runs from the top-up loop, once a second, when no top-up holds the slot.
func (e *Engine) stepArb(ctx context.Context) {
	e.mu.Lock()
	run, freeing := e.arb.run, e.arb.freeing != nil
	e.mu.Unlock()
	switch {
	case run != nil:
		e.followArbIOC(ctx, run)
	case freeing:
		e.continueArbFreeing(ctx)
	default:
		e.checkArb(ctx)
	}
}

func (e *Engine) checkArb(ctx context.Context) {
	e.mu.Lock()
	if e.defi == nil || !e.params.Arb {
		e.arb.force = false
		e.lingerLocked(Sell, false)
		e.lingerLocked(Buy, false)
		e.mu.Unlock()
		return
	}
	e.ensureListingLocked(ctx)
	st := &e.arb
	in := e.arbInputLocked()
	// Both sides keep their linger clocks; the first that has stood the linger goes.
	var plan *arbPlan
	for _, side := range []Side{Sell, Buy} {
		pl, _, why := planArb(in, side)
		stood := e.lingerLocked(side, pl != nil)
		if plan == nil && why == "" && stood >= time.Duration(e.params.ArbLingerSecs)*time.Second {
			plan = pl
		}
	}
	// Check now goes once the listing is known, whatever the CeFi price, the linger or the interval.
	force := st.force && e.topUp.listing != nil
	notNow := func(why string) {
		if force {
			e.eventLocked("info", "DeFi arb: check now didn't ask for a quote: "+why)
		}
		e.mu.Unlock()
	}
	if force {
		st.force = false
		in.Force = true
		var why string
		if plan, why = pickArbPlan(in); plan == nil {
			notNow(why)
			return
		}
	}
	if plan == nil || e.topUp.listing == nil || (!force && time.Since(st.lastQuote) < time.Duration(e.params.ArbCheckSecs)*time.Second) {
		e.mu.Unlock()
		return
	}
	if b := e.arbBlockerLocked(); b != "" {
		notNow(b)
		return
	}
	if ok, _ := e.defiBudget.Take(); !ok {
		notNow("no DeFi quote left in the budget")
		return
	}
	st.lastQuote = time.Now()
	// Kept from every book until the arb is through: the USDC a buy-back spends, or the base a DeFi
	// sale draws on.
	asset, want := e.market.QuoteAssetID, plan.Usd
	if plan.Side == Buy {
		asset, want = e.market.BaseAssetID, plan.Qty
	}
	got := e.ledger.SetAside(asset, want)
	e.topUp.aside, e.topUp.asideAsset = got, asset
	listing := *e.topUp.listing
	e.stats.ArbQuotes++
	e.mu.Unlock()

	var q DefiQuote
	var err error
	if plan.Side == Sell {
		q, err = e.defi.QuoteBuy(ctx, listing, got)
	} else {
		q, err = e.defi.QuoteSell(ctx, listing, got)
	}

	e.mu.Lock()
	check := &ArbCheck{Time: time.Now(), Side: plan.Side}
	st.last = check
	if err != nil {
		e.releaseAsideLocked()
		check.Decision = "quote failed: " + err.Error()
		st.lastQuote = afterRefusal(st.lastQuote, err, e.params.ArbCheckSecs)
		if isRateLimitErr(err) {
			d := e.defiBudget.Limited()
			e.eventLocked("warn", fmt.Sprintf("DeFi quote rate limited (%v); every book's DeFi checks wait %s", err, d))
		} else {
			e.eventLocked("warn", "DeFi arb: "+check.Decision)
		}
		e.mu.Unlock()
		return
	}
	if notional := q.Price().Mul(q.Base()); notional.IsPositive() {
		fee := q.Fee.Div(notional).Mul(tenK).InexactFloat64()
		st.defiFeeBps = &fee
	}
	// Measured against the CeFi price now, not when the quote was asked for.
	in = e.arbInputLocked()
	px, avail := in.BestBid, in.BidQty
	if plan.Side == Buy {
		px, avail = in.BestAsk, in.AskQty
	}
	if px != nil {
		check.CefiPrice = *px
	}
	check.Qty, check.DefiPrice = q.Base(), q.Price()
	edge, reason := judgeArbQuote(plan.Side, q, check.CefiPrice, in.Params, in.TakerFeeBps)
	check.EdgeBps = edge
	// No more than planned (the max arb size), nor than the DeFi leg covers, nor than is there.
	// Under the $1 minimum the IOC goes out at $1: it fills what's there and cancels the rest.
	qty := decimal.Zero
	if check.CefiPrice.IsPositive() {
		funds := in.FreeBase.Add(in.OurAskBase)
		if plan.Side == Buy {
			funds = in.FreeQuote.Div(check.CefiPrice.Mul(decimal.NewFromFloat(1 + in.TakerFeeBps/10_000)))
		}
		qty = SizeUpToMin(check.CefiPrice, decimal.Min(q.Base(), plan.Qty, avail, funds))
		if qty.GreaterThan(funds) {
			qty = formatSize(check.CefiPrice, funds, IncrementsFor(check.CefiPrice))
		}
	}
	if reason == "" && !qty.IsPositive() {
		reason = "nothing left to trade at the CeFi price"
	}
	if reason != "" {
		e.releaseAsideLocked()
		check.Decision = reason
		e.eventLocked("info", "DeFi arb: not trading: "+reason)
		e.mu.Unlock()
		return
	}
	if plan.Side == Sell && qty.GreaterThan(in.FreeBase) {
		// Our own asks hold some of the base it sells: take them down, and sell once that's free.
		e.arb.freeing = &arbFreeing{quote: q, listing: listing, price: check.CefiPrice, qty: qty, check: check, since: time.Now()}
		check.Decision = StageFreeingBase
		e.eventLocked("info", fmt.Sprintf("DeFi arb: taking our asks down to free %s %s for selling into the bid at %s",
			qty.Sub(in.FreeBase), e.market.BaseSymbol, check.CefiPrice))
		e.mu.Unlock()
		e.Nudge()
		return
	}
	e.mu.Unlock()
	e.sendArbIOC(ctx, plan.Side, check, q, listing, qty)
}

// continueArbFreeing sends a sell arb's IOC once our asks' cancels have freed the base it needs,
// or with what came free after arbFreeWait. If the bid has gone, or the book stopped, it doesn't.
func (e *Engine) continueArbFreeing(ctx context.Context) {
	e.mu.Lock()
	f := e.arb.freeing
	in := e.arbInputLocked()
	why := ""
	if halt, _ := e.haltReasonLocked(); halt != "" {
		why = "the book stopped quoting (" + halt + ")"
	} else if !e.params.Arb {
		why = "the arb was turned off"
	} else if in.BestBid == nil || !in.BestBid.Equal(f.price) || !in.BidQty.IsPositive() {
		why = "the bid left"
	}
	if why == "" && in.FreeBase.LessThan(f.qty) && in.OurAskBase.IsPositive() && time.Since(f.since) < arbFreeWait {
		e.mu.Unlock()
		return // the cancels are still on their way
	}
	e.arb.freeing = nil
	// What's there to sell into, sized up to the $1 minimum, within what came free.
	qty := decimal.Min(f.qty, SizeUpToMin(f.price, in.BidQty))
	if qty.GreaterThan(in.FreeBase) {
		qty = formatSize(f.price, in.FreeBase, IncrementsFor(f.price))
	}
	if why == "" && !qty.IsPositive() {
		why = fmt.Sprintf("taking our asks down freed only %s %s", in.FreeBase, e.market.BaseSymbol)
	}
	if why != "" {
		e.releaseAsideLocked()
		f.check.Decision = why + " while our asks came down; the DeFi quote is left unexecuted"
		e.eventLocked("info", "DeFi arb: "+f.check.Decision)
		e.mu.Unlock()
		e.Nudge() // the ladder puts the asks back
		return
	}
	e.mu.Unlock()
	e.sendArbIOC(ctx, Sell, f.check, f.quote, f.listing, qty)
}

// sendArbIOC sends the arb's CeFi leg, an IOC for qty at the check's CeFi price, and hands it to
// followArbIOC.
func (e *Engine) sendArbIOC(ctx context.Context, side Side, check *ArbCheck, q DefiQuote, listing DefiListing, qty decimal.Decimal) {
	// The CeFi leg first: it's the one that can vanish.
	if !e.pacer.Take() {
		e.mu.Lock()
		e.releaseAsideLocked()
		check.Decision = "rate limited on CeFi; the quote is left unexecuted"
		e.mu.Unlock()
		return
	}
	var o *Order
	pays, kind := e.market.BaseAssetID, ArbTake
	if side == Buy {
		pays, kind = e.market.QuoteAssetID, ArbBuyTake
	}
	e.ledger.Reserve(e.book, pays, decimal.Zero, func(room decimal.Decimal) {
		if n := fit(side, check.CefiPrice, qty, decimal.Zero, room); n.IsPositive() {
			o = e.book.BeginTake(side, check.CefiPrice, n, kind)
		}
	})
	e.mu.Lock()
	if o == nil {
		e.releaseAsideLocked()
		check.Decision = "nothing free to trade on CeFi when it came to it"
		e.mu.Unlock()
		return
	}
	e.arb.run = &arbRun{side: side, quote: q, listing: listing, cefiID: o.ExternalID, price: check.CefiPrice, sentAt: time.Now(), check: check}
	e.stats.Takes++
	check.Decision = arbStage(side)
	then := "buy back"
	if side == Buy {
		then = "sell"
	}
	e.eventLocked("take", fmt.Sprintf("DeFi arb: %s %s %s @ %s on CeFi, to %s on DeFi at %s (%.0f bps after fees)",
		side, o.Qty, e.market.BaseSymbol, o.Price, then, check.DefiPrice.StringFixed(4), *check.EdgeBps))
	e.mu.Unlock()
	id, err := e.tx.Create(ctx, o)
	if err == nil && id != "" {
		e.book.SetOrderID(o.ExternalID, id)
	}
	e.after(Step{Kind: Create, Side: side, Level: TakeLevel, Price: o.Price, Qty: o.Qty}, o.ExternalID, err)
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
// DeFi leg hasn't yet put it back. Takes wait, or the profit taker would close a position that the
// DeFi leg is about to close.
func (e *Engine) arbHalfwayLocked() bool {
	cur := e.topUp.current
	return e.arb.run != nil || (cur != nil && cur.isArb() && (cur.Stage == StageBuying || cur.Stage == StageSellingOnDefi))
}

// arbFillLocked counts a fill of the arb's IOC toward what the DeFi leg has to trade.
func (e *Engine) arbFillLocked(f Fill) {
	if r := e.arb.run; r != nil && f.ExternalID == r.cefiID {
		r.filled = r.filled.Add(f.Qty)
		r.filledNotional = r.filledNotional.Add(f.Qty.Mul(f.Price))
	}
}

// followArbIOC waits for the IOC to finish, then trades on DeFi what it filled.
func (e *Engine) followArbIOC(ctx context.Context, r *arbRun) {
	e.mu.Lock()
	if _, live := e.book.Get(r.cefiID); live && time.Since(r.sentAt) < arbIOCWait {
		e.mu.Unlock()
		return
	}
	e.arb.run = nil
	check := r.check
	check.Filled = r.filled
	word := "bid"
	if r.side == Buy {
		word = "ask"
	}
	if !r.filled.IsPositive() {
		e.releaseAsideLocked()
		check.Decision = fmt.Sprintf("the %s was gone: the IOC filled nothing, and the DeFi quote is left unexecuted", word)
		e.eventLocked("info", "DeFi arb: "+check.Decision)
		e.mu.Unlock()
		return
	}
	px := r.filledNotional.Div(r.filled) // what it really traded at
	takerFee := e.feesLocked(e.params).TakerBps
	p := e.params
	e.mu.Unlock()

	q := r.quote
	// The DeFi leg for what the IOC filled, at least $1 of it: a fill under the minimum is bought
	// back (or sold) at $1, leaving the book that hair long (or short).
	need, has := decimal.Max(r.filled.Mul(q.Price()), minSpend), q.Spend
	if r.side == Buy {
		need, has = decimal.Max(r.filled, MinSize(px)), q.Base()
	}
	if need.LessThan(has.Mul(decimal.NewFromFloat(arbFullFill))) {
		// Filled less than the quote covers: ask again for what it did fill.
		fresh, why := e.requoteArb(ctx, r, px, p, takerFee)
		if why != "" {
			e.mu.Lock()
			e.releaseAsideLocked()
			if r.side == Buy {
				check.Decision = fmt.Sprintf("bought %s on CeFi but didn't sell it on DeFi: %s. The book is %s long until the ladder sells it", r.filled, why, r.filled)
			} else {
				check.Decision = fmt.Sprintf("sold %s on CeFi but didn't buy it back: %s. The book is %s short until a top-up or the ladder buys it", r.filled, why, r.filled)
			}
			e.eventLocked("warn", "DeFi arb: "+check.Decision)
			e.mu.Unlock()
			return
		}
		q = fresh
	}

	e.mu.Lock()
	cur := &TopUp{
		Kind: ArbDefiBuyKind, OrderID: q.OrderID, Stage: StageBuying, StartedAt: time.Now(), checkedAt: time.Now(),
		Spend: q.Spend, Qty: q.Receive, Fee: q.Fee, CefiAsk: px, EdgeBps: arbEdge(r.side, px, q.Price(), takerFee),
	}
	if r.side == Buy {
		// A sale: Spend is the USDC it brings, after the fee, and Qty the base it sells.
		cur.Kind, cur.Stage, cur.Spend, cur.Qty = ArbDefiSellKind, StageSellingOnDefi, q.Receive, q.Spend
	}
	cur.Price = cur.priceBeforeFee()
	e.topUp.current = cur
	e.mu.Unlock()

	err := e.defi.Execute(ctx, q)

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.releaseAsideLocked()
		if r.side == Buy {
			check.Decision = fmt.Sprintf("bought %s on CeFi but the DeFi sale didn't execute: %v", r.filled, err)
		} else {
			check.Decision = fmt.Sprintf("sold %s on CeFi but the DeFi buy didn't execute: %v", r.filled, err)
		}
		e.finishTopUpLocked(cur, StageFailed, check.Decision)
		return
	}
	e.stats.Arbs++
	if r.side == Buy {
		check.Decision = fmt.Sprintf("bought %s at %s on CeFi; selling %s on DeFi", r.filled, px.StringFixed(4), cur.Qty.StringFixed(6))
		e.eventLocked("take", fmt.Sprintf("DeFi arb: selling %s %s for %s %s on %s, %.0f bps after fees",
			cur.Qty.StringFixed(6), e.market.BaseSymbol, cur.Spend.StringFixed(2), QuoteUnit(e.market.QuoteSymbol), chainName(r.listing), cur.EdgeBps))
		return
	}
	check.Decision = fmt.Sprintf("sold %s at %s on CeFi; buying %s back on DeFi", r.filled, px.StringFixed(4), cur.Qty.StringFixed(6))
	e.eventLocked("take", fmt.Sprintf("DeFi arb: buying %s %s for %s %s on %s, %.0f bps after fees",
		cur.Qty.StringFixed(6), e.market.BaseSymbol, cur.Spend.StringFixed(2), QuoteUnit(e.market.QuoteSymbol), chainName(r.listing), cur.EdgeBps))
}

// requoteArb asks for a DeFi quote for what the IOC filled, and judges it against what it traded
// at. It needs the quote budget but not the check interval: the position is already there.
func (e *Engine) requoteArb(ctx context.Context, r *arbRun, px decimal.Decimal, p Params, takerFee float64) (DefiQuote, string) {
	if ok, _ := e.defiBudget.Take(); !ok {
		return DefiQuote{}, "no DeFi quote left in the budget"
	}
	e.mu.Lock()
	e.arb.lastQuote = time.Now()
	e.stats.ArbQuotes++
	e.mu.Unlock()
	var q DefiQuote
	var err error
	if r.side == Buy {
		q, err = e.defi.QuoteSell(ctx, r.listing, decimal.Max(r.filled, MinSize(px)))
	} else {
		q, err = e.defi.QuoteBuy(ctx, r.listing, decimal.Max(r.filled.Mul(r.quote.Price()), minSpend).Round(2))
	}
	if err != nil {
		if isRateLimitErr(err) {
			e.mu.Lock()
			e.defiBudget.Limited()
			e.mu.Unlock()
		}
		return DefiQuote{}, "the DeFi quote failed: " + err.Error()
	}
	if _, why := judgeArbQuote(r.side, q, px, p, takerFee); why != "" {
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
		TakerFeeBps:  in.TakerFeeBps,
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
		v.Stage = arbStage(st.run.side)
	} else if st.freeing != nil {
		v.Stage = StageFreeingBase
	}
	if cur := e.topUp.current; cur != nil && cur.isArb() {
		c := *cur
		v.Current = &c
	}
	for _, side := range []Side{Sell, Buy} {
		sv := &v.Sell
		sv.Price = e.bestBid
		if side == Buy {
			sv = &v.Buy
			sv.Price = e.bestAsk
		}
		plan, gap, blocker := planArb(in, side)
		sv.GapBps, sv.Blocker = gap, blocker
		if plan != nil {
			sv.Qty, sv.Usd = plan.Qty, plan.Usd
			sv.StoodSecs = e.stoodLocked(side)
		}
	}
	// The nearer side is the one further past the reference toward an arb.
	v.Near = Sell
	if g := v.Buy.GapBps; g != nil && (v.Sell.GapBps == nil || *g > *v.Sell.GapBps) {
		v.Near = Buy
	}
	near, word := &v.Sell, "bid"
	if v.Near == Buy {
		near, word = &v.Buy, "ask"
	}
	blocker := near.Blocker
	if b := e.arbBlockerLocked(); b != "" {
		blocker = b
	} else if blocker == "" && e.topUp.listing == nil {
		blocker = "looking up the DeFi listing"
	}
	if blocker == "" {
		linger := float64(e.params.ArbLingerSecs)
		next := e.arb.lastQuote.Add(time.Duration(e.params.ArbCheckSecs) * time.Second)
		budget := e.defiBudget.Status()
		switch {
		case near.StoodSecs == nil || *near.StoodSecs < linger:
			stood := 0.0
			if near.StoodSecs != nil {
				stood = *near.StoodSecs
			}
			blocker = fmt.Sprintf("%s has stood %.0fs of %.0fs", word, stood, linger)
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
