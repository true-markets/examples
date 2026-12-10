package quoter

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// An outcome chain is a series of up/down markets the exchange lists one after another, each
// for one period: BTC-UD5M lists BTC-UD5M-2612102055, then BTC-UD5M-2612102100, and so on. A
// chain is followed rather than added market by market: each period is picked up when it's
// listed and dropped once it has paid out. Nothing is quoted on them yet.

// ChainConfig is what's saved for each chain. Empty for now; it's an object so settings can join
// it without changing the file's shape.
type ChainConfig struct{}

// Period is one market of a chain.
type Period struct {
	Symbol       string `json:"symbol"`
	InstrumentID string `json:"instrumentId"`
	// State is the exchange's: INITIALIZED or DISABLED before the pre-open, then OPENING (the
	// opening auction), LOCKED, ACTIVE, HALTED, RESOLVED or VOID, and SETTLED once paid.
	State string `json:"state"`
	// Strike is the index level the period is judged against, nil until the market opens.
	Strike     *decimal.Decimal `json:"strike"`
	OpenTime   time.Time        `json:"openTime"`
	ExpiryTime time.Time        `json:"expiryTime"`
	// Outcome is YES, NO or VOID once decided.
	Outcome      string `json:"outcome,omitempty"`
	YesAssetID   string `json:"yesAssetId"`
	NoAssetID    string `json:"noAssetId"`
	QuoteAssetID string `json:"quoteAssetId"`
	ObservableID string `json:"observableId"`
}

// ChainStatus is one chain and its live periods, earliest first.
type ChainStatus struct {
	Name    string   `json:"name"`
	Periods []Period `json:"periods"`
}

// chainName is what the exchange names a chain: an upper-case code, -UD and the period length.
var chainName = regexp.MustCompile(`^[A-Z0-9]{1,16}-UD[0-9]{1,4}[A-Z]{0,2}$`)

// gone is the states after which a period has nothing left to follow.
var gone = map[string]bool{"SETTLED": true, "DELISTED": true, "INVALID": true}

// AddChain starts following a chain. It's refused unless the exchange lists at least one of its
// periods right now, so a typo is caught instead of followed forever.
func (d *Desk) AddChain(ctx context.Context, name string) error {
	if !chainName.MatchString(name) {
		return fmt.Errorf("%q isn't a chain name: an upper-case code, -UD and the period length, like BTC-UD5M", name)
	}
	if d.cfg.Instruments == nil {
		return fmt.Errorf("outcome chains need a live exchange; %s doesn't list them", d.cfg.Environment)
	}
	insts, err := d.cfg.Instruments(ctx)
	if err != nil {
		return fmt.Errorf("reading the instruments: %w", err)
	}
	if !d.addChain(name, insts, true) {
		return fmt.Errorf("%s has no period listed on %s (is the chain running?)", name, d.cfg.Environment)
	}
	d.save()
	return nil
}

// RestoreChain follows a chain saved by an earlier run. Unlike AddChain it doesn't need a period
// listed: a paused chain comes back as it was. Its periods arrive with the next instrument read.
func (d *Desk) RestoreChain(name string) error {
	if !chainName.MatchString(name) {
		return fmt.Errorf("%q isn't a chain name", name)
	}
	if d.cfg.Instruments == nil {
		return fmt.Errorf("outcome chains need a live exchange; %s doesn't list them", d.cfg.Environment)
	}
	d.addChain(name, nil, false)
	d.readPeriodsSoon()
	return nil
}

// addChain adds a chain with the periods in insts. With mustList it adds nothing, and says so,
// when none of insts is one of its periods.
func (d *Desk) addChain(name string, insts []tm.Instrument, mustList bool) bool {
	periods := map[string]Period{}
	for _, inst := range insts {
		if p, ok := periodOf(name, inst); ok && !gone[p.State] {
			periods[p.InstrumentID] = p
		}
	}
	if mustList && len(periods) == 0 {
		return false
	}
	d.mu.Lock()
	_, exists := d.chains[name]
	if !exists {
		d.chains[name] = periods
	}
	first := len(d.chains) == 1
	d.mu.Unlock()
	if exists {
		return true
	}
	if first && d.cfg.OnChain != nil {
		d.cfg.OnChain()
	}
	d.log.Info("following chain", "chain", name, "periods", len(periods))
	return true
}

// RemoveChain stops following a chain.
func (d *Desk) RemoveChain(name string) error {
	d.mu.Lock()
	_, ok := d.chains[name]
	delete(d.chains, name)
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s isn't followed", name)
	}
	d.log.Info("chain removed", "chain", name)
	d.save()
	return nil
}

// Chains is every followed chain and its live periods.
func (d *Desk) Chains() []ChainStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ChainStatus, 0, len(d.chains))
	for name, periods := range d.chains {
		c := ChainStatus{Name: name, Periods: make([]Period, 0, len(periods))}
		for _, p := range periods {
			c.Periods = append(c.Periods, p)
		}
		sort.Slice(c.Periods, func(i, j int) bool { return c.Periods[i].Symbol < c.Periods[j].Symbol })
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (d *Desk) chainConfigsLocked() map[string]ChainConfig {
	out := make(map[string]ChainConfig, len(d.chains))
	for name := range d.chains {
		out[name] = ChainConfig{}
	}
	return out
}

// OnInstrument takes one instrument's new state from the INSTRUMENT channel: a period is added
// when it's first seen, updated after, and dropped once it has paid out.
func (d *Desk) OnInstrument(inst tm.Instrument) {
	d.mu.Lock()
	var news []string
	for name, periods := range d.chains {
		p, ok := periodOf(name, inst)
		if !ok {
			continue
		}
		prev, had := periods[p.InstrumentID]
		switch {
		case gone[p.State]:
			if had {
				delete(periods, p.InstrumentID)
				news = append(news, fmt.Sprintf("%s %s, dropped", p.Symbol, strings.ToLower(p.State)))
			}
		case !had:
			periods[p.InstrumentID] = p
			news = append(news, p.Symbol+" listed")
		default:
			periods[p.InstrumentID] = p
			if prev.State != p.State {
				news = append(news, fmt.Sprintf("%s %s -> %s", p.Symbol, prev.State, p.State))
			}
		}
	}
	d.mu.Unlock()
	for _, n := range news {
		d.log.Info("period: " + n)
	}
}

// setPeriods replaces every chain's periods with those in a full read of the instruments, so a
// period the exchange no longer lists (or whose last update the feed missed) doesn't linger.
func (d *Desk) setPeriods(insts []tm.Instrument) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name := range d.chains {
		periods := map[string]Period{}
		for _, inst := range insts {
			if p, ok := periodOf(name, inst); ok && !gone[p.State] {
				periods[p.InstrumentID] = p
			}
		}
		d.chains[name] = periods
	}
}

// readPeriodsSoon asks the desk loop to read the instruments again on its next turn: after the
// market feed reconnects, the updates it missed are gone.
func (d *Desk) readPeriodsSoon() {
	d.mu.Lock()
	d.periodsDue = time.Time{}
	d.mu.Unlock()
}

// maybeReadPeriods reads every instrument when it's due, for the chains followed.
func (d *Desk) maybeReadPeriods(ctx context.Context) {
	d.mu.Lock()
	due := len(d.chains) > 0 && d.cfg.Instruments != nil && !time.Now().Before(d.periodsDue)
	if due {
		d.periodsDue = time.Now().Add(catalogRetry)
	}
	d.mu.Unlock()
	if !due {
		return
	}
	insts, err := d.cfg.Instruments(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("reading the instruments for the chains failed", "err", err)
		}
		return
	}
	d.setPeriods(insts)
	d.mu.Lock()
	d.periodsDue = time.Now().Add(catalogEvery)
	d.mu.Unlock()
}

// periodOf reads inst as a period of chain, if it is one.
func periodOf(chain string, inst tm.Instrument) (Period, bool) {
	if !inst.Outcome() || !strings.HasPrefix(inst.Info.Symbol, chain+"-") {
		return Period{}, false
	}
	p := Period{
		Symbol: inst.Info.Symbol, InstrumentID: string(inst.ID), State: inst.Status,
		OpenTime: nsTime(inst.Predicate.OpenTime), ExpiryTime: nsTime(inst.Terms.ExpiryTime),
		YesAssetID: string(inst.Info.BaseAssetID), NoAssetID: string(inst.Terms.NoAssetID),
		QuoteAssetID: string(inst.Info.QuoteAssetID), ObservableID: string(inst.Terms.ResolverID),
	}
	if k, err := decimal.NewFromString(inst.Predicate.Strike); err == nil && k.IsPositive() {
		p.Strike = &k
	}
	if o := inst.Resolution.Outcome; o != "" && o != "INVALID" {
		p.Outcome = o
	}
	return p, true
}

// nsTime reads Unix nanoseconds; zero or unreadable is the zero time.
func nsTime(s tm.Str) time.Time {
	ns, err := strconv.ParseInt(string(s), 10, 64)
	if err != nil || ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}
