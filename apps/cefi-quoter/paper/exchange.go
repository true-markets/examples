// Package paper is a pretend exchange for trying the quoter without an API key or real funds.
// It prices every book off the live Coinbase reference: an order fills when Coinbase's market
// trades through it (a bid fills once Coinbase's ask is at or below it, an ask once Coinbase's bid
// is at or above it). Balances and holds are simulated the way the exchange does them, shared by
// every book, including rejecting an order or a modify that needs more than is free.
//
// The exchange's best bid and offer are the reference's (with its sizes), published as EBBO the
// way the WebSocket does. A take (IOC) fills against them at once, up to the size shown, and the
// rest is canceled.
//
// It answers every request with the same drop-copy messages the real exchange sends, so the
// quoter runs exactly the code it runs live. Fills are charged MakerFeeBps or TakerFeeBps out of
// the quote balance, and listed with their fee the way GET /orders/trade lists them. Each tick
// also goes out as a one-level DEPTH snapshot.
package paper

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/quoter"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

type order struct {
	externalID string
	id         string
	symbol     string
	base       string // asset ids, which in paper mode are the asset symbols
	quote      string
	side       string
	price      decimal.Decimal
	qty        decimal.Decimal
	executed   decimal.Decimal
}

func (o *order) leaves() decimal.Decimal { return o.qty.Sub(o.executed) }

// hold is what the order ties up, and in which asset.
func (o *order) hold() (string, decimal.Decimal) {
	if o.side == "BUY" {
		return o.quote, o.leaves().Mul(o.price)
	}
	return o.base, o.leaves()
}

// Exchange is the paper exchange. It is a quoter.Venue, and Transport makes a quoter.Transport for
// each book.
type Exchange struct {
	// QuoteAsset is what every paper book is priced in (USDC).
	QuoteAsset string
	// OnDropCopy receives every drop copy, as the WebSocket would deliver it.
	OnDropCopy func(tm.Message)
	// OnMarket receives an EBBO update for each book on every reference tick.
	OnMarket func(tm.Message)
	// Latency between a request and its drop copy.
	Latency time.Duration
	// MakerFeeBps and TakerFeeBps are charged on each fill's notional, in the quote asset: maker
	// for a resting order, taker for a take.
	MakerFeeBps decimal.Decimal
	TakerFeeBps decimal.Decimal
	// StuckBidBps, when positive, parks someone else's bid on every book StuckBidBps over the
	// reference mid at the book's first tick, worth StuckUSD; StuckAskBps an ask that far under it.
	// Neither moves: they are the stuck orders a DeFi arb trades against. Each shows as the best
	// price on its side while a dollar or more is left, and takes on that side fill from it first.
	// 0 leaves the books as the reference has them.
	StuckBidBps float64
	StuckAskBps float64
	StuckUSD    decimal.Decimal

	mu       sync.Mutex
	stuck    map[string]*stuckOrder // by symbol and side, "BTC-USDC:BUY"
	balances map[string]decimal.Decimal
	orders   map[string]*order
	nextID   int
	last     map[string]reference.Tick // by symbol: the book a take fills against
	outbox   chan delivery             // drop copies, delivered in the order they happened
	fills    []tm.TradeFill            // newest last, for Trades
	nextFill int
}

// fillsKept is how many fills Trades can list.
const fillsKept = 1000

// chargeLocked takes a fill's fee out of the quote balance and lists the fill with it.
func (x *Exchange) chargeLocked(o *order, qty decimal.Decimal, taker bool) {
	bps, liq := x.MakerFeeBps, "MAKER"
	if taker {
		bps, liq = x.TakerFeeBps, "TAKER"
	}
	fee := qty.Mul(o.price).Mul(bps).Div(decimal.NewFromInt(10_000))
	x.balances[o.quote] = x.balances[o.quote].Sub(fee)
	x.nextFill++
	x.fills = append(x.fills, tm.TradeFill{
		OrderID: tm.Str(o.id), MatchID: tm.Str(strconv.Itoa(x.nextFill)), Side: o.side, Price: o.price.String(), Qty: qty.String(),
		FeeBps: bps.String(), Liquidity: liq, Timestamp: strconv.FormatInt(time.Now().UnixNano(), 10),
	})
	if len(x.fills) > fillsKept {
		x.fills = x.fills[len(x.fills)-fillsKept:]
	}
}

// ClientFees reports the paper account's rates, as GET /clients/fees does live. Paper charges
// every resting fill the maker rate, so setters are charged it too.
func (x *Exchange) ClientFees(context.Context) (*tm.ClientFees, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return &tm.ClientFees{ClientID: "paper", MakerFeeBps: x.MakerFeeBps.String(), TakerFeeBps: x.TakerFeeBps.String()}, nil
}

// Trades lists the paper fills, newest first, with their fees: GET /orders/trade.
func (x *Exchange) Trades(_ context.Context, max int) ([]tm.TradeFill, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	n := min(len(x.fills), max*100)
	out := make([]tm.TradeFill, 0, n)
	for i := len(x.fills) - 1; i >= len(x.fills)-n; i-- {
		out = append(out, x.fills[i])
	}
	return out, nil
}

type delivery struct {
	msg tm.Message
	at  time.Time
}

// New makes a paper exchange with these starting balances, by asset symbol. Every other asset is
// listed against quoteAsset: {USDC, BTC, ETH} lists BTC-USDC and ETH-USDC.
func New(quoteAsset string, balances map[string]decimal.Decimal) *Exchange {
	b := map[string]decimal.Decimal{}
	for k, v := range balances {
		b[k] = v
	}
	return &Exchange{QuoteAsset: quoteAsset, balances: b, orders: map[string]*order{}, last: map[string]reference.Tick{}, stuck: map[string]*stuckOrder{}, Latency: 20 * time.Millisecond}
}

// stuckOrder is a simulated stuck order on one side of one book (see StuckBidBps).
type stuckOrder struct {
	price, qty decimal.Decimal
}

// live is a dollar or more of it left: less is dust nothing would trade against.
func (s *stuckOrder) live() bool {
	return s != nil && s.qty.Mul(s.price).GreaterThanOrEqual(decimal.NewFromInt(1))
}

// bookLocked is the book a take fills against and the EBBO shows: the reference's, with the stuck
// orders on top while they're live. Each is placed at the book's first tick.
func (x *Exchange) bookLocked(symbol string, t reference.Tick) reference.Tick {
	if !x.StuckUSD.IsPositive() || !t.Mid.IsPositive() {
		return t
	}
	if bid := x.stuckLocked(symbol, "BUY", t.Mid); bid.live() && bid.price.GreaterThan(t.Bid) {
		t.Bid, t.BidSize = bid.price, bid.qty
	}
	if ask := x.stuckLocked(symbol, "SELL", t.Mid); ask.live() && (ask.price.LessThan(t.Ask) || !t.Ask.IsPositive()) {
		t.Ask, t.AskSize = ask.price, ask.qty
	}
	return t
}

// stuckLocked is the stuck order on one side of a book, placed now if it hasn't been: nil when
// that side has none.
func (x *Exchange) stuckLocked(symbol, side string, mid decimal.Decimal) *stuckOrder {
	key := symbol + ":" + side
	if s, ok := x.stuck[key]; ok {
		return s
	}
	bps := x.StuckBidBps
	if side == "SELL" {
		bps = -x.StuckAskBps
	}
	if bps == 0 || (side == "BUY") != (bps > 0) {
		return nil
	}
	px := mid.Mul(decimal.NewFromFloat(1 + bps/10_000))
	if side == "BUY" {
		px, _ = quoter.FormatBid(px, decimal.NewFromInt(1))
	} else {
		px, _ = quoter.FormatAsk(px, decimal.NewFromInt(1))
	}
	s := &stuckOrder{price: px, qty: x.StuckUSD.Div(px).Round(8)}
	x.stuck[key] = s
	return s
}

// Holdings is every balance, for carrying the paper account across a restart.
func (x *Exchange) Holdings() map[string]decimal.Decimal {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make(map[string]decimal.Decimal, len(x.balances))
	for k, v := range x.balances {
		out[k] = v
	}
	return out
}

// InstrumentID is the made-up instrument id for a paper book.
func InstrumentID(symbol string) string { return "paper:" + symbol }

// Listings is every book the paper exchange offers.
func (x *Exchange) Listings() []quoter.Listing {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []quoter.Listing
	for asset := range x.balances {
		if asset == x.QuoteAsset {
			continue
		}
		sym := asset + "-" + x.QuoteAsset
		out = append(out, quoter.Listing{
			Symbol: sym, InstrumentID: InstrumentID(sym), BaseAssetID: asset, QuoteAssetID: x.QuoteAsset,
			BaseSymbol: asset, QuoteSymbol: x.QuoteAsset, Reference: asset + "-USD", Underlying: asset,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Symbol < out[j].Symbol })
	return out
}

// Transport is the order entry for one book.
func (x *Exchange) Transport(m quoter.Market) quoter.Transport { return &book{x: x, m: m} }

var errInsufficient = &tm.APIError{Status: 422, Message: "paper exchange: Insufficient balance"}

func (x *Exchange) freeLocked(asset string) decimal.Decimal {
	free := x.balances[asset]
	for _, o := range x.orders {
		if a, h := o.hold(); a == asset {
			free = free.Sub(h)
		}
	}
	return free
}

type book struct {
	x *Exchange
	m quoter.Market
}

func (b *book) Name() string { return "paper" }
func (b *book) Ready() bool  { return true }

func (b *book) Create(_ context.Context, o *quoter.Order) (string, error) {
	x := b.x
	x.mu.Lock()
	defer x.mu.Unlock()
	n := &order{externalID: o.ExternalID, symbol: b.m.Symbol, base: b.m.BaseAssetID, quote: b.m.QuoteAssetID, side: string(o.Side), price: o.Price, qty: o.Qty}
	if asset, h := n.hold(); h.GreaterThan(x.freeLocked(asset)) {
		return "", errInsufficient
	}
	x.nextID++
	n.id = strconv.Itoa(x.nextID)
	if o.Take {
		x.takeLocked(n)
		return n.id, nil
	}
	x.orders[n.externalID] = n
	x.emitLocked(n, "NEW", "ACTIVE", "", nil)
	return n.id, nil
}

// Modify re-sizes the order's hold in place: only the difference has to be free. That is the
// property that lets a fully deployed ladder move without being rejected.
func (b *book) Modify(_ context.Context, externalID, _, _ string, price, qty decimal.Decimal) error {
	x := b.x
	x.mu.Lock()
	defer x.mu.Unlock()
	o := x.orders[externalID]
	if o == nil {
		return &tm.APIError{Status: 404, Message: "paper exchange: order not found"}
	}
	next := *o
	next.price, next.qty = price, qty
	if !next.leaves().IsPositive() {
		return &tm.APIError{Status: 400, Message: "paper exchange: new quantity is not above the filled quantity"}
	}
	asset, newHold := next.hold()
	_, oldHold := o.hold()
	if newHold.Sub(oldHold).GreaterThan(x.freeLocked(asset)) {
		x.emitLocked(o, "REJECTED", "ACTIVE", "Insufficient balance", nil)
		return nil
	}
	o.price, o.qty = price, qty
	x.emitLocked(o, "MODIFIED", "ACTIVE", "", nil)
	return nil
}

func (b *book) Cancel(_ context.Context, externalID, _, _ string) error {
	x := b.x
	x.mu.Lock()
	defer x.mu.Unlock()
	o := x.orders[externalID]
	if o == nil {
		return &tm.APIError{Status: 404, Message: "paper exchange: order not found"}
	}
	delete(x.orders, externalID)
	x.emitLocked(o, "CANCELED", "CANCELED", "", nil)
	return nil
}

// takeLocked fills an IOC against the reference's best price on the other side, up to the size
// shown there, and cancels the rest. It never rests.
func (x *Exchange) takeLocked(n *order) {
	t, ok := x.last[n.symbol]
	t = x.bookLocked(n.symbol, t)
	px, size := t.Ask, t.AskSize
	if n.side == "SELL" {
		px, size = t.Bid, t.BidSize
	}
	crosses := ok && px.IsPositive() && ((n.side == "BUY" && px.LessThanOrEqual(n.price)) || (n.side == "SELL" && px.GreaterThanOrEqual(n.price)))
	if crosses {
		qty := decimal.Min(n.qty, size)
		// Traded against a stuck order: that much of it is gone.
		if s := x.stuck[n.symbol+":"+map[string]string{"SELL": "BUY", "BUY": "SELL"}[n.side]]; s.live() && px.Equal(s.price) {
			s.qty = s.qty.Sub(qty)
		}
		if qty.IsPositive() {
			// Filled at the order's price, which a take sets to the best price it saw.
			notional := qty.Mul(n.price)
			if n.side == "BUY" {
				x.balances[n.base], x.balances[n.quote] = x.balances[n.base].Add(qty), x.balances[n.quote].Sub(notional)
			} else {
				x.balances[n.base], x.balances[n.quote] = x.balances[n.base].Sub(qty), x.balances[n.quote].Add(notional)
			}
			n.executed = qty
			x.chargeLocked(n, qty, true)
			status := "PARTIAL"
			if qty.Equal(n.qty) {
				status = "FILLED"
			}
			x.emitLocked(n, "TRADE", status, "", &qty)
			if status == "FILLED" {
				return
			}
		}
	}
	x.emitLocked(n, "CANCELED", "CANCELED", "IOC: nothing left to fill against", nil)
}

// OnTick publishes symbol's EBBO from the reference and fills every resting order the reference
// market has traded through.
func (x *Exchange) OnTick(symbol string, t reference.Tick) {
	// The EBBO and DEPTH go out after the lock is released, in tick order.
	var ebbo, depth *tm.Message
	defer func() {
		if ebbo != nil {
			x.OnMarket(*ebbo)
		}
		if depth != nil {
			x.OnMarket(*depth)
		}
	}()
	x.mu.Lock()
	defer x.mu.Unlock()
	x.last[symbol] = t
	if b := x.bookLocked(symbol, t); x.OnMarket != nil && b.Bid.IsPositive() && b.Ask.IsPositive() {
		t := b // the EBBO and DEPTH show the stuck orders too
		var e tm.EBBO
		e.Symbol = symbol
		e.Info.BestBid = &struct {
			Price string `json:"price"`
			Qty   string `json:"qty"`
		}{t.Bid.String(), t.BidSize.String()}
		e.Info.BestAsk = &struct {
			Price string `json:"price"`
			Qty   string `json:"qty"`
		}{t.Ask.String(), t.AskSize.String()}
		raw, _ := json.Marshal(e)
		ebbo = &tm.Message{Channel: "EBBO", Data: raw}
		raw, _ = json.Marshal(tm.Depth{
			Symbol: symbol,
			Bids:   []tm.Level{{Price: t.Bid.String(), Qty: t.BidSize.String()}},
			Asks:   []tm.Level{{Price: t.Ask.String(), Qty: t.AskSize.String()}},
		})
		depth = &tm.Message{Channel: "DEPTH", Update: "SNAPSHOT", Data: raw}
	}
	for id, o := range x.orders {
		if o.symbol != symbol {
			continue
		}
		crossed := (o.side == "BUY" && t.Ask.LessThanOrEqual(o.price)) || (o.side == "SELL" && t.Bid.GreaterThanOrEqual(o.price))
		if !crossed {
			continue
		}
		qty := o.leaves()
		notional := qty.Mul(o.price)
		if o.side == "BUY" {
			x.balances[o.base], x.balances[o.quote] = x.balances[o.base].Add(qty), x.balances[o.quote].Sub(notional)
		} else {
			x.balances[o.base], x.balances[o.quote] = x.balances[o.base].Sub(qty), x.balances[o.quote].Add(notional)
		}
		o.executed = o.qty
		x.chargeLocked(o, qty, false)
		delete(x.orders, id)
		x.emitLocked(o, "TRADE", "FILLED", "", &qty)
	}
}

func (x *Exchange) emitLocked(o *order, event, status, text string, tradeQty *decimal.Decimal) {
	dc := tm.DropCopy{
		OrderID: tm.Str(o.id), ExternalID: o.externalID, InstrumentID: tm.Str(InstrumentID(o.symbol)), Symbol: o.symbol, Side: o.side,
		Status: status, Price: o.price.String(), Quantity: o.qty.String(), LeavesQty: o.leaves().String(),
		ExecutedQty: o.executed.String(), EventType: event, Text: text,
		Timestamp: strconv.FormatInt(time.Now().UnixNano(), 10),
	}
	if event == "CANCELED" {
		dc.LeavesQty = "0"
	}
	if tradeQty != nil {
		dc.TradeQty, dc.TradePrice = tradeQty.String(), o.price.String()
	}
	raw, _ := json.Marshal(dc)
	msg := tm.Message{Channel: "DROPCOPY", Update: "UPDATE", Data: raw}
	if x.OnDropCopy == nil {
		return
	}
	// Delivered later, on another goroutine, the way the WebSocket would, and in order: an IOC's
	// fill has to arrive before its cancel, as it does on the real exchange.
	if x.outbox == nil {
		x.outbox = make(chan delivery, 4096)
		go func(out <-chan delivery, deliver func(tm.Message)) {
			for d := range out {
				time.Sleep(time.Until(d.at))
				deliver(d.msg)
			}
		}(x.outbox, x.OnDropCopy)
	}
	x.outbox <- delivery{msg: msg, at: time.Now().Add(x.Latency)}
}

func (x *Exchange) Balances(context.Context) (*tm.Balances, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	held := map[string]decimal.Decimal{}
	for _, o := range x.orders {
		a, h := o.hold()
		held[a] = held[a].Add(h)
	}
	b := &tm.Balances{}
	for asset, total := range x.balances {
		b.Balances = append(b.Balances, struct {
			AssetID      tm.Str `json:"asset_id"`
			Balance      string `json:"balance"`
			Unsettled    string `json:"unsettled"`
			OrderHold    string `json:"order_hold"`
			TransferHold string `json:"transfer_hold"`
		}{AssetID: tm.Str(asset), Balance: total.String(), OrderHold: held[asset].String()})
	}
	return b, nil
}

func (x *Exchange) ActiveOrders(context.Context) ([]tm.RestOrder, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []tm.RestOrder
	for _, o := range x.orders {
		var r tm.RestOrder
		r.ID, r.ExternalID, r.Status = tm.Str(o.id), o.externalID, "ACTIVE"
		r.OrderInfo.InstrumentID, r.OrderInfo.Side = tm.Str(InstrumentID(o.symbol)), o.side
		r.OrderInfo.Price, r.OrderInfo.Qty = o.price.String(), o.qty.String()
		r.LeavesQty, r.ExecutedQty = o.leaves().String(), o.executed.String()
		out = append(out, r)
	}
	return out, nil
}

// CancelOrderByID cancels by the exchange's order id.
func (x *Exchange) CancelOrderByID(_ context.Context, orderID string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	for ext, o := range x.orders {
		if o.id == orderID {
			delete(x.orders, ext)
			x.emitLocked(o, "CANCELED", "CANCELED", "", nil)
			return nil
		}
	}
	return &tm.APIError{Status: 404, Message: "paper exchange: order not found"}
}

// ParseBalances reads "USDC=10000,BTC=0.05" into balances by asset.
func ParseBalances(s string) (map[string]decimal.Decimal, error) {
	out := map[string]decimal.Decimal{}
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		d, err := decimal.NewFromString(strings.TrimSpace(v))
		if !ok || err != nil || d.IsNegative() {
			return nil, fmt.Errorf("%q: want ASSET=amount", part)
		}
		out[strings.ToUpper(strings.TrimSpace(k))] = d
	}
	return out, nil
}

var _ quoter.Venue = (*Exchange)(nil)
