package quoter

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/shopspring/decimal"
)

// Params are the strategy's knobs. Every one can be changed while the quoter runs, from the
// management API (and the console's Quoter screen); a change takes effect on the next cycle.
// Start-up values come from the environment (see config.go).
//
// The `param` tags describe each knob for the management API's schema, so a new field shows up
// in the console's form without touching the console. A `group` tag starts a section of knobs
// that work together; the fields after it belong to it until the next one.
type Params struct {
	SizeUnit           string          `json:"sizeUnit" group:"Ladder" param:"Sizes in||Whether quote size, max position change and max base to use are in the base asset (0.01 BTC) or the quote currency (500 USDC, converted at the reference price every cycle, so a size in dollars stays the same as the price moves)|base,quote|"`
	SpreadBps          float64         `json:"spreadBps" param:"Spread|bps|Distance from the mid to the first bid and the first ask, each side|0.1|10000"`
	Levels             int             `json:"levels" param:"Levels||Orders per side|1|10"`
	LevelSpreadMult    float64         `json:"levelSpreadMult" param:"Level spread multiplier|x|Each level further out is this many times the spread of the one inside it|1|10"`
	QuoteSize          decimal.Decimal `json:"quoteSize" param:"Quote size|size|Size of the first level|0|"`
	LevelSizeMult      float64         `json:"levelSizeMult" param:"Level size multiplier|x|Each level further out is this many times the size of the one inside it|0.1|10"`
	ModifyThresholdBps float64         `json:"modifyThresholdBps" param:"Modify threshold|bps|Leave an order alone until its target price moves at least this far. Lower is tighter tracking, higher is fewer modifies|0|1000"`
	MaxPosition        decimal.Decimal `json:"maxPosition" group:"Inventory and funds" param:"Max position change|size|How much this book may hold over its Quoting inventory before the bids stop: the most a falling market can leave you with on top of it. The asks aren't limited by it. With no Quoting inventory set, it's how far the book may move your holdings either way from where they were when it started counting (bought minus sold), and a side stops at the limit. 0 is no limit|0|"`
	MinInventory       decimal.Decimal `json:"minInventory" param:"Always keep|size|Base asset you want to hold whatever happens: the quoter never offers or sells it, and tops up on top of it. For a long-term holding. Set in dollars, it's fewer units as the price rises. Books on the same asset share its balance, so the most any of them keeps holds for all. 0 keeps none|0|"`
	SkewBps            float64         `json:"skewBps" param:"Inventory skew|bps|How far to shift the mid toward the inventory this book should have: up with nothing left of the Quoting inventory, down with the Max position change over it, scaled in between. With no Quoting inventory, toward where it started|0|1000"`
	MaxQuoteAlloc      decimal.Decimal `json:"maxQuoteAlloc" param:"Max quote to use|quote|Most of the quote currency the bids may hold at once. 0 means all of the free balance|0|"`
	MaxBaseAlloc       decimal.Decimal `json:"maxBaseAlloc" param:"Max base to use|size|Most of the base asset the asks may hold at once. 0 means all of the free balance|0|"`
	RefStaleMs         int             `json:"refStaleMs" group:"Safety and pacing" param:"Reference stale after|ms|Pull every quote if the reference price is older than this|500|60000"`
	MaxRefGapBps       float64         `json:"maxRefGapBps" param:"Reference guard|bps|Stop quoting while other people's orders on this book sit this far past the reference: a bid this far above it, or an ask this far below. That is more likely a corporate action or multiplier the reference hasn't caught, or a bad reference, than an opportunity. 0 turns it off|0|5000"`
	BandRejectLimit    int             `json:"bandRejectLimit" param:"Band reject limit||Stop the book and pull its quotes after this many orders rejected for the exchange's price band within a minute. The band sits around the exchange's own reference price, so repeated band rejects mean it and your reference disagree. Start the book again once they agree. 0 turns it off|0|1000"`
	MinRequoteMs       int             `json:"minRequoteMs" param:"Min requote interval|ms|Smallest gap between two rounds of order changes|0|10000"`

	// Fees: the account's rates, read from the exchange (GET /clients/fees), unless overridden
	// here. See fees.go.
	OverrideFees bool    `json:"overrideFees" group:"Fees" param:"Override exchange fees||Price with the maker, taker and setter fees below instead of the account's rates read from the exchange. Off, the exchange's rates are used, and these only until they're first read||"`
	MakerFeeBps  float64 `json:"makerFeeBps" param:"Maker fee|bps|Charged when a resting order fills. Negative is a rebate. Every level's spread is counted after it: a 1 bps fee widens each quote 1 bps, so Spread stays your edge|-1000|1000"`
	TakerFeeBps  float64 `json:"takerFeeBps" param:"Taker fee|bps|Charged when an order crosses the spread: every take, profit take and takeout pays it. A take's edge is counted after it, so a 5 bps fee means a takeout needs the book 5 bps further past fair value than Take edge|-1000|1000"`
	SetterFeeBps float64 `json:"setterFeeBps" param:"Setter fee|bps|Charged when a resting order that set a new best bid or ask fills. Negative is a rebate: the first level may then quote up to the rebate tighter whenever that sets the best price, as the rebate makes up the edge|-1000|1000"`

	// Taking: crossing the spread with an IOC instead of waiting to be filled. See taker.go.
	ProfitTaker         bool            `json:"profitTaker" group:"Taking" param:"Profit taker||Cross the spread to close inventory when the exchange's book pays enough over the skewed mid, and only above what the position cost. The edge it needs falls toward the flatten floor as the position nears the max position change, so a full book gets out more readily||"`
	Takeout             bool            `json:"takeout" param:"Takeout||Cross the spread to build inventory when the exchange's book sits at least the take edge past fair value. Opportunistic: it bets the dislocation closes. Off unless you turn it on||"`
	TakeEdgeBps         float64         `json:"takeEdgeBps" param:"Take edge|bps|Net edge over the skewed mid that a take needs, after the taker fee: the book has to sit Take edge plus the taker fee past fair value. Takeout needs more as the position grows|0|10000"`
	TakeFlattenFloorBps float64         `json:"takeFlattenFloorBps" param:"Flatten floor|bps|The least net edge a profit take accepts, reached at the max position change|0|10000"`
	TakeMaxSize         decimal.Decimal `json:"takeMaxSize" param:"Max take size|size|Largest single take|0|"`
	TakeCoolDownMs      int             `json:"takeCoolDownMs" param:"Take cool-down|ms|Least time between two takes on this book, so one move isn't chased over and over|0|600000"`

	// Top-up: refilling the base asset, from DeFi or the CeFi asks, when CeFi runs low on it. See topup.go.
	TopUp              bool            `json:"topUp" group:"Top-up" param:"Top-up||When this book is low on its base asset or out of it, buy more on DeFi through the gateway and allocate it to CeFi, so the asks keep quoting. The asks are priced to pay for it: see Refill profit. What the position cost or sold at doesn't matter. Needs Quoting inventory||"`
	TopUpBook          bool            `json:"topUpBook" param:"Also top up on CeFi||Price each top-up from other people's asks on the CeFi book too, taker fee included, and buy wherever it's cheaper. If DeFi can't sell (no quote left, too dear, not listed), buy what CeFi has within the max ask premium||"`
	TopUpInventory     decimal.Decimal `json:"topUpInventory" param:"Quoting inventory|size|How much of the base asset this book should have to quote with, over what it always keeps. The skew leans toward it, the bids stop at the Max position change over it, and top-ups refill it: the trigger and target below are shares of it. Keep it to what a normal run of fills needs, as it rises and falls with the price. 0 measures the book from where it started instead, and tops up nothing|0|"`
	TopUpTriggerPct    float64         `json:"topUpTriggerPct" param:"Top-up trigger|%|Top up once this much of the quoting inventory is gone. 80 starts with a fifth left. The asks also shrink from here, to make what's left last|0|100"`
	TopUpTargetPct     float64         `json:"topUpTargetPct" param:"Top-up target|%|Buy until only this much of the quoting inventory is gone. 30 refills to 70%. Keep it under the trigger|0|99"`
	TopUpMinProfitBps  float64         `json:"topUpMinProfitBps" param:"Refill profit|bps|With inventory at or under the top-up target, asks sit at least this far over what it costs to replace what they sell, after the buying and maker fees|0|10000"`
	TopUpMaxPremiumBps float64         `json:"topUpMaxPremiumBps" param:"Max ask premium|bps|Don't top up when the ask that pays for it would sit further than this over the reference price: it costs too much. Replacement cost never pushes an ask past this either|0|10000"`
	TopUpCheckSecs     int             `json:"topUpCheckSecs" param:"Top-up check every|s|Least time between two DeFi quotes for this book's top-up. DeFi quotes share one rate limit with every user of the gateway, so keep this long. At least 5 while top-ups are on|0|86400"`
	TopUpMaxSize       decimal.Decimal `json:"topUpMaxSize" param:"Max top-up size|size|Largest single top-up. 0 means only the target limits it|0|"`
	TopUpMaxLoss       decimal.Decimal `json:"topUpMaxLoss" param:"Max top-up loss a day|quote|Keeps top-ups from chasing a price that runs away: they buy back for more than the asks sold for, and book the difference. A top-up buys only as much as leaves this book's realized PnL over the last 24 hours, after fees, no worse than this loss; past it, top-ups wait and the bids refill it. 0 is no limit|0|"`

	// DeFi arb: trading a CeFi bid over the DeFi price, or an ask under it, against DeFi. See
	// arb.go. It shares the DeFi quote budget with the top-up, but has its own edge and interval.
	Arb           bool            `json:"arb" group:"DeFi arb" param:"DeFi arb||When someone's CeFi bid sits far enough over what the asset trades at on DeFi, sell into it and buy the same amount back on DeFi; when someone's CeFi ask sits far enough under it, buy it and sell the same amount on DeFi. What the DeFi leg brings (the asset, or USDC) is allocated to CeFi. The position ends where it started, so the max position change doesn't hold it back. Uses the DeFi check interval and the quote budget every book shares||"`
	ArbMaxUsd     decimal.Decimal `json:"arbMaxUsd" param:"Max arb size|quote|Most one arb trades, in the quote currency (USD). 0 sends none|0|"`
	ArbMinEdgeBps float64         `json:"arbMinEdgeBps" param:"Arb edge|bps|Least edge an arb keeps after both fees. The free pre-check needs the CeFi bid this far over the reference (or the ask this far under) plus the CeFi taker fee and the DeFi fee (as the last DeFi quote charged); the DeFi quote must then clear it against the real price|0|10000"`
	ArbCheckSecs  int             `json:"arbCheckSecs" param:"Arb check every|s|Least time between two DeFi quotes for this book's arb, apart from the top-up's. DeFi quotes share one rate limit with every user of the gateway, so keep this long. At least 5 while the arb is on|0|86400"`
	ArbLingerSecs int             `json:"arbLingerSecs" param:"Arb linger|s|How long the CeFi bid or ask must stay at one price past the threshold before a DeFi quote is asked for. One that sits there is usually someone's stuck order; one that flickers would be gone before the DeFi quote came back. 0 asks at once|0|3600"`
}

// Size units. Quote size, max position change and max base to use are in one or the other.
const (
	SizeInBase  = "base"
	SizeInQuote = "quote"
)

// InBase returns the parameters with every size in the base asset, converting from the quote
// currency at this reference price if the book is set to quote sizes. Everything that sizes
// orders works on the result, so the rest of the quoter only ever sees base units.
func (p Params) InBase(price decimal.Decimal) Params {
	if p.SizeUnit != SizeInQuote {
		return p
	}
	if !price.IsPositive() {
		// No price, no conversion: size nothing rather than misread dollars as coins.
		p.QuoteSize, p.MaxPosition, p.MaxBaseAlloc, p.TakeMaxSize, p.TopUpMaxSize, p.TopUpInventory, p.MinInventory = decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero
		return p
	}
	p.QuoteSize = p.QuoteSize.Div(price)
	p.MaxPosition = p.MaxPosition.Div(price)
	p.MaxBaseAlloc = p.MaxBaseAlloc.Div(price)
	p.TakeMaxSize = p.TakeMaxSize.Div(price)
	p.TopUpMaxSize = p.TopUpMaxSize.Div(price)
	p.TopUpInventory = p.TopUpInventory.Div(price)
	p.MinInventory = p.MinInventory.Div(price)
	p.SizeUnit = SizeInBase
	return p
}

// ParamSpec describes one parameter for a UI.
type ParamSpec struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Type  string `json:"type"` // number, integer, decimal (decimals travel as strings) or choice
	// Unit is a fixed unit (bps, ms, x), "quote" for the quote currency, or "size" for a size
	// in whichever unit sizeUnit chooses.
	Unit    string   `json:"unit,omitempty"`
	Group   string   `json:"group,omitempty"`   // the section it's shown in, from the last `group` tag
	Options []string `json:"options,omitempty"` // choice only
	Help    string   `json:"help"`
	Min     *float64 `json:"min,omitempty"`
	Max     *float64 `json:"max,omitempty"`
}

// Schema lists every parameter, in declaration order.
func Schema() []ParamSpec { return schemaOf(reflect.TypeFor[Params]()) }

// schemaOf reads the `param` tags of a settings struct.
func schemaOf(t reflect.Type) []ParamSpec {
	var out []ParamSpec
	group := ""
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if g := f.Tag.Get("group"); g != "" {
			group = g
		}
		parts := strings.Split(f.Tag.Get("param"), "|")
		spec := ParamSpec{Key: strings.Split(f.Tag.Get("json"), ",")[0], Label: parts[0], Unit: parts[1], Group: group, Help: parts[2]}
		switch f.Type.Kind() {
		case reflect.Int:
			spec.Type = "integer"
		case reflect.Float64:
			spec.Type = "number"
		case reflect.Bool:
			spec.Type = "boolean"
			out = append(out, spec)
			continue
		case reflect.String:
			spec.Type = "choice"
			spec.Options = strings.Split(parts[3], ",")
			out = append(out, spec)
			continue
		default:
			spec.Type = "decimal"
		}
		spec.Min = parseBound(parts[3])
		spec.Max = parseBound(parts[4])
		out = append(out, spec)
	}
	return out
}

func parseBound(s string) *float64 {
	var v float64
	if _, err := fmt.Sscan(s, &v); err != nil {
		return nil
	}
	return &v
}

// Validate checks every value against its schema bounds and the few rules that span fields.
func (p Params) Validate() error {
	if err := validateFields(reflect.ValueOf(p), Schema()); err != nil {
		return err
	}
	if !p.QuoteSize.IsPositive() {
		return fmt.Errorf("quoteSize must be more than 0")
	}
	if p.TopUp && p.TopUpCheckSecs < minTopUpCheckSecs {
		return fmt.Errorf("topUpCheckSecs must be at least %d while top-ups are on: DeFi quotes share one rate limit with every user of the gateway", minTopUpCheckSecs)
	}
	if p.Arb && p.ArbCheckSecs < minTopUpCheckSecs {
		return fmt.Errorf("arbCheckSecs must be at least %d while the arb is on: DeFi quotes share one rate limit with every user of the gateway", minTopUpCheckSecs)
	}
	if p.TopUp && p.TopUpTargetPct >= p.TopUpTriggerPct {
		return fmt.Errorf("topUpTargetPct (%v%%) must be under topUpTriggerPct (%v%%): a top-up refills from the trigger to the target", p.TopUpTargetPct, p.TopUpTriggerPct)
	}
	return nil
}

// validateFields checks each field of a settings struct against its spec.
func validateFields(v reflect.Value, specs []ParamSpec) error {
	for i, spec := range specs {
		f := v.Field(i)
		var x float64
		switch spec.Type {
		case "boolean":
			continue
		case "choice":
			if !slices.Contains(spec.Options, f.String()) {
				return fmt.Errorf("%s must be one of %s", spec.Key, strings.Join(spec.Options, ", "))
			}
			continue
		case "integer":
			x = float64(f.Int())
		case "number":
			x = f.Float()
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return fmt.Errorf("%s must be a number", spec.Key)
			}
		default:
			x = f.Interface().(decimal.Decimal).InexactFloat64()
		}
		if spec.Min != nil && x < *spec.Min {
			return fmt.Errorf("%s must be at least %v", spec.Key, *spec.Min)
		}
		if spec.Max != nil && x > *spec.Max {
			return fmt.Errorf("%s must be at most %v", spec.Key, *spec.Max)
		}
	}
	return nil
}

// Merge applies a partial JSON update (only the keys present change) and validates the result.
func (p Params) Merge(patch []byte) (Params, error) {
	if err := checkKeys(patch, Schema()); err != nil {
		return p, err
	}
	next := p
	if err := json.Unmarshal(patch, &next); err != nil {
		return p, err
	}
	if err := next.Validate(); err != nil {
		return p, err
	}
	return next, nil
}

// checkKeys fails on a patch that isn't a JSON object or names a key the schema doesn't have.
func checkKeys(patch []byte, specs []ParamSpec) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(patch, &keys); err != nil {
		return fmt.Errorf("expected a JSON object: %w", err)
	}
	known := map[string]bool{}
	for _, s := range specs {
		known[s.Key] = true
	}
	for k := range keys {
		if !known[k] {
			return fmt.Errorf("unknown parameter %q", k)
		}
	}
	return nil
}

// IsUSD reports a dollar stablecoin (USDC, USDT, PYUSD, USDG, USD1, ...): every book's quote
// currency. Amounts in it are shown as USD, so nothing changes if the default stablecoin does.
func IsUSD(symbol string) bool {
	s := strings.ToUpper(symbol)
	return strings.HasPrefix(s, "USD") || strings.HasSuffix(s, "USD") || s == "DAI"
}

// QuoteUnit is how an amount in symbol is labeled: USD for any dollar stablecoin, else the symbol.
func QuoteUnit(symbol string) string {
	if IsUSD(symbol) {
		return "USD"
	}
	return symbol
}
