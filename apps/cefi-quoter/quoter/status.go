package quoter

import (
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
)

// Status is everything the management API shows about one book right now.
type Status struct {
	Market    Market           `json:"market"`
	Enabled   bool             `json:"enabled"`
	State     string           `json:"state"` // quoting, waiting or stopped
	Reason    string           `json:"reason,omitempty"`
	Params    Params           `json:"params"`
	Reference *Price           `json:"reference"`
	BestBid   *decimal.Decimal `json:"bestBid"`
	BestAsk   *decimal.Decimal `json:"bestAsk"`
	Mid       *decimal.Decimal `json:"mid"` // reference after skew
	SkewBps   float64          `json:"skewBps"`
	Position  PositionStatus   `json:"position"`
	Balances  BalanceStatus    `json:"balances"`
	Stock     *Stock           `json:"stock,omitempty"` // the base asset on CeFi against the target; nil until it can be told
	Orders    []OrderStatus    `json:"orders"`
	Targets   []Target         `json:"targets"`
	Stats     Stats            `json:"stats"`
	Events    []Event          `json:"events"`
	Warnings  []string         `json:"warnings"`
	Taking    *TakeView        `json:"taking"`         // how close each side is to a take
	Fees      FeeStatus        `json:"fees"`           // the rates this book prices with, and their source
	Cash      *Stock           `json:"cash,omitempty"` // the quote currency it can bid with, against its target
	TopUp     *TopUpView       `json:"topUp"`          // buying the base asset back on DeFi
	Arb       *ArbView         `json:"arb"`            // selling into a CeFi bid over DeFi, buying back there
	// Blend is the reference's sources right now: each one's price, its part in the blend, and
	// anything that looks like a corporate action. Set by the desk.
	Blend *reference.BlendView `json:"blend,omitempty"`
	// Token is what the token's contract says one is worth in shares, for a token that has one.
	Token *TokenView `json:"token,omitempty"`
}

type Price struct {
	Mid   decimal.Decimal `json:"mid"`
	Bid   decimal.Decimal `json:"bid"`
	Ask   decimal.Decimal `json:"ask"`
	AgeMs int64           `json:"ageMs"`
}

type PositionStatus struct {
	Qty         decimal.Decimal `json:"qty"`
	AvgCost     decimal.Decimal `json:"avgCost"`
	RealizedPnl decimal.Decimal `json:"realizedPnl"` // before fees
	// Unrealized marks the open position to the reference mid.
	UnrealizedPnl decimal.Decimal `json:"unrealizedPnl"`
	// Fees is what the exchange charged for the fills counted here, as far as they're known yet.
	Fees decimal.Decimal `json:"fees"`
	// Exit is what closing the position now would fetch against the exchange's book; nil when
	// flat, or with no book to price it against.
	Exit *Exit `json:"exit"`
	// Limit is the max position change in base and the room left under it each way; nil when
	// the book has no limit, or no price to convert one set in dollars.
	Limit       *PositionLimit  `json:"limit"`
	VolumeBase  decimal.Decimal `json:"volumeBase"`
	VolumeQuote decimal.Decimal `json:"volumeQuote"`
	// Vwap is the average buy and sell price after fees, DeFi buys included, since Since, or since
	// the quoter began keeping it if that's later. Vwap24h is the same over the last day.
	Vwap    *Vwap `json:"vwap"`
	Vwap24h *Vwap `json:"vwap24h"`
	// Since is when the position started counting: the book's first start, or its last reset.
	// It carries across restarts.
	Since time.Time `json:"since"`
}

// PositionLimit is how far the position may still move each way under the max position change.
type PositionLimit struct {
	Max decimal.Decimal `json:"max"` // in base
	// Target says it's measured from the quoting inventory (Exposure), Off being how far over (+) or
	// under (-) it the book is; else from where the position started. Ratio is what the skew follows.
	Target   bool            `json:"target"`
	Off      decimal.Decimal `json:"off"`
	Ratio    float64         `json:"ratio"`
	BuyRoom  decimal.Decimal `json:"buyRoom"`  // more it may buy
	SellRoom decimal.Decimal `json:"sellRoom"` // more it may sell
}

// BalanceStatus is this book's view of the shared balances. Free is shared by every book on the
// asset; Budget and Held are this book's own.
type BalanceStatus struct {
	// Kept is what no order may use: the minimum inventory, and the USDC reserve. Free leaves it out.
	KeptBase    decimal.Decimal `json:"keptBase"`
	KeptQuote   decimal.Decimal `json:"keptQuote"`
	FreeBase    decimal.Decimal `json:"freeBase"`
	FreeQuote   decimal.Decimal `json:"freeQuote"`
	BudgetBase  decimal.Decimal `json:"budgetBase"`
	BudgetQuote decimal.Decimal `json:"budgetQuote"`
	HeldBase    decimal.Decimal `json:"heldBase"`
	HeldQuote   decimal.Decimal `json:"heldQuote"`
	ReadAt      *time.Time      `json:"readAt"`
}

type OrderStatus struct {
	ExternalID   string           `json:"externalId"`
	OrderID      string           `json:"orderId,omitempty"`
	Side         Side             `json:"side"`
	Level        int              `json:"level"` // -1 for a take
	Take         bool             `json:"take,omitempty"`
	Price        decimal.Decimal  `json:"price"`
	Qty          decimal.Decimal  `json:"qty"`
	Leaves       decimal.Decimal  `json:"leaves"`
	Executed     decimal.Decimal  `json:"executed"`
	PendingPrice *decimal.Decimal `json:"pendingPrice,omitempty"`
	PendingQty   *decimal.Decimal `json:"pendingQty,omitempty"`
	Status       string           `json:"status"`
	AgeMs        int64            `json:"pendingMs,omitempty"`
}

func (e *Engine) Status() Status {
	orders := e.book.Snapshot()
	e.mu.Lock()
	defer e.mu.Unlock()

	reason, _ := e.haltReasonLocked()
	state := "quoting"
	switch {
	case !e.enabled:
		state = "stopped"
	case reason != "":
		state = "waiting"
	}
	s := Status{
		Market:   e.market,
		Enabled:  e.enabled,
		State:    state,
		Reason:   reason,
		Params:   e.params,
		BestBid:  e.bestBid,
		BestAsk:  e.bestAsk,
		SkewBps:  e.lastLadder.SkewBps,
		Stats:    e.stats,
		Events:   append([]Event(nil), e.events...),
		Orders:   []OrderStatus{},
		Targets:  append(append([]Target{}, e.lastLadder.Bids...), e.lastLadder.Asks...),
		Warnings: []string{},
		Taking:   e.takeView,
		Fees:     e.feesLocked(e.params),
		Stock:    e.stockLocked(),
		Cash:     e.cashLocked(),
		TopUp:    e.topUpViewLocked(),
		Arb:      e.arbViewLocked(),
	}
	if e.ref != nil {
		s.Reference = &Price{Mid: e.ref.Mid, Bid: e.ref.Bid, Ask: e.ref.Ask, AgeMs: time.Since(e.ref.Time).Milliseconds()}
		if e.lastLadder.Mid.IsPositive() {
			m := e.lastLadder.Mid
			s.Mid = &m
		}
	}
	if e.params.ModifyThresholdBps > e.params.SpreadBps {
		s.Warnings = append(s.Warnings, "the modify threshold is wider than the spread, so an order can lag its target by more than the spread and sit on the wrong side of the mid; lower modifyThresholdBps or widen spreadBps")
	}
	if e.params.TopUp && (e.defi != nil || e.params.TopUpBook) {
		if !e.params.TopUpInventory.IsPositive() {
			s.Warnings = append(s.Warnings, "the top-up is on but buys nothing until topUpInventory says how much inventory to quote with")
		}
	}
	p := e.pos
	s.Position = PositionStatus{Qty: p.qty, AvgCost: p.avgCost, RealizedPnl: p.realized, Fees: p.fees, VolumeBase: p.volBase, VolumeQuote: p.volQuote, Since: e.since}
	s.Position.Vwap, s.Position.Vwap24h = e.vwapsLocked(time.Now())
	if e.ref != nil && !p.qty.IsZero() {
		s.Position.UnrealizedPnl = e.ref.Mid.Sub(p.avgCost).Mul(p.qty)
	}
	s.Position.Exit = e.exitLocked(orders)
	if e.ref != nil && e.ref.Mid.IsPositive() {
		s.Position.Limit = e.positionLimitLocked()
	}
	s.Balances = BalanceStatus{
		KeptBase: e.ledger.Kept(e.market.BaseAssetID), KeptQuote: e.ledger.Kept(e.market.QuoteAssetID),
		FreeBase: e.ledger.Free(e.market.BaseAssetID), FreeQuote: e.ledger.Free(e.market.QuoteAssetID),
		BudgetBase: e.budgetBase, BudgetQuote: e.budgetQuote,
	}
	if t := e.ledger.ReadAt(); !t.IsZero() {
		s.Balances.ReadAt = &t
	}
	for _, o := range orders {
		os := OrderStatus{
			ExternalID: o.ExternalID, OrderID: o.OrderID, Side: o.Side, Level: o.Level, Take: o.Take,
			Price: o.Price, Qty: o.Qty, Leaves: o.Leaves, Executed: o.Executed,
			PendingPrice: o.PendingPrice, PendingQty: o.PendingQty, Status: o.Status(),
		}
		if o.InFlight != None {
			os.AgeMs = time.Since(o.SentAt).Milliseconds()
		}
		s.Orders = append(s.Orders, os)
		if o.Side == Buy {
			s.Balances.HeldQuote = s.Balances.HeldQuote.Add(o.Hold())
		} else {
			s.Balances.HeldBase = s.Balances.HeldBase.Add(o.Hold())
		}
	}
	if mid := e.lastLadder.Mid; mid.IsPositive() {
		if len(e.lastLadder.Bids) == 0 {
			s.Warnings = append(s.Warnings, "no bids: "+e.emptySideReasonLocked(Buy, mid))
		}
		if len(e.lastLadder.Asks) == 0 {
			s.Warnings = append(s.Warnings, "no asks: "+e.emptySideReasonLocked(Sell, mid))
		}
	}
	return s
}

func (e *Engine) positionLimitLocked() *PositionLimit {
	p := e.params.InBase(e.ref.Mid)
	x := e.exposureLocked(p)
	if !x.Target && !p.MaxPosition.IsPositive() {
		return nil
	}
	l := &PositionLimit{Max: p.MaxPosition, Target: x.Target, Off: x.Off, Ratio: x.Ratio}
	if x.BuyRoom != nil {
		l.BuyRoom = *x.BuyRoom
	}
	if x.SellRoom != nil {
		l.SellRoom = *x.SellRoom
	} else {
		l.SellRoom = e.workingStockLocked(p) // only running out stops the asks
	}
	return l
}

// exitLocked prices closing the position against the exchange's book, leaving out the book's own
// resting orders on the side it would trade into. Without a usable depth book it uses the best bid
// or ask alone.
func (e *Engine) exitLocked(orders []Order) *Exit {
	q := e.pos.qty
	if q.IsZero() {
		return nil
	}
	long := q.IsPositive()
	into := Buy // a long sells into the bids
	if !long {
		into = Sell // a short buys from the asks
	}
	own := map[string]decimal.Decimal{}
	for _, o := range orders {
		if o.Side == into && o.Leaves.IsPositive() {
			own[o.Price.String()] = own[o.Price.String()].Add(o.Leaves)
		}
	}
	levels, source := []depthLevel(nil), "depth"
	if e.depth.ok {
		levels = e.depth.levels(into)
	} else {
		source = "top"
		if long && e.bestBid != nil {
			levels = []depthLevel{{price: *e.bestBid, qty: e.bestBidQty}}
		} else if !long && e.bestAsk != nil {
			levels = []depthLevel{{price: *e.bestAsk, qty: e.bestAskQty}}
		}
	}
	x, ok := exitAgainst(levels, own, q.Abs(), e.pos.avgCost, long)
	if !ok {
		return nil
	}
	x.Source = source
	return &x
}

// emptySideReasonLocked says which limit leaves a side with no level: the max position change or the
// budget, whichever can't fit one minimum-size order (the exchange's $1 minimum) at this price.
func (e *Engine) emptySideReasonLocked(side Side, mid decimal.Decimal) string {
	set, base, quote := e.params, e.market.BaseSymbol, e.market.QuoteSymbol
	p := set.InBase(mid)
	minSize := MinSize(mid)
	minUSD := minSize.Mul(mid).StringFixed(2)
	// Sizes are quoted back in the unit the book is set to, so the numbers match the form.
	unit, minText := base, minSize.String()+" "+base+", about $"+minUSD
	if set.SizeUnit == SizeInQuote {
		unit, minText = QuoteUnit(quote), "about $"+minUSD
	}
	least := minSize.String()
	if set.SizeUnit == SizeInQuote {
		least = minSize.Mul(mid).Ceil().String()
	}
	if p.QuoteSize.LessThan(minSize) {
		return fmt.Sprintf("quoteSize %s %s is under one minimum order (%s) at this price; raise it to at least %s", set.QuoteSize, unit, minText, least)
	}
	x := e.exposureLocked(p)
	if p.MaxPosition.IsPositive() && !x.Target {
		if p.MaxPosition.LessThan(minSize) {
			return fmt.Sprintf("max position change %s %s is less than one minimum order (%s) at this price, so no level fits under it; raise it to at least %s", set.MaxPosition, unit, minText, least)
		}
		room := p.MaxPosition.Sub(e.pos.qty)
		if side == Sell {
			room = p.MaxPosition.Add(e.pos.qty)
		}
		if room.LessThan(minSize) {
			return fmt.Sprintf("the max position change is reached (%s %s bought minus sold since %s, limit ±%s %s); it quotes again once the other side fills. To quote sooner, set Quoting inventory, so the book is measured by what it holds, or raise the limit", e.pos.qty, base, e.since.Local().Format("Jan 2 15:04"), set.MaxPosition, unit)
		}
	}
	if side == Buy && x.BuyRoom != nil && x.BuyRoom.LessThan(minSize) {
		return fmt.Sprintf("the book has %s %s over its quoting inventory, the most it may (max position change %s %s)", x.Off, base, set.MaxPosition, unit)
	}
	if side == Buy && e.budgetQuote.LessThan(minSize.Mul(mid)) {
		return fmt.Sprintf("the bids may hold %s %s, under one minimum order (about $%s); add %s or raise maxQuoteAlloc", e.budgetQuote.StringFixed(2), QuoteUnit(quote), minUSD, quote)
	}
	if side == Sell && p.MinInventory.IsPositive() && e.workingStockLocked(p).LessThan(minSize) {
		return fmt.Sprintf("only the %s %s it always keeps is left (minInventory)", p.MinInventory.StringFixed(6), base)
	}
	if side == Sell && e.budgetBase.LessThan(minSize) {
		return fmt.Sprintf("the asks may hold %s %s, under one minimum order (%s %s); add %s or raise the base allocation", e.budgetBase, base, minSize, base, base)
	}
	return "no level fits the size, max position change and budget"
}

// Summary is one line per book for the book list.
type Summary struct {
	Market    Market           `json:"market"`
	Enabled   bool             `json:"enabled"`
	State     string           `json:"state"`
	Reason    string           `json:"reason,omitempty"`
	Reference *decimal.Decimal `json:"reference"`
	Position  decimal.Decimal  `json:"position"`
	Fees      decimal.Decimal  `json:"fees"`
	Exit      *Exit            `json:"exit"`
	Limit     *PositionLimit   `json:"limit"`
	// AvgCost and PositionSince explain the open PnL: (reference − avg cost) × position, counting
	// the book's own fills since PositionSince.
	AvgCost       decimal.Decimal `json:"avgCost"`
	PositionSince time.Time       `json:"positionSince"`
	RealizedPnl   decimal.Decimal `json:"realizedPnl"`
	UnrealizedPnl decimal.Decimal `json:"unrealizedPnl"`
	Orders        int             `json:"orders"`
	Fills         int             `json:"fills"`
	HeldBase      decimal.Decimal `json:"heldBase"`
	HeldQuote     decimal.Decimal `json:"heldQuote"`
	BudgetBase    decimal.Decimal `json:"budgetBase"`
	BudgetQuote   decimal.Decimal `json:"budgetQuote"`
	MaxQuoteAlloc decimal.Decimal `json:"maxQuoteAlloc"`
	MaxBaseAlloc  decimal.Decimal `json:"maxBaseAlloc"`
	VolumeQuote   decimal.Decimal `json:"volumeQuote"`
	// As in PositionStatus.
	Vwap       *Vwap `json:"vwap"`
	Vwap24h    *Vwap `json:"vwap24h"`
	Stats      Stats `json:"stats"`
	BaseCapped bool  `json:"-"`
	// What the book is quoting against the exchange right now: the best bid and ask (EBBO), the
	// skewed mid its ladder centres on, the skew and its cap, its own resting quotes (takes left
	// out) and how close each side is to a take.
	BestBid    *decimal.Decimal `json:"bestBid"`
	BestAsk    *decimal.Decimal `json:"bestAsk"`
	Mid        *decimal.Decimal `json:"mid"`
	SkewBps    float64          `json:"skewBps"`
	SkewMaxBps float64          `json:"skewMaxBps"`
	Quotes     []OrderStatus    `json:"quotes"`
	Taking     *TakeView        `json:"taking"`
	// Stock is how much of the base asset is on CeFi against what the book works with, whether or not
	// top-ups are on. nil until it can be told.
	Stock *Stock `json:"stock,omitempty"`
	// Cash is the same for the quote currency: what the book can bid with against its cap.
	Cash *Stock `json:"cash,omitempty"`
	// TopUp is where the book's top-up stands, for the desk's quoting table: nil without a
	// DeFi venue, unless topUpBook lets it buy on CeFi.
	TopUp *TopUpSummary `json:"topUp,omitempty"`
	// Arb is where the book's DeFi arb stands, for the same table: nil without a DeFi venue.
	Arb *ArbView `json:"arb,omitempty"`
}

// TopUpSummary is a book's top-up in brief: how much of its inventory is gone against the
// trigger, what it's doing now, and its last quote's ask against the most allowed. The book's own screen has the rest.
type TopUpSummary struct {
	Enabled    bool     `json:"enabled"`
	GonePct    *float64 `json:"gonePct"`
	TriggerPct float64  `json:"triggerPct"`
	// MaxPremiumBps is the furthest over the reference the ask that pays for a top-up may be.
	MaxPremiumBps float64     `json:"maxPremiumBps"`
	Blocker       string      `json:"blocker"`
	NextCheckAt   *time.Time  `json:"nextCheckAt,omitempty"`
	Current       *TopUp      `json:"current,omitempty"`
	Last          *TopUpCheck `json:"last,omitempty"`
}

// Stock is a book's base asset on CeFi against its target inventory: topUpInventory, or with that
// unset the max position change, which is what a flat book needs to go on selling up to its limit.
type Stock struct {
	Have    decimal.Decimal `json:"have"` // over what's kept
	Kept    decimal.Decimal `json:"kept"` // of the base asset, whatever happens (minInventory)
	Target  decimal.Decimal `json:"target"`
	Basis   string          `json:"basis"`   // the parameter Target is from
	LeftPct float64         `json:"leftPct"` // 0 to 100
	// LowPct is what's left at the top-up trigger, and RefillPct what a top-up refills to.
	LowPct    float64 `json:"lowPct"`
	RefillPct float64 `json:"refillPct"`
}

func (e *Engine) stockLocked() *Stock {
	if e.ref == nil || !e.ref.Mid.IsPositive() || !e.ledger.Fetched(e.market.BaseAssetID) {
		return nil
	}
	p := e.params.InBase(e.ref.Mid)
	basis := "topUpInventory"
	if !p.TopUpInventory.IsPositive() {
		p.TopUpInventory, basis = p.MaxPosition, "maxPosition"
	}
	have := e.workingStockLocked(p)
	gone := inventoryGone(p, have)
	if gone == nil {
		return nil // neither is set
	}
	return &Stock{Have: have, Kept: decimal.Min(p.MinInventory, e.ledger.Inventory(e.market.BaseAssetID)), Target: p.TopUpInventory, Basis: basis, LeftPct: 100 - *gone, LowPct: 100 - p.TopUpTriggerPct, RefillPct: 100 - p.TopUpTargetPct}
}

// cashLocked is what the book can bid with, what its bids hold plus what's free in the shared ledger
// up to its cap, against that cap (maxQuoteAlloc). With no cap the target is the value of its target
// inventory: enough to buy one load of it. Books share the free balance, so each counts all of it.
func (e *Engine) cashLocked() *Stock {
	p := e.params
	if !e.ledger.Fetched(e.market.QuoteAssetID) {
		return nil
	}
	s := &Stock{Target: p.MaxQuoteAlloc, Basis: "maxQuoteAlloc", LowPct: 100 - p.TopUpTriggerPct, RefillPct: 100 - p.TopUpTargetPct}
	if !s.Target.IsPositive() {
		base := e.stockLocked()
		if base == nil {
			return nil
		}
		s.Target, s.Basis = base.Target.Mul(e.ref.Mid), base.Basis
	}
	s.Have = e.ledger.Budget(e.book, e.market.QuoteAssetID, p.MaxQuoteAlloc)
	s.LeftPct = min(s.Have.Div(s.Target).InexactFloat64()*100, 100)
	return s
}

func (e *Engine) Summary() Summary {
	s := e.Status()
	out := Summary{
		Market: s.Market, Enabled: s.Enabled, State: s.State, Reason: s.Reason,
		Position: s.Position.Qty, AvgCost: s.Position.AvgCost, PositionSince: s.Position.Since,
		Fees: s.Position.Fees, Exit: s.Position.Exit, Limit: s.Position.Limit,
		RealizedPnl: s.Position.RealizedPnl, UnrealizedPnl: s.Position.UnrealizedPnl,
		Orders: len(s.Orders), Fills: s.Stats.Fills, HeldBase: s.Balances.HeldBase, HeldQuote: s.Balances.HeldQuote,
		BudgetBase: s.Balances.BudgetBase, BudgetQuote: s.Balances.BudgetQuote,
		MaxQuoteAlloc: s.Params.MaxQuoteAlloc, MaxBaseAlloc: s.Params.MaxBaseAlloc,
		BaseCapped:  s.Params.MaxBaseAlloc.IsPositive(),
		VolumeQuote: s.Position.VolumeQuote, Stats: s.Stats,
		Vwap: s.Position.Vwap, Vwap24h: s.Position.Vwap24h,
		BestBid: s.BestBid, BestAsk: s.BestAsk, Mid: s.Mid, SkewBps: s.SkewBps, SkewMaxBps: s.Params.SkewBps,
		Quotes: []OrderStatus{}, Taking: s.Taking, Stock: s.Stock, Cash: s.Cash,
	}
	if t := s.TopUp; t != nil && t.Available {
		out.TopUp = &TopUpSummary{
			Enabled: t.Enabled, GonePct: t.GonePct, TriggerPct: t.TriggerPct, MaxPremiumBps: s.Params.TopUpMaxPremiumBps,
			Blocker: t.Blocker, NextCheckAt: t.NextCheckAt, Current: t.Current, Last: t.Last,
		}
	}
	if a := s.Arb; a != nil && a.Available {
		out.Arb = a
	}
	for _, o := range s.Orders {
		if !o.Take {
			out.Quotes = append(out.Quotes, o)
		}
	}
	if s.Reference != nil {
		m := s.Reference.Mid
		out.Reference = &m
	}
	return out
}
