package quoter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Top-up: buying more of the base asset, on DeFi or from the CeFi asks (topUpBook), when CeFi is running out of it.
//
// A book can only show asks while the account has the base asset on CeFi. When that runs low, the
// quoter buys more on DeFi and allocates it to CeFi, so both sides keep quoting. It has to pay for
// itself: each refilled unit is offered at no less than what DeFi charges to replace it, plus the
// maker fee and a profit (refillAskLocked). What the position sold at or cost doesn't come into it.
// That's in the past, and refusing to buy over it only leaves the book with no asks in a rally.
//
// Buying puts the account at the market's risk like any inventory: if the price falls before the
// asks fill, the refill is sold for less than it cost. topUpInventory is what bounds that.
//
// DeFi quotes come from the True Markets router and cost RPC credits, so a top-up asks for one only
// when it needs one:
//
//  1. At least topUpTriggerPct of topUpInventory is gone from CeFi, by the account's balance.
//     Checked every second; costs nothing.
//  2. topUpCheckSecs since this book's last quote, and room in the quote budget every book shares
//     (DefiBudget).
//  3. One quote, for enough that only topUpTargetPct is gone (at most topUpMaxSize, and no more than
//     topUpMaxLoss lets the day lose on buying back over what the asks sold for), paid in USDC set aside from every book until the balances show it
//     spent.
//  4. Buy only if the ask that pays for it, the DeFi price after its fee plus the maker fee and
//     topUpMinProfitBps, is within topUpMaxPremiumBps of the reference. Otherwise the quote is left
//     unexecuted, which costs nothing.
//  5. Follow the order until it settles on chain, count it as a fill on the book (position, PnL,
//     the trade journal), allocate what it bought to CeFi, follow that, and read balances again so
//     the asks can use it.
//
// With topUpBook on, step 4 also prices the same buy from other people's asks on CeFi, and buys on
// whichever is cheaper, or on CeFi when DeFi can't sell (topup_cefi.go).
//
// One top-up at a time per book. A stage that fails stops there and says so: the funds stay where
// they are (in the wallet after a failed allocation, where the console's Balances panel moves them).
// CeFi still looks empty then, so the book buys nothing more until that asset arrives, or someone
// asks for a check now (stranded).

// TopUpLevel is the level a top-up's fill carries in the journal: not part of the ladder.
const TopUpLevel = -2

// TopUpKind is how a top-up's fill shows in the trade journal.
const TopUpKind = "defi top-up"

// Top-up stages.
const (
	StageQuoting    = "quoting"
	StageBuying     = "buying on DeFi"
	StageAllocating = "allocating"
	StageDone       = "done"
	StageFailed     = "failed"
)

// How often the top-up steps, and how often it asks the gateway about an order or allocation.
// Variables so tests can run them faster.
var (
	topUpTick      = time.Second
	topUpPollEvery = 3 * time.Second
)

const (
	topUpGiveUp       = 15 * time.Minute // stop following an order or allocation after this long
	listingRetry      = time.Minute      // how long to wait before looking a DeFi listing up again
	topUpHistory      = 20
	minTopUpCheckSecs = 2
	minTopUpSpend     = 1 // dollars; the exchange's minimum order is $1, and DeFi gas makes less pointless
)

// TopUp is one top-up, from the quote it bought on to the allocation.
type TopUp struct {
	// Kind is "" for a top-up, ArbDefiBuyKind for an arb's buy-back or ArbDefiSellKind for its DeFi
	// sale (arb.go), which run the same way from the DeFi order on, or CefiTopUp for a top-up bought
	// on the exchange's book (topup_cefi.go), whose OrderID is our own id for the IOC. For an arb, CefiAsk is the CeFi
	// price its IOC traded at. For a sale, Spend is the USDC it brings after the fee, Qty the base
	// it sells, and what's allocated is the USDC.
	Kind         string           `json:"kind,omitempty"`
	OrderID      string           `json:"orderId"`
	Stage        string           `json:"stage"`
	StartedAt    time.Time        `json:"startedAt"`
	DoneAt       *time.Time       `json:"doneAt,omitempty"`
	Spend        decimal.Decimal  `json:"spend"`   // quoted, in the quote currency, fee included
	Qty          decimal.Decimal  `json:"qty"`     // base asset: quoted, then what the order received
	Price        decimal.Decimal  `json:"price"`   // before the fee: (spend - fee) / qty
	Fee          decimal.Decimal  `json:"fee"`     // the DeFi venue's fee, in the quote currency
	CefiAsk      decimal.Decimal  `json:"cefiAsk"` // the CeFi best ask it was measured against; zero if there was none
	EdgeBps      float64          `json:"edgeBps"` // how far under that ask
	TxHash       string           `json:"txHash,omitempty"`
	ExplorerURL  string           `json:"explorerUrl,omitempty"`
	AllocationID string           `json:"allocationId,omitempty"`
	Allocated    *decimal.Decimal `json:"allocated,omitempty"`
	Result       string           `json:"result,omitempty"` // what happened, in a sentence
	// DefiPrice is the DeFi price, all in, a CeFi top-up beat; EdgeBps is then how far under it, after
	// both fees. nil when DeFi couldn't sell.
	DefiPrice *decimal.Decimal `json:"defiPrice,omitempty"`
	// A CeFi top-up's IOC: what it has filled, and the check that sent it.
	filled, filledNotional decimal.Decimal
	takerBps               float64
	check                  *TopUpCheck
	// The allocation, kept to make it again: a rejected one is retried once, after allocRetryWait.
	allocListing DefiListing
	allocAmount  decimal.Decimal
	allocRetried bool
	retryAt      time.Time
	checkedAt    time.Time
}

// Where a top-up bought.
const (
	SourceDefi = "defi"
	SourceCefi = "cefi"
)

// TopUpCheck is the last time a book priced a top-up, and what it decided.
type TopUpCheck struct {
	Time     time.Time       `json:"time"`
	Spend    decimal.Decimal `json:"spend"`
	Qty      decimal.Decimal `json:"qty"`
	Price    decimal.Decimal `json:"price"` // DeFi's, all in; zero when there was no quote
	CefiAsk  decimal.Decimal `json:"cefiAsk"`
	EdgeBps  *float64        `json:"edgeBps"` // under the CeFi ask, for information; nil with no ask
	AskBps   *float64        `json:"askBps"`  // the ask that pays for it, over the reference: what decides
	Bought   bool            `json:"bought"`
	Decision string          `json:"decision"` // bought, or why not
	// With topUpBook on: what the CeFi asks would charge, and which of the two it chose ("" if neither).
	Cefi   *CefiOffer `json:"cefi,omitempty"`
	Source string     `json:"source,omitempty"`
}

// TopUpView is the book's top-up for the management screen.
type TopUpView struct {
	Enabled   bool         `json:"enabled"`
	Available bool         `json:"available"` // there's somewhere to buy: a DeFi venue is set up, or topUpBook is on
	Listing   *DefiListing `json:"listing,omitempty"`
	// GonePct is how much of the quoting inventory CeFi no longer has; nil when it can't be told.
	GonePct    *float64 `json:"gonePct"`
	TriggerPct float64  `json:"triggerPct"`
	TargetPct  float64  `json:"targetPct"`
	// Inventory is the base asset the account has on CeFi; Full is what counts as fully stocked.
	Inventory decimal.Decimal `json:"inventory"`
	Full      decimal.Decimal `json:"full"`
	// AskFloor is the replacement cost price the first ask is held to now, or nil.
	AskFloor *decimal.Decimal `json:"askFloor,omitempty"`
	// Blocker is why no quote goes out now ("" means one would). NextCheckAt is when the check
	// interval next allows one.
	Blocker     string       `json:"blocker"`
	NextCheckAt *time.Time   `json:"nextCheckAt,omitempty"`
	Current     *TopUp       `json:"current,omitempty"`
	Last        *TopUpCheck  `json:"last,omitempty"`
	History     []TopUp      `json:"history"`
	Plan        *topUpPlanJS `json:"plan,omitempty"` // what a quote now would ask for
	Cefi        *CefiOffer   `json:"cefi,omitempty"` // what the CeFi asks would charge for the plan now, with topUpBook on
}

type topUpPlanJS struct {
	Qty   decimal.Decimal `json:"qty"`
	Spend decimal.Decimal `json:"spend"`
}

// topUpState is one book's top-up, guarded by the engine's lock.
type topUpState struct {
	listing    *DefiListing
	listingErr string
	listingAt  time.Time
	lastQuote  time.Time
	force      bool // check now: the next step asks for a quote without waiting for the interval
	current    *TopUp
	last       *TopUpCheck
	history    []TopUp
	aside      decimal.Decimal // set aside in the ledger for the current top-up or arb
	asideAsset string          // what: USDC, or the base an arb's DeFi sale draws on ("" is USDC)
	releaseAt  time.Time       // give it back once balances are read after this
	// premiumBps is how far over the reference a refill last cost, all in: DeFi's last quote, or the
	// CeFi asks when they were the cheaper; nil before either.
	premiumBps *float64
	// readAfter is the last time something was bought: balances read before it don't show it yet.
	readAfter time.Time
	// stranded is base bought on DeFi that hasn't reached CeFi and isn't being followed any more.
	stranded decimal.Decimal
}

// allocRetryWait is how long a rejected allocation waits before its one retry: long enough for
// the exchange to settle the CeFi fills that made it look short. A var so tests can shorten it.
var allocRetryWait = time.Minute

// minSpend is the least a DeFi leg trades, in dollars: smaller amounts are sized up to it.
var minSpend = decimal.NewFromInt(minTopUpSpend)

// --- the decision ----------------------------------------------------------------------------------

type topUpInput struct {
	Params    Params          // in base units
	Inventory decimal.Decimal // of the base asset on CeFi, over what the book always keeps
	Position  decimal.Decimal // and its cost: a top-up that closes a short books the difference
	AvgCost   decimal.Decimal
	Day       decimal.Decimal // realized over the last 24 hours, after fees
	RefMid    decimal.Decimal
	FreeQuote decimal.Decimal
}

type topUpPlan struct {
	Qty   decimal.Decimal // base asset to buy
	Spend decimal.Decimal // quote currency to spend on it, at the reference price
}

// inventoryGone is how much of the quoting inventory is gone, in percent: 0 at full or over, 100 at
// none. nil when the book has no quoting inventory set.
func inventoryGone(p Params, inventory decimal.Decimal) *float64 {
	if !p.TopUpInventory.IsPositive() {
		return nil
	}
	gone := one.Sub(inventory.Div(p.TopUpInventory)).Mul(decimal.NewFromInt(100)).InexactFloat64()
	gone = min(max(gone, 0), 100)
	return &gone
}

// planTopUp decides whether a book needs a top-up, using only what's free to know. It returns the
// plan, how much of the quoting inventory is gone, and what stands in the way ("" if nothing).
func planTopUp(in topUpInput) (plan *topUpPlan, gonePct *float64, blocker string) {
	p := in.Params
	if !in.RefMid.IsPositive() {
		return nil, nil, "no reference price"
	}
	gonePct = inventoryGone(p, in.Inventory)
	if gonePct == nil {
		return nil, nil, "set Quoting inventory (topUpInventory): the trigger and target are shares of it"
	}
	if *gonePct < p.TopUpTriggerPct {
		return nil, gonePct, fmt.Sprintf("%.0f%% of the quoting inventory gone, under the %.0f%% trigger", *gonePct, p.TopUpTriggerPct)
	}
	// Refill from what's there to the target.
	qty := p.TopUpInventory.Mul(decimal.NewFromFloat(1 - p.TopUpTargetPct/100)).Sub(in.Inventory)
	if p.TopUpMaxSize.IsPositive() {
		qty = decimal.Min(qty, p.TopUpMaxSize)
	}
	least := minSpend.Div(in.RefMid)
	if p.TopUpMaxLoss.IsPositive() {
		// What the day can still lose, and what each unit loses: the price over what the asks sold for.
		left := p.TopUpMaxLoss.Add(in.Day)
		if !left.IsPositive() {
			return nil, gonePct, fmt.Sprintf("this book has lost $%s in the last 24 hours; top-ups wait past $%s (Max top-up loss a day)", in.Day.Neg().StringFixed(2), p.TopUpMaxLoss)
		}
		if each := in.RefMid.Sub(in.AvgCost); in.Position.IsNegative() && each.IsPositive() {
			short := in.Position.Neg()
			if afford := left.Div(each); decimal.Min(qty, short).GreaterThan(afford) {
				qty = afford
			}
			if qty.LessThan(least) {
				return nil, gonePct, fmt.Sprintf("buying back at %s what sold at %s would lose more than the $%s left of the Max top-up loss a day", in.RefMid.StringFixed(4), in.AvgCost.StringFixed(4), left.StringFixed(2))
			}
		}
	}
	spend := qty.Mul(in.RefMid)
	if spend.GreaterThan(in.FreeQuote) {
		spend = in.FreeQuote
		qty = spend.Div(in.RefMid)
	}
	if spend.LessThan(minSpend) {
		if in.FreeQuote.LessThan(minSpend) {
			return nil, gonePct, "no free USDC to pay for a top-up (what's kept in USDC doesn't count)"
		}
		// Short by less than $1's worth: buy the $1 minimum, a hair past the target.
		spend, qty = minSpend, least
	}
	return &topUpPlan{Qty: qty, Spend: spend.Round(2)}, gonePct, ""
}

// payingAsk is the ask that pays for a unit bought at price: price plus the maker fee and the
// refill profit.
func payingAsk(price decimal.Decimal, p Params, makerFeeBps float64) decimal.Decimal {
	return price.Mul(one.Add(decimal.NewFromFloat(p.TopUpMinProfitBps + makerFeeBps).Div(tenK)))
}

// bpsOver is how far x is over base, in bps of base.
func bpsOver(x, base decimal.Decimal) float64 {
	return x.Sub(base).Div(base).Mul(tenK).InexactFloat64()
}

// judgeQuote decides on a DeFi quote: buy, or why not. It buys when the ask that pays for it is
// near enough the reference to be worth showing. askBps is how far over the reference that is.
func judgeQuote(q DefiQuote, refMid decimal.Decimal, p Params, makerFeeBps float64) (askBps *float64, reason string) {
	price := q.Price()
	if price.IsPositive() && refMid.IsPositive() {
		v := bpsOver(payingAsk(price, p, makerFeeBps), refMid)
		askBps = &v
	}
	switch {
	case !q.Executable:
		return askBps, "the gateway returned a quote it can't execute"
	case len(q.Issues) > 0:
		return askBps, "the gateway flagged the quote: " + strings.Join(q.Issues, "; ")
	case !price.IsPositive():
		return askBps, "the quote buys nothing"
	case !refMid.IsPositive():
		return askBps, "no reference price"
	case *askBps > p.TopUpMaxPremiumBps:
		return askBps, fmt.Sprintf("DeFi %s needs an ask %.0f bps over the reference to pay for it; the most allowed is %.0f", price.StringFixed(4), *askBps, p.TopUpMaxPremiumBps)
	}
	return askBps, ""
}

// refillAskLocked is what the top-up asks of the ladder (p in base units): the least the first ask
// may be priced at, and whether to thin the asks out. The floor holds from the top-up target down,
// not only from the trigger: a refill stops at the target, so everything it bought sells at a price
// that pays for its replacement. Above the target the stock came from the bids, and sells as usual.
//
// The replacement cost between checks is the reference plus the last check's premium. The max ask
// premium caps the floor: when DeFi is dearer than that nothing is refilled, and an ask far off the
// market would only run into the exchange's price band.
func (e *Engine) refillAskLocked(p Params) (floor decimal.Decimal, thin bool) {
	if (e.defi == nil && !p.TopUpBook) || !p.TopUp || e.ref == nil {
		return decimal.Zero, false
	}
	gone := inventoryGone(p, e.workingStockLocked(p))
	if gone == nil || *gone < p.TopUpTargetPct {
		return decimal.Zero, false
	}
	premium := 0.0
	if e.topUp.premiumBps != nil {
		premium = *e.topUp.premiumBps
	}
	over := func(bps float64) decimal.Decimal {
		return e.ref.Mid.Mul(one.Add(decimal.NewFromFloat(bps).Div(tenK)))
	}
	floor = payingAsk(over(premium), p, e.feesLocked(p).MakerBps)
	return decimal.Min(floor, over(p.TopUpMaxPremiumBps)), *gone >= p.TopUpTriggerPct
}

// --- the loop ---------------------------------------------------------------------------------------

// runTopUps steps the book's top-up once a second, apart from the quote loop: DeFi calls take
// seconds, and the quotes mustn't wait on them.
func (e *Engine) runTopUps(ctx context.Context) {
	tick := time.NewTicker(e.topUpTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		e.stepTopUp(ctx)
	}
}

func (e *Engine) stepTopUp(ctx context.Context) {
	e.mu.Lock()
	st := &e.topUp
	// The USDC set aside comes back once a balance read has seen what the top-up spent.
	if st.aside.IsPositive() && !st.releaseAt.IsZero() && e.ledger.ReadAt().After(st.releaseAt) {
		e.releaseAsideLocked()
	}
	cur := st.current
	e.mu.Unlock()
	switch {
	case cur == nil:
		e.checkTopUp(ctx)
		if e.defi != nil {
			e.stepArb(ctx) // waits its turn if the top-up just took the slot
		}
	case cur.Stage == StageBuyingCefi:
		e.followCefiTopUp(cur)
	case time.Since(cur.checkedAt) < e.topUpPoll:
	case cur.Stage == StageBuying || cur.Stage == StageSellingOnDefi:
		e.followTopUpOrder(ctx, cur)
	case cur.Stage == StageAllocating && cur.AllocationID == "":
		if !cur.retryAt.IsZero() && time.Now().After(cur.retryAt) {
			e.reallocate(ctx, cur)
		}
	case cur.Stage == StageAllocating:
		e.followAllocation(ctx, cur)
	}
}

// topUpInputLocked gathers what planTopUp needs.
func (e *Engine) topUpInputLocked() topUpInput {
	in := topUpInput{Position: e.pos.qty, AvgCost: e.pos.avgCost, Day: e.pos.day.total(time.Now()), FreeQuote: e.ledger.Free(e.market.QuoteAssetID)}
	if e.ref != nil {
		in.RefMid = e.ref.Mid
	}
	in.Params = e.params.InBase(in.RefMid)
	in.Inventory = e.workingStockLocked(in.Params)
	return in
}

// topUpBlockerLocked is what holds a top-up back before planning: off, no DeFi, the book.
func (e *Engine) topUpBlockerLocked() string {
	st := &e.topUp
	switch {
	case e.defi == nil && !e.params.TopUpBook:
		return "no DeFi venue: needs an API key (or paper mode)"
	case !e.params.TopUp:
		return "off"
	case st.current != nil:
		return "a " + st.current.name() + " is in progress"
	case e.arb.run != nil:
		return "an arb is " + arbStage(e.arb.run.side)
	case e.arb.freeing != nil:
		return "an arb is " + StageFreeingBase
	case st.listing == nil && st.listingErr != "" && !e.params.TopUpBook:
		return st.listingErr
	}
	if halt, _ := e.haltReasonLocked(); halt != "" {
		return "book not quoting: " + halt
	}
	switch {
	case st.stranded.IsPositive():
		return fmt.Sprintf("%s %s from an earlier DeFi buy may not have reached CeFi: allocate it from the console's Balances panel, or check now to buy more anyway", st.stranded, e.market.BaseSymbol)
	case !e.ledger.ReadAt().After(st.readAfter):
		return "waiting for balances to show the last buy"
	}
	return ""
}

// strandLocked marks a failed top-up or arb as having bought base that isn't on CeFi, as far as is
// known. CeFi's inventory goes on looking low, and buying again each time would pile it up.
func (e *Engine) strandLocked(cur *TopUp) {
	if cur.Kind != ArbDefiSellKind {
		e.topUp.stranded = e.topUp.stranded.Add(cur.Qty)
	}
}

func (e *Engine) checkTopUp(ctx context.Context) {
	e.mu.Lock()
	st := &e.topUp
	fromBook := e.params.TopUpBook
	if (e.defi == nil && !fromBook) || !e.params.TopUp {
		st.force = false
		e.mu.Unlock()
		return
	}
	// Find the DeFi listing once (and again a minute after a failure).
	if e.defi != nil && st.listing == nil && time.Since(st.listingAt) > listingRetry {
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
	in := e.topUpInputLocked()
	if gone := inventoryGone(in.Params, in.Inventory); st.stranded.IsPositive() && gone != nil && *gone < in.Params.TopUpTriggerPct {
		st.stranded = decimal.Zero // it arrived, or the book was restocked some other way
	}
	if e.topUpBlockerLocked() != "" || (st.listing == nil && !fromBook) {
		e.mu.Unlock()
		return
	}
	force := st.force
	st.force = false
	plan, _, blocker := planTopUp(in)
	if blocker != "" || (!force && time.Since(st.lastQuote) < time.Duration(e.params.TopUpCheckSecs)*time.Second) {
		if force {
			e.eventLocked("info", "Top-up: check now didn't ask for a quote: "+blocker)
		}
		e.mu.Unlock()
		return
	}
	noDefi := "" // why DeFi can't be asked
	switch {
	case e.defi == nil:
		noDefi = "no DeFi venue"
	case st.listing == nil:
		noDefi = st.listingErr
	default:
		if ok, _ := e.defiBudget.Take(); !ok {
			noDefi = "no DeFi quote left in the budget"
		}
	}
	if noDefi != "" {
		// Without DeFi, the CeFi asks may still do. If not, look again next second: it's free.
		why := noDefi
		if fromBook {
			offer := e.cefiOfferLocked(plan.Qty)
			if offer.Blocker == "" {
				st.lastQuote = time.Now()
				st.last = &TopUpCheck{Time: time.Now(), Spend: plan.Spend, Cefi: &offer}
				e.judgeCefiLocked(st.last, offer)
				check := st.last
				e.mu.Unlock()
				e.buyOnCefi(ctx, offer, check)
				return
			}
			e.notePremiumLocked(offer.Price)
			why += "; " + offer.Blocker
		}
		if force {
			e.eventLocked("info", "Top-up: check now didn't buy: "+why)
		}
		e.mu.Unlock()
		return
	}
	st.lastQuote = time.Now()
	// Pay for it out of what's free now, kept from every book until the balances show it spent.
	spend := e.ledger.SetAside(e.market.QuoteAssetID, plan.Spend)
	st.aside, st.asideAsset = spend, e.market.QuoteAssetID
	listing := *st.listing
	e.stats.TopUpQuotes++
	e.mu.Unlock()

	q, err := e.defi.QuoteBuy(ctx, listing, spend)

	e.mu.Lock()
	check := &TopUpCheck{Time: time.Now(), Spend: spend}
	if e.bestAsk != nil {
		check.CefiAsk = *e.bestAsk // the ask now, not when the quote was asked for
	}
	st.last = check
	var offer CefiOffer
	if fromBook {
		offer = e.cefiOfferLocked(plan.Qty) // the asks now, likewise
		o := offer
		check.Cefi = &o
	}
	if err != nil {
		e.releaseAsideLocked()
		check.Decision = "quote failed: " + err.Error()
		st.lastQuote = afterRefusal(st.lastQuote, err, e.params.TopUpCheckSecs)
		if isRateLimitErr(err) {
			d := e.defiBudget.Limited()
			e.eventLocked("warn", fmt.Sprintf("DeFi quote rate limited (%v); every book's top-ups wait %s", err, d))
		} else {
			e.eventLocked("warn", "Top-up: "+check.Decision)
		}
		if fromBook && offer.Blocker == "" {
			e.judgeCefiLocked(check, offer)
			e.mu.Unlock()
			e.buyOnCefi(ctx, offer, check)
			return
		}
		e.mu.Unlock()
		return
	}
	check.Qty, check.Price = q.Receive, q.Price()
	edge := 0.0
	if check.CefiAsk.IsPositive() && check.Price.IsPositive() {
		edge = bpsOver(check.CefiAsk, check.Price)
		check.EdgeBps = &edge
	}
	ref := decimal.Zero
	if e.ref != nil {
		ref = e.ref.Mid // likewise the reference now
	}
	e.notePremiumLocked(check.Price)
	askBps, reason := judgeQuote(q, ref, e.params, e.feesLocked(e.params).MakerBps)
	check.AskBps = askBps
	halt, _ := e.haltReasonLocked()
	if fromBook && halt == "" && offer.Blocker == "" && (reason != "" || (offer.Full && offer.Price.LessThan(check.Price))) {
		e.judgeCefiLocked(check, offer)
		e.mu.Unlock()
		e.buyOnCefi(ctx, offer, check)
		return
	}
	if reason == "" && halt != "" {
		reason = "book not quoting: " + halt // the reference it's judged by may be stale
	}
	if reason != "" {
		e.releaseAsideLocked()
		check.Decision = reason
		e.eventLocked("info", "Top-up: not buying: "+reason)
		e.mu.Unlock()
		return
	}
	check.Bought, check.Decision, check.Source = true, "bought", SourceDefi
	cur := &TopUp{
		OrderID: q.OrderID, Stage: StageBuying, StartedAt: time.Now(), checkedAt: time.Now(),
		Spend: q.Spend, Qty: q.Receive, Fee: q.Fee, CefiAsk: check.CefiAsk, EdgeBps: edge,
	}
	cur.Price = cur.priceBeforeFee()
	st.current = cur
	e.mu.Unlock()

	err = e.defi.Execute(ctx, q)

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.releaseAsideLocked()
		check.Bought, check.Decision, check.Source = false, "execute failed: "+err.Error(), ""
		e.finishTopUpLocked(cur, StageFailed, "DeFi order not executed: "+err.Error())
		return
	}
	e.stats.TopUps++
	e.eventLocked("take", fmt.Sprintf("Top-up: buying %s %s for %s %s on DeFi (%s); an ask %.0f bps over the reference pays for it",
		cur.Qty.StringFixed(6), e.market.BaseSymbol, cur.Spend.StringFixed(2), QuoteUnit(e.market.QuoteSymbol), chainName(listing), *askBps))
}

// judgeCefiLocked puts the ask that pays for a CeFi buy on the check: what decides, as for DeFi.
func (e *Engine) judgeCefiLocked(check *TopUpCheck, offer CefiOffer) {
	v := bpsOver(payingAsk(offer.Price, e.params, e.feesLocked(e.params).MakerBps), e.ref.Mid)
	check.AskBps = &v
	if e.bestAsk != nil {
		check.CefiAsk = *e.bestAsk
	}
}

func (e *Engine) followTopUpOrder(ctx context.Context, cur *TopUp) {
	o, err := e.defi.Order(ctx, cur.OrderID)
	e.mu.Lock()
	cur.checkedAt = time.Now()
	switch {
	case err != nil && time.Since(cur.StartedAt) > topUpGiveUp:
		e.releaseAsideLocked()
		e.strandLocked(cur)
		e.finishTopUpLocked(cur, StageFailed, "lost track of the DeFi order ("+err.Error()+"); check it in the console")
		e.mu.Unlock()
		return
	case err != nil:
		if isRateLimitErr(err) {
			e.defiBudget.Limited()
		}
		e.mu.Unlock()
		return
	case o.Failed():
		e.releaseAsideLocked()
		why := o.Failure
		if why == "" {
			why = o.Status
		}
		e.finishTopUpLocked(cur, StageFailed, "DeFi order "+why+"; nothing bought")
		e.mu.Unlock()
		return
	case !o.Done():
		if time.Since(cur.StartedAt) > topUpGiveUp {
			e.releaseAsideLocked()
			e.strandLocked(cur)
			e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("DeFi order still %s after %s; check it in the console", o.Status, topUpGiveUp))
		}
		e.mu.Unlock()
		return
	}
	// Settled: count it on the book, then allocate it. The price is from what was quoted, not the
	// order's VWAP, which may or may not have the fee in it.
	sale := cur.Kind == ArbDefiSellKind
	if o.Executed.IsPositive() {
		if sale && cur.Qty.IsPositive() {
			cur.Spend = cur.Spend.Mul(o.Executed).Div(cur.Qty) // a part fill brings its share
		}
		cur.Qty = o.Executed
		cur.Price = cur.priceBeforeFee()
	}
	cur.TxHash, cur.ExplorerURL = o.TxHash, o.ExplorerURL
	e.applyTopUpFillLocked(cur)
	cur.Stage = StageAllocating
	listing := *e.topUp.listing
	// What it allocates: the asset it bought, or the USDC a sale brought.
	amount, asset, qty := cur.Qty, e.market.BaseSymbol, cur.Qty
	did := fmt.Sprintf("bought %s %s", cur.Qty, e.market.BaseSymbol)
	if sale {
		amount, asset = cur.Spend.Truncate(2), e.market.QuoteSymbol
		did = fmt.Sprintf("sold %s %s for %s %s", cur.Qty, e.market.BaseSymbol, amount, asset)
	}
	e.mu.Unlock()

	var a Allocation
	if sale {
		// The proceeds are in the chain's USD stablecoin, USDC or not (USDG on Robinhood Chain):
		// allocating that bridges it back to USDC on CeFi's side.
		var l DefiListing
		if l, err = e.defi.QuoteListing(ctx, e.market, listing); err == nil {
			if !strings.EqualFold(l.Symbol, asset) {
				asset = l.Symbol
				did = fmt.Sprintf("sold %s %s for %s %s", qty, e.market.BaseSymbol, amount, asset)
			}
			listing = l
			a, err = e.defi.Allocate(ctx, l, amount)
		}
	} else {
		a, err = e.defi.Allocate(ctx, listing, amount)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.strandLocked(cur)
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("%s but allocating it failed (%v); the %s is in the wallet: allocate it from the console's Balances panel", did, err, asset))
		return
	}
	cur.AllocationID, cur.checkedAt = a.ID, time.Now()
	cur.allocListing, cur.allocAmount = listing, amount
	e.eventLocked("info", fmt.Sprintf("%s: %s at %s; allocating the %s to CeFi", cur.title(), did, cur.Price.StringFixed(4), asset))
	if a.Done() {
		e.allocationDoneLocked(cur, a)
	}
}

func (e *Engine) followAllocation(ctx context.Context, cur *TopUp) {
	a, err := e.defi.Allocation(ctx, cur.AllocationID)
	e.mu.Lock()
	defer e.mu.Unlock()
	cur.checkedAt = time.Now()
	switch {
	case err == nil && a.Done():
		e.allocationDoneLocked(cur, a)
	case time.Since(cur.StartedAt) > topUpGiveUp:
		e.strandLocked(cur)
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("allocation still not done after %s; check it in the console's Balances panel", topUpGiveUp))
	case err != nil && isRateLimitErr(err):
		e.defiBudget.Limited()
	}
}

// reallocate makes a rejected allocation again, once (see allocationDoneLocked).
func (e *Engine) reallocate(ctx context.Context, cur *TopUp) {
	e.mu.Lock()
	l, amount := cur.allocListing, cur.allocAmount
	cur.retryAt = time.Time{}
	e.mu.Unlock()

	a, err := e.defi.Allocate(ctx, l, amount)

	e.mu.Lock()
	defer e.mu.Unlock()
	cur.checkedAt = time.Now()
	if err != nil {
		e.strandLocked(cur)
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("allocating the %s again failed (%v); it is in the wallet: allocate it from the console's Balances panel", l.Symbol, err))
		return
	}
	cur.AllocationID = a.ID
	if a.Done() {
		e.allocationDoneLocked(cur, a)
	}
}

func (e *Engine) allocationDoneLocked(cur *TopUp, a Allocation) {
	if a.Failed() {
		why := a.Failure
		if why == "" {
			why = a.Status
		}
		asset := e.market.BaseSymbol
		if cur.Kind == ArbDefiSellKind {
			asset = e.market.QuoteSymbol
		}
		if cur.allocListing.Symbol != "" {
			asset = cur.allocListing.Symbol
		}
		// The exchange refuses a deposit that would leave CeFi's balance over what custody has
		// allocated, and CeFi's balance moves with every fill while custody catches up only as trades
		// settle. A deposit made in that gap is refused though nothing's wrong: try once more, after
		// the fills have settled.
		if a.Status == "rejected" && !cur.allocRetried && cur.allocListing.AssetID != "" {
			cur.allocRetried, cur.AllocationID, cur.retryAt = true, "", time.Now().Add(allocRetryWait)
			e.eventLocked("warn", fmt.Sprintf("%s: allocation %s; trying the %s again in %s, once recent CeFi fills have settled", cur.title(), why, asset, allocRetryWait))
			return
		}
		e.strandLocked(cur)
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("allocation %s; the %s is in the wallet: allocate it from the console's Balances panel", why, asset))
		return
	}
	// What came from DeFi is in CeFi now: lift any hold-back on it, and read balances now rather
	// than at the next 10-second read, so the orders can use it.
	e.topUp.readAfter = time.Now()
	if cur.Kind == ArbDefiSellKind {
		e.ledger.Trust(e.market.QuoteAssetID)
	} else {
		e.ledger.Trust(e.market.BaseAssetID)
		e.ledger.Bought(e.market.BaseAssetID, cur.Qty) // on CeFi, until a balance read shows it
	}
	if cur.Kind == ArbDefiSellKind {
		usd := cur.Spend.Truncate(2)
		cur.Allocated = &usd
		e.finishTopUpLocked(cur, StageDone, fmt.Sprintf("sold %s %s at %s, %.0f bps over the CeFi ask it bought at, after fees, and allocated the %s %s to CeFi",
			cur.Qty, e.market.BaseSymbol, cur.Price.StringFixed(4), cur.EdgeBps, usd, e.market.QuoteSymbol))
		return
	}
	qty := cur.Qty
	cur.Allocated = &qty
	edge := "with no CeFi ask to compare with"
	if cur.CefiAsk.IsPositive() {
		edge = fmt.Sprintf("%.0f bps %s the CeFi ask", math.Abs(cur.EdgeBps), map[bool]string{true: "over", false: "under"}[cur.EdgeBps < 0])
	}
	if cur.Kind == ArbDefiBuyKind {
		edge = fmt.Sprintf("%.0f bps under the CeFi bid it sold at, after fees", cur.EdgeBps)
	}
	e.finishTopUpLocked(cur, StageDone, fmt.Sprintf("bought %s %s at %s on DeFi, %s, and allocated it to CeFi", qty, e.market.BaseSymbol, cur.Price.StringFixed(4), edge))
}

// applyTopUpFillLocked counts a settled top-up on the book like a fill: position, PnL and the trade
// journal. The ledger isn't debited: the USDC was set aside, and stays so until the next balance
// read shows it spent.
// priceBeforeFee is what one unit cost at the venue, the fee aside: the fee goes on the trade and
// into the book's fees, like an exchange fee, so the PnL is the same either way but the fee shows.
// A sale's is what one unit brought before the fee came off.
func (t *TopUp) priceBeforeFee() decimal.Decimal {
	if !t.Qty.IsPositive() {
		return decimal.Zero
	}
	if t.Kind == ArbDefiSellKind {
		return t.Spend.Add(t.Fee).Div(t.Qty)
	}
	return t.Spend.Sub(t.Fee).Div(t.Qty)
}

// isArb is an arb's DeFi leg rather than a top-up.
func (t *TopUp) isArb() bool { return t.Kind == ArbDefiBuyKind || t.Kind == ArbDefiSellKind }

// label is what the screen and the events call it.
func (t *TopUp) label() string {
	if t.isArb() {
		return "arb"
	}
	return "top-up"
}

// name is what the events call it.
func (t *TopUp) name() string {
	if t.isArb() {
		return "DeFi arb"
	}
	return "top-up"
}

// title is the name at the start of an event.
func (t *TopUp) title() string { return strings.Replace(t.name(), "top-up", "Top-up", 1) }

func (e *Engine) applyTopUpFillLocked(cur *TopUp) {
	fee := cur.Fee
	side, kind, benchmark := Buy, TopUpKind, BenchmarkCefiAsk
	switch cur.Kind {
	case ArbDefiBuyKind:
		kind, benchmark = ArbDefiBuyKind, BenchmarkCefiBid
	case ArbDefiSellKind:
		side, kind = Sell, ArbDefiSellKind // measured against the CeFi ask it bought at
	}
	f := Fill{ExternalID: cur.OrderID, Side: side, Level: TopUpLevel, Price: cur.Price, Qty: cur.Qty, Time: time.Now(), Fee: &fee}
	e.pos.apply(side, f.Qty, f.Price)
	e.pos.addFee(side, fee)
	e.stats.Fills++
	switch {
	case e.journal == nil:
	case !cur.CefiAsk.IsPositive():
		e.journal.AddUnpriced(e.market, f) // no CeFi ask when it was bought: nothing to measure it against
	default:
		e.journal.AddDefi(e.market, f, cur.CefiAsk, kind, benchmark)
	}
	e.topUp.releaseAt = time.Now()
	e.ledger.MarkDirty()
	e.eventLocked("fill", fmt.Sprintf("%s %s %s @ %s (%s on DeFi, fee %s %s)", side, f.Qty, e.market.BaseSymbol, f.Price.StringFixed(4), cur.label(), fee.StringFixed(4), e.market.QuoteSymbol))
}

func (e *Engine) releaseAsideLocked() {
	if e.topUp.aside.IsPositive() {
		asset := e.topUp.asideAsset
		if asset == "" {
			asset = e.market.QuoteAssetID
		}
		e.ledger.Release(asset, e.topUp.aside)
	}
	e.topUp.aside, e.topUp.asideAsset, e.topUp.releaseAt = decimal.Zero, "", time.Time{}
}

func (e *Engine) finishTopUpLocked(cur *TopUp, stage, result string) {
	now := time.Now()
	cur.Stage, cur.DoneAt, cur.Result = stage, &now, result
	st := &e.topUp
	st.history = append([]TopUp{*cur}, st.history...)
	if len(st.history) > topUpHistory {
		st.history = st.history[:topUpHistory]
	}
	if st.current == cur {
		st.current = nil
	}
	kind := "info"
	if stage == StageFailed {
		kind = "warn"
	}
	e.eventLocked(kind, cur.title()+" "+stage+": "+result)
}

// topUpViewLocked is the book's top-up for the management screen.
func (e *Engine) topUpViewLocked() *TopUpView {
	st := &e.topUp
	v := &TopUpView{
		Enabled: e.params.TopUp, Available: e.defi != nil || e.params.TopUpBook, Listing: st.listing,
		TriggerPct: e.params.TopUpTriggerPct, TargetPct: e.params.TopUpTargetPct,
		History: append([]TopUp{}, st.history...),
	}
	// A copy: the top-up goes on writing to its own after the lock is let go.
	if st.last != nil {
		c := *st.last
		v.Last = &c
	}
	if st.current != nil {
		c := *st.current
		v.Current = &c
	}
	in := e.topUpInputLocked()
	plan, gonePct, blocker := planTopUp(in)
	v.GonePct, v.Inventory, v.Full = gonePct, in.Inventory, in.Params.TopUpInventory
	if floor, _ := e.refillAskLocked(in.Params); floor.IsPositive() {
		v.AskFloor = &floor
	}
	if b := e.topUpBlockerLocked(); b != "" {
		blocker = b
	} else if st.listing == nil && !e.params.TopUpBook {
		blocker = "looking up the DeFi listing"
	}
	if plan != nil {
		v.Plan = &topUpPlanJS{Qty: plan.Qty, Spend: plan.Spend}
		if e.params.TopUp && e.params.TopUpBook {
			offer := e.cefiOfferLocked(plan.Qty)
			v.Cefi = &offer
		}
	}
	if blocker == "" {
		next := st.lastQuote.Add(time.Duration(e.params.TopUpCheckSecs) * time.Second)
		budget := e.defiBudget.Status()
		switch {
		case time.Now().Before(next):
			v.NextCheckAt = &next
			blocker = fmt.Sprintf("next check in %ds", int(time.Until(next).Seconds()+0.999))
		case e.defi == nil:
			blocker = "no DeFi venue"
		case st.listing == nil:
			blocker = st.listingErr
		case budget.PausedMs > 0:
			blocker = fmt.Sprintf("DeFi quotes rate limited (%s)", (time.Duration(budget.PausedMs) * time.Millisecond).Round(time.Second))
		case budget.PerMin <= 0:
			blocker = "DeFi quotes per minute is 0 (quoter settings)"
		case budget.UsedMin >= budget.PerMin:
			blocker = "DeFi quote budget used up this minute"
		}
		// DeFi can't be asked, but the CeFi asks can still be bought.
		if v.Cefi != nil && blocker != "" && v.NextCheckAt == nil {
			if v.Cefi.Blocker == "" {
				blocker = ""
			} else {
				blocker += "; " + v.Cefi.Blocker
			}
		}
	}
	v.Blocker = blocker
	return v
}

func chainName(l DefiListing) string {
	if l.Chain == "" {
		return "DeFi"
	}
	return l.Chain
}

// CheckDefiNow asks for a DeFi quote on the book's next step, for the arb ("arb") or the top-up
// ("topup"), without waiting for the arb's free pre-check and linger or the check interval. The
// quote still decides: it trades only if the DeFi price pays after fees, as any check. It says why
// not when it can't ask now: the feature off, something in progress, nothing to size (a top-up
// still needs inventory down to its trigger), or no quote left in the budget.
func (e *Engine) CheckDefiNow(what string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	var blocker string
	switch what {
	case "arb":
		if blocker = e.arbBlockerLocked(); blocker == "" {
			in := e.arbInputLocked()
			in.Force = true
			if pl, why := pickArbPlan(in); pl == nil {
				blocker = why
			}
		}
	case "topup":
		stranded := e.topUp.stranded
		e.topUp.stranded = decimal.Zero // its blocker says check now buys more anyway
		if blocker = e.topUpBlockerLocked(); blocker == "" {
			_, _, blocker = planTopUp(e.topUpInputLocked())
		}
		if blocker != "" {
			e.topUp.stranded = stranded
		}
	default:
		return fmt.Errorf("check now is for arb or topup, not %q", what)
	}
	cefiToo := what == "topup" && e.params.TopUpBook // it can buy without a DeFi quote
	if b := e.defiBudget.Status(); blocker == "" && !cefiToo && (b.PausedMs > 0 || b.UsedMin >= b.PerMin) {
		blocker = "no DeFi quote left in the budget"
	}
	if blocker != "" {
		return errors.New(blocker)
	}
	if what == "arb" {
		e.arb.force = true
	} else {
		e.topUp.force = true
	}
	e.eventLocked("info", map[string]string{"arb": "DeFi arb", "topup": "Top-up"}[what]+": check now asked for")
	return nil
}
