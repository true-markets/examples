package quoter

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// Fees, in bps of notional; negative is a rebate. Three rates apply on CeFi:
//
//   - taker: an order that crosses the spread (every take);
//   - maker: a resting order that fills;
//   - setter: a resting order that filled while it was the order that set the best bid or ask
//     (entered strictly better than every other order on its side). Charged the maker rate unless
//     the exchange returns a setter rate of its own.
//
// The account's rates are read from the exchange (GET /clients/fees) every few minutes. A book
// prices with them unless its Override exchange fees parameter is on, when it uses its own
// Maker, Taker and Setter fee parameters instead. Until the exchange's rates are first read, a
// book uses its parameters too.
//
// How they price: every quote level sits Spread plus the maker fee from the mid, so Spread is the
// edge after the fee. The first level may sit up to the setter rebate tighter when that price
// sets the best bid or ask (see setterPrice). A take's edge is counted after the taker fee.

// feeRatesEvery is how often the account's rates are read; feeRatesRetry is how soon after a
// failed read.
const (
	feeRatesEvery = 5 * time.Minute
	feeRatesRetry = 30 * time.Second
)

// FeeRates is one set of rates, in bps.
type FeeRates struct {
	MakerBps  float64 `json:"makerBps"`
	TakerBps  float64 `json:"takerBps"`
	SetterBps float64 `json:"setterBps"`
}

// ExchangeFees is the account's rates as last read from the exchange.
type ExchangeFees struct {
	FeeRates
	// SetterFromMaker: the exchange returned no setter rate, so setters are charged the maker rate.
	SetterFromMaker bool      `json:"setterFromMaker,omitempty"`
	ReadAt          time.Time `json:"readAt"`
}

// FeeStatus is the rates a book prices with and where they come from, for the management screen.
type FeeStatus struct {
	FeeRates
	// Source is "exchange" (the account's rates), "override" (the book's parameters, by choice)
	// or "parameters" (the book's parameters, as the exchange's rates haven't been read).
	Source   string        `json:"source"`
	Exchange *ExchangeFees `json:"exchange"`
}

// FeeRateSource is a venue that reports the account's fee rates.
type FeeRateSource interface {
	ClientFees(ctx context.Context) (*tm.ClientFees, error)
}

// parseClientFees turns the exchange's response into rates. ok is false if a rate isn't a number.
func parseClientFees(c *tm.ClientFees) (ExchangeFees, bool) {
	num := func(s string) (float64, bool) {
		if s == "" {
			return 0, true // "a tier with no configured fee resolves to 0"
		}
		d, err := decimal.NewFromString(s)
		return d.InexactFloat64(), err == nil
	}
	maker, ok1 := num(c.MakerFeeBps)
	taker, ok2 := num(c.TakerFeeBps)
	x := ExchangeFees{FeeRates: FeeRates{MakerBps: maker, TakerBps: taker, SetterBps: maker}, SetterFromMaker: c.SetterFeeBps == "", ReadAt: time.Now()}
	ok3 := true
	if c.SetterFeeBps != "" {
		x.SetterBps, ok3 = num(c.SetterFeeBps)
	}
	return x, ok1 && ok2 && ok3
}

// feeStatus works out the rates a book prices with.
func feeStatus(p Params, x *ExchangeFees) FeeStatus {
	own := FeeRates{MakerBps: p.MakerFeeBps, TakerBps: p.TakerFeeBps, SetterBps: p.SetterFeeBps}
	switch {
	case p.OverrideFees:
		return FeeStatus{FeeRates: own, Source: "override", Exchange: x}
	case x == nil:
		return FeeStatus{FeeRates: own, Source: "parameters"}
	default:
		return FeeStatus{FeeRates: x.FeeRates, Source: "exchange", Exchange: x}
	}
}

// SetExchangeFees gives the book the account's rates, as just read.
func (e *Engine) SetExchangeFees(x ExchangeFees) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exchangeFees = &x
}

// feesLocked is the rates this book prices with now.
func (e *Engine) feesLocked(p Params) FeeStatus { return feeStatus(p, e.exchangeFees) }

// maybeReadFeeRates reads the account's fee rates and hands them to every book.
func (d *Desk) maybeReadFeeRates(ctx context.Context) {
	src, ok := d.cfg.Venue.(FeeRateSource)
	if !ok || time.Now().Before(d.feeRatesDue) {
		return
	}
	d.feeRatesDue = time.Now().Add(feeRatesRetry)
	c, err := src.ClientFees(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("reading the account's fee rates failed; books price with their fee parameters until it works", "err", err)
			d.mu.Lock()
			d.feesErr = err.Error()
			d.mu.Unlock()
		}
		return
	}
	x, ok := parseClientFees(c)
	if !ok {
		d.log.Warn("the exchange's fee rates aren't numbers", "maker", c.MakerFeeBps, "taker", c.TakerFeeBps, "setter", c.SetterFeeBps)
		d.mu.Lock()
		d.feesErr = fmt.Sprintf("rates that aren't numbers: maker %q, taker %q, setter %q", c.MakerFeeBps, c.TakerFeeBps, c.SetterFeeBps)
		d.mu.Unlock()
		return
	}
	d.feeRatesDue = time.Now().Add(feeRatesEvery)
	d.mu.Lock()
	changed := d.exchangeFees == nil || d.exchangeFees.FeeRates != x.FeeRates
	d.exchangeFees = &x
	d.feesErr = ""
	d.mu.Unlock()
	if changed {
		d.log.Info("fee rates read", "makerBps", x.MakerBps, "takerBps", x.TakerBps, "setterBps", x.SetterBps, "setterFromMaker", x.SetterFromMaker)
	}
	for _, e := range d.allEngines() {
		e.SetExchangeFees(x)
	}
}
