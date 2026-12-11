package quoter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// DeFi top-up: buying the base asset back on DeFi when the ladder has sold it down.
//
// A book that keeps selling on CeFi runs out of the base asset: its position reaches the max
// position change short, and its asks stop. If the same asset is cheaper on DeFi than on the CeFi
// book, the quoter can buy it there and keep selling here. That's the trade: sell high on CeFi,
// buy back low on DeFi.
//
// DeFi quotes are scarce. The gateway gets them from aggregators (0x, Kyber) whose rate limit every
// True Markets user shares, so a top-up asks for one only when it's likely to buy:
//
//  1. The position is at least topUpTriggerPct of the max position change short. Checked every
//     second; costs nothing.
//  2. The CeFi best ask is at least topUpRefCheckBps over the reference price. DeFi usually trades
//     close to the reference, so a CeFi ask near it means DeFi can't be much cheaper. Costs nothing.
//  3. topUpCheckSecs since this book's last quote, and room in the quote budget every book shares
//     (DefiBudget).
//  4. One quote, for enough to bring the position back to topUpTargetPct short (at most
//     topUpMaxSize), paid in USDC set aside from every book until the balances show it spent.
//  5. Buy only if the DeFi price, after its fee, is at least topUpMinEdgeBps under the CeFi best
//     ask (and, with topUpBelowAvgSale, under what the short was sold at). Otherwise the quote is
//     left unexecuted, which costs nothing.
//  6. Follow the order until it settles on chain, count it as a fill on the book (position, PnL,
//     the trade journal), allocate what it bought to CeFi, follow that, and read balances again so
//     the asks can use it.
//
// One top-up at a time per book. A stage that fails stops there and says so: the funds stay where
// they are (in the wallet after a failed allocation, where the console's Balances panel moves them).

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
	minTopUpCheckSecs = 5
	minTopUpSpend     = 1 // dollars; the exchange's minimum order is $1, and DeFi gas makes less pointless
)

// TopUp is one top-up, from the quote it bought on to the allocation.
type TopUp struct {
	// Kind is "" for a top-up, ArbDefiBuyKind for an arb's buy-back or ArbDefiSellKind for its DeFi
	// sale (arb.go), which run the same way from the DeFi order on. For an arb, CefiAsk is the CeFi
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
	CefiAsk      decimal.Decimal  `json:"cefiAsk"` // the CeFi best ask it was measured against
	EdgeBps      float64          `json:"edgeBps"` // how far under that ask
	TxHash       string           `json:"txHash,omitempty"`
	ExplorerURL  string           `json:"explorerUrl,omitempty"`
	AllocationID string           `json:"allocationId,omitempty"`
	Allocated    *decimal.Decimal `json:"allocated,omitempty"`
	Result       string           `json:"result,omitempty"` // what happened, in a sentence
	// The allocation, kept to make it again: a rejected one is retried once, after allocRetryWait.
	allocListing DefiListing
	allocAmount  decimal.Decimal
	allocRetried bool
	retryAt      time.Time
	checkedAt    time.Time
}

// TopUpCheck is the last DeFi quote a book asked for, and what it decided.
type TopUpCheck struct {
	Time     time.Time       `json:"time"`
	Spend    decimal.Decimal `json:"spend"`
	Qty      decimal.Decimal `json:"qty"`
	Price    decimal.Decimal `json:"price"` // all in; zero when the quote failed
	CefiAsk  decimal.Decimal `json:"cefiAsk"`
	EdgeBps  *float64        `json:"edgeBps"`
	Bought   bool            `json:"bought"`
	Decision string          `json:"decision"` // bought, or why not
}

// TopUpView is the book's top-up for the management screen.
type TopUpView struct {
	Enabled    bool         `json:"enabled"`
	Available  bool         `json:"available"` // a DeFi venue is set up
	Listing    *DefiListing `json:"listing,omitempty"`
	ShortPct   *float64     `json:"shortPct"` // the position short, as a share of the max position change
	TriggerPct float64      `json:"triggerPct"`
	TargetPct  float64      `json:"targetPct"`
	// AskOverRefBps is how far the CeFi best ask sits over the reference: the free pre-check.
	AskOverRefBps *float64 `json:"askOverRefBps"`
	// Blocker is why no quote goes out now ("" means one would). NextCheckAt is when the check
	// interval next allows one.
	Blocker     string       `json:"blocker"`
	NextCheckAt *time.Time   `json:"nextCheckAt,omitempty"`
	Current     *TopUp       `json:"current,omitempty"`
	Last        *TopUpCheck  `json:"last,omitempty"`
	History     []TopUp      `json:"history"`
	Plan        *topUpPlanJS `json:"plan,omitempty"` // what a quote now would ask for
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
	force      bool // check now: the next step asks for a quote without the pre-check or the interval
	current    *TopUp
	last       *TopUpCheck
	history    []TopUp
	aside      decimal.Decimal // set aside in the ledger for the current top-up or arb
	asideAsset string          // what: USDC, or the base an arb's DeFi sale draws on ("" is USDC)
	releaseAt  time.Time       // give it back once balances are read after this
}

// allocRetryWait is how long a rejected allocation waits before its one retry: long enough for
// the exchange to settle the CeFi fills that made it look short. A var so tests can shorten it.
var allocRetryWait = time.Minute

// minSpend is the least a DeFi leg trades, in dollars: smaller amounts are sized up to it.
var minSpend = decimal.NewFromInt(minTopUpSpend)

// --- the decision ----------------------------------------------------------------------------------

type topUpInput struct {
	Params    Params // in base units
	Position  decimal.Decimal
	RefMid    decimal.Decimal
	BestAsk   *decimal.Decimal
	FreeQuote decimal.Decimal
	AvgCost   decimal.Decimal // what the short was sold at, on average
	Force     bool            // check now: no pre-check against the reference
}

type topUpPlan struct {
	Qty   decimal.Decimal // base asset to buy
	Spend decimal.Decimal // quote currency to spend on it, at the reference price
}

// planTopUp decides whether a book needs a top-up and whether a DeFi quote is worth asking for,
// using only what's free to know. It returns the plan, the position's short share of the max
// position change, the CeFi ask over the reference, and what stands in the way ("" if nothing).
func planTopUp(in topUpInput) (plan *topUpPlan, shortPct, askOverRef *float64, blocker string) {
	p := in.Params
	if in.BestAsk != nil && in.RefMid.IsPositive() {
		v := in.BestAsk.Sub(in.RefMid).Div(in.RefMid).Mul(tenK).InexactFloat64()
		askOverRef = &v
	}
	if !p.MaxPosition.IsPositive() {
		return nil, nil, askOverRef, "needs a max position change: the trigger and target are shares of it"
	}
	pct := in.Position.Neg().Div(p.MaxPosition).Mul(decimal.NewFromInt(100)).InexactFloat64()
	shortPct = &pct
	switch {
	case pct < p.TopUpTriggerPct:
		return nil, shortPct, askOverRef, fmt.Sprintf("position %.0f%% short, under the %.0f%% trigger", max(pct, 0), p.TopUpTriggerPct)
	case in.BestAsk == nil:
		return nil, shortPct, askOverRef, "no CeFi ask to compare DeFi with"
	case !in.RefMid.IsPositive():
		return nil, shortPct, askOverRef, "no reference price"
	case !in.Force && p.TopUpRefCheckBps > 0 && *askOverRef < p.TopUpRefCheckBps:
		// The short sold well over the reference is worth a quote too: buying back on DeFi near the
		// reference takes that profit (see judgeQuote).
		avgOver := 0.0
		if in.AvgCost.IsPositive() {
			avgOver = in.AvgCost.Sub(in.RefMid).Div(in.RefMid).Mul(tenK).InexactFloat64()
		}
		if avgOver < p.TopUpRefCheckBps {
			return nil, shortPct, askOverRef, fmt.Sprintf("CeFi ask only %.0f bps and the average sale %.0f bps over the reference (pre-check needs %.0f)", *askOverRef, avgOver, p.TopUpRefCheckBps)
		}
	}
	// Buy back from where the position is to the target.
	target := p.MaxPosition.Mul(decimal.NewFromFloat(p.TopUpTargetPct / 100)).Neg()
	qty := target.Sub(in.Position)
	if p.TopUpMaxSize.IsPositive() {
		qty = decimal.Min(qty, p.TopUpMaxSize)
	}
	spend := qty.Mul(in.RefMid)
	if spend.GreaterThan(in.FreeQuote) {
		spend = in.FreeQuote
		qty = spend.Div(in.RefMid)
	}
	if spend.LessThan(minSpend) {
		if in.FreeQuote.LessThan(minSpend) {
			return nil, shortPct, askOverRef, "no free USDC to pay for a top-up"
		}
		// Short by less than $1's worth: buy the $1 minimum, a hair past the target.
		spend, qty = minSpend, minSpend.Div(in.RefMid)
	}
	return &topUpPlan{Qty: qty, Spend: spend.Round(2)}, shortPct, askOverRef, ""
}

// judgeQuote decides on a DeFi quote: buy, or why not. edge is how far the DeFi price sits under
// the CeFi best ask, in bps of the DeFi price. The edge is met either way:
//   - under the CeFi ask by TopUpMinEdgeBps: cheaper than buying the base back on CeFi, or
//   - under what the short sold at by TopUpMinEdgeBps, and not over the CeFi ask: it takes the
//     short's profit, at no worse a price than CeFi's.
func judgeQuote(q DefiQuote, ask decimal.Decimal, p Params, position, avgCost decimal.Decimal) (edge *float64, reason string) {
	price := q.Price()
	if price.IsPositive() && ask.IsPositive() {
		v := ask.Sub(price).Div(price).Mul(tenK).InexactFloat64()
		edge = &v
	}
	switch {
	case !q.Executable:
		return edge, "the gateway returned a quote it can't execute"
	case len(q.Issues) > 0:
		return edge, "the gateway flagged the quote: " + strings.Join(q.Issues, "; ")
	case !price.IsPositive():
		return edge, "the quote buys nothing"
	case !ask.IsPositive():
		return edge, "no CeFi ask to compare with"
	case *edge < p.TopUpMinEdgeBps && !(*edge >= 0 && underAvgSale(price, position, avgCost) >= p.TopUpMinEdgeBps):
		why := fmt.Sprintf("DeFi %s is %.0f bps under the CeFi ask %s", price.StringFixed(4), *edge, ask)
		if position.IsNegative() && avgCost.IsPositive() {
			why += fmt.Sprintf(" and %.0f bps under the average sale %s", underAvgSale(price, position, avgCost), avgCost.StringFixed(4))
		}
		return edge, fmt.Sprintf("%s; needs %.0f", why, p.TopUpMinEdgeBps)
	case p.TopUpBelowAvgSale && position.IsNegative() && avgCost.IsPositive() && !price.LessThan(avgCost):
		return edge, fmt.Sprintf("DeFi %s isn't under the average sale price %s", price.StringFixed(4), avgCost.StringFixed(4))
	}
	return edge, ""
}

// underAvgSale is how far price sits under what a short sold at, in bps of price; 0 when not short.
func underAvgSale(price, position, avgCost decimal.Decimal) float64 {
	if !position.IsNegative() || !avgCost.IsPositive() || !price.IsPositive() {
		return 0
	}
	return avgCost.Sub(price).Div(price).Mul(tenK).InexactFloat64()
}

// --- the loop ---------------------------------------------------------------------------------------

// runTopUps steps the book's top-up once a second, apart from the quote loop: DeFi calls take
// seconds, and the quotes mustn't wait on them.
func (e *Engine) runTopUps(ctx context.Context) {
	tick := time.NewTicker(topUpTick)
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
		e.stepArb(ctx) // waits its turn if the top-up just took the slot
	case time.Since(cur.checkedAt) < topUpPollEvery:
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
	in := topUpInput{Position: e.pos.qty, BestAsk: e.bestAsk, FreeQuote: e.ledger.Free(e.market.QuoteAssetID), AvgCost: e.pos.avgCost}
	if e.ref != nil {
		in.RefMid = e.ref.Mid
	}
	in.Params = e.params.InBase(in.RefMid)
	return in
}

// topUpBlockerLocked is what holds a top-up back before planning: off, no DeFi, the book.
func (e *Engine) topUpBlockerLocked() string {
	st := &e.topUp
	switch {
	case e.defi == nil:
		return "no DeFi venue: needs an API key (or paper mode)"
	case !e.params.TopUp:
		return "off"
	case st.current != nil:
		return "a DeFi " + st.current.label() + " is in progress"
	case e.arb.run != nil:
		return "an arb is " + arbStage(e.arb.run.side)
	case e.arb.freeing != nil:
		return "an arb is " + StageFreeingBase
	case st.listing == nil && st.listingErr != "":
		return st.listingErr
	}
	if halt, _ := e.haltReasonLocked(); halt != "" {
		return "book not quoting: " + halt
	}
	return ""
}

func (e *Engine) checkTopUp(ctx context.Context) {
	e.mu.Lock()
	st := &e.topUp
	if e.defi == nil || !e.params.TopUp {
		st.force = false
		e.mu.Unlock()
		return
	}
	// Find the DeFi listing once (and again a minute after a failure).
	if st.listing == nil && time.Since(st.listingAt) > listingRetry {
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
	if e.topUpBlockerLocked() != "" || st.listing == nil {
		e.mu.Unlock()
		return
	}
	in := e.topUpInputLocked()
	force := st.force
	st.force = false
	in.Force = force
	plan, _, _, blocker := planTopUp(in)
	if blocker != "" || (!force && time.Since(st.lastQuote) < time.Duration(e.params.TopUpCheckSecs)*time.Second) {
		if force {
			e.eventLocked("info", "DeFi top-up: check now didn't ask for a quote: "+blocker)
		}
		e.mu.Unlock()
		return
	}
	if ok, _ := e.defiBudget.Take(); !ok {
		if force {
			e.eventLocked("info", "DeFi top-up: check now didn't ask for a quote: no DeFi quote left in the budget")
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
		check.CefiAsk = *e.bestAsk // measured against the ask now, not when the quote was asked for
	}
	st.last = check
	if err != nil {
		e.releaseAsideLocked()
		check.Decision = "quote failed: " + err.Error()
		if isRateLimitErr(err) {
			d := e.defiBudget.Limited()
			e.eventLocked("warn", fmt.Sprintf("DeFi quote rate limited (%v); every book's top-ups wait %s", err, d))
		} else {
			e.eventLocked("warn", "DeFi top-up: "+check.Decision)
		}
		e.mu.Unlock()
		return
	}
	check.Qty, check.Price = q.Receive, q.Price()
	edge, reason := judgeQuote(q, check.CefiAsk, e.params, e.pos.qty, e.pos.avgCost)
	check.EdgeBps = edge
	if reason != "" {
		e.releaseAsideLocked()
		check.Decision = reason
		e.eventLocked("info", "DeFi top-up: not buying: "+reason)
		e.mu.Unlock()
		return
	}
	check.Bought, check.Decision = true, "bought"
	cur := &TopUp{
		OrderID: q.OrderID, Stage: StageBuying, StartedAt: time.Now(), checkedAt: time.Now(),
		Spend: q.Spend, Qty: q.Receive, Fee: q.Fee, CefiAsk: check.CefiAsk, EdgeBps: *edge,
	}
	cur.Price = cur.priceBeforeFee()
	st.current = cur
	e.mu.Unlock()

	err = e.defi.Execute(ctx, q)

	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.releaseAsideLocked()
		check.Bought, check.Decision = false, "execute failed: "+err.Error()
		e.finishTopUpLocked(cur, StageFailed, "DeFi order not executed: "+err.Error())
		return
	}
	e.stats.TopUps++
	e.eventLocked("take", fmt.Sprintf("DeFi top-up: buying %s %s for %s %s on %s, %.0f bps under the CeFi ask %s",
		cur.Qty.StringFixed(6), e.market.BaseSymbol, cur.Spend.StringFixed(2), QuoteUnit(e.market.QuoteSymbol), chainName(listing), cur.EdgeBps, cur.CefiAsk))
}

func (e *Engine) followTopUpOrder(ctx context.Context, cur *TopUp) {
	o, err := e.defi.Order(ctx, cur.OrderID)
	e.mu.Lock()
	cur.checkedAt = time.Now()
	switch {
	case err != nil && time.Since(cur.StartedAt) > topUpGiveUp:
		e.releaseAsideLocked()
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
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("%s but allocating it failed (%v); the %s is in the wallet: allocate it from the console's Balances panel", did, err, asset))
		return
	}
	cur.AllocationID, cur.checkedAt = a.ID, time.Now()
	cur.allocListing, cur.allocAmount = listing, amount
	e.eventLocked("info", fmt.Sprintf("DeFi %s: %s at %s; allocating the %s to CeFi", cur.label(), did, cur.Price.StringFixed(4), asset))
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
			e.eventLocked("warn", fmt.Sprintf("DeFi %s: allocation %s; trying the %s again in %s, once recent CeFi fills have settled", cur.label(), why, asset, allocRetryWait))
			return
		}
		e.finishTopUpLocked(cur, StageFailed, fmt.Sprintf("allocation %s; the %s is in the wallet: allocate it from the console's Balances panel", why, asset))
		return
	}
	// What came from DeFi is in CeFi now: lift any hold-back on it, and read balances now rather
	// than at the next 10-second read, so the orders can use it.
	if cur.Kind == ArbDefiSellKind {
		e.ledger.Trust(e.market.QuoteAssetID)
	} else {
		e.ledger.Trust(e.market.BaseAssetID)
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
	edge := fmt.Sprintf("%.0f bps under the CeFi ask", cur.EdgeBps)
	if cur.Kind == ArbDefiBuyKind {
		edge = fmt.Sprintf("%.0f bps under the CeFi bid it sold at, after fees", cur.EdgeBps)
	}
	e.finishTopUpLocked(cur, StageDone, fmt.Sprintf("bought %s %s at %s, %s, and allocated it to CeFi", qty, e.market.BaseSymbol, cur.Price.StringFixed(4), edge))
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
	e.pos.fees = e.pos.fees.Add(fee)
	e.stats.Fills++
	if e.journal != nil {
		e.journal.AddDefi(e.market, f, cur.CefiAsk, kind, benchmark)
	}
	e.topUp.releaseAt = time.Now()
	e.ledger.MarkDirty()
	e.eventLocked("fill", fmt.Sprintf("%s %s %s @ %s (DeFi %s, fee %s %s)", side, f.Qty, e.market.BaseSymbol, f.Price.StringFixed(4), cur.label(), fee.StringFixed(4), e.market.QuoteSymbol))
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
	e.eventLocked(kind, "DeFi "+cur.label()+" "+stage+": "+result)
}

// topUpViewLocked is the book's top-up for the management screen.
func (e *Engine) topUpViewLocked() *TopUpView {
	st := &e.topUp
	v := &TopUpView{
		Enabled: e.params.TopUp, Available: e.defi != nil, Listing: st.listing,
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
	plan, shortPct, askOverRef, blocker := planTopUp(in)
	v.ShortPct, v.AskOverRefBps = shortPct, askOverRef
	if b := e.topUpBlockerLocked(); b != "" {
		blocker = b
	} else if st.listing == nil {
		blocker = "looking up the DeFi listing"
	}
	if plan != nil {
		v.Plan = &topUpPlanJS{Qty: plan.Qty, Spend: plan.Spend}
	}
	if blocker == "" {
		next := st.lastQuote.Add(time.Duration(e.params.TopUpCheckSecs) * time.Second)
		budget := e.defiBudget.Status()
		switch {
		case time.Now().Before(next):
			v.NextCheckAt = &next
			blocker = fmt.Sprintf("next check in %ds", int(time.Until(next).Seconds()+0.999))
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

func chainName(l DefiListing) string {
	if l.Chain == "" {
		return "DeFi"
	}
	return l.Chain
}

// CheckDefiNow asks for a DeFi quote on the book's next step, for the arb ("arb") or the top-up
// ("topup"), without waiting for the free pre-check against the reference, the arb's linger or the
// check interval. The quote still decides: it trades only if the DeFi price pays after fees, as any
// check. It says why not when it can't ask now: the feature off, something in progress, nothing to
// size (a top-up still needs the position short of its trigger), or no quote left in the budget.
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
		if blocker = e.topUpBlockerLocked(); blocker == "" {
			in := e.topUpInputLocked()
			in.Force = true
			_, _, _, blocker = planTopUp(in)
		}
	default:
		return fmt.Errorf("check now is for arb or topup, not %q", what)
	}
	if b := e.defiBudget.Status(); blocker == "" && (b.PausedMs > 0 || b.UsedMin >= b.PerMin) {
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
	e.eventLocked("info", "DeFi "+map[string]string{"arb": "arb", "topup": "top-up"}[what]+": check now asked for")
	return nil
}
