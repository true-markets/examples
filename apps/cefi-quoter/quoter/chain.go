package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// An outcome chain is a series of up/down markets the exchange lists one after another, each
// for one period: BTC-UD5M lists BTC-UD5M-2612102055, then BTC-UD5M-2612102100, and so on. A
// chain is followed rather than added market by market: each period is picked up when it's
// listed and dropped once it has paid out. Each period is priced (see updown.go) and shown with
// the ladder the chain would quote; nothing is quoted on them yet.

// ChainConfig is what's saved for each chain. Params nil means the defaults.
type ChainConfig struct {
	Params *ChainParams `json:"params,omitempty"`
}

// chainState is one followed chain.
type chainState struct {
	params  ChainParams
	blend   reference.BlendConfig
	periods map[string]Period // by instrument id
	vol     volEstimate
	// basis is the index minus the reference, smoothed: the reference moves the price between the
	// index's once-a-second bars, and basis lines it up with the level the exchange judges by.
	basis    float64
	basisSet bool
	samples  map[string][]CalSample // fair value noted so far, by instrument id
	brier    brierSum
}

// indexState is the exchange's view of one observable, from the INDEX channel.
type indexState struct {
	last  float64
	state string
	seen  time.Time // when the last bar arrived
	bars  []indexBar
}

// PeriodPrice is a period priced: fair value, what it's made of, and the shadow ladder.
type PeriodPrice struct {
	// Fair is the chance of YES, nil when the period can't be priced; Problem then says why.
	Fair    *float64 `json:"fair"`
	Problem string   `json:"problem,omitempty"`
	S       *float64 `json:"s"` // the index level priced from: the reference plus the basis
	K       *float64 `json:"k"` // the strike, or S before the period opens
	TauSecs float64  `json:"tauSecs"`
	VolPct  float64  `json:"volPct"` // σ, annualized
	// Window is the mean the index has printed so far inside the settlement window, if it has begun.
	WindowMean *float64          `json:"windowMean,omitempty"`
	Bids       []decimal.Decimal `json:"bids"`
	Asks       []decimal.Decimal `json:"asks"`
}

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
	// Price is filled in when the chain is read, for periods not yet resolved.
	Price *PeriodPrice `json:"price,omitempty"`
}

// ChainStatus is one chain and its live periods, earliest first.
type ChainStatus struct {
	Name    string      `json:"name"`
	Periods []Period    `json:"periods"`
	Params  ChainParams `json:"params"`
	// Reference is the blend S comes from.
	Reference string `json:"reference"`
	// Brier is the mean squared error of every fair value noted against its verdict, over Scored
	// notes: 0 is perfect, 0.25 is a coin flip.
	Brier  *float64 `json:"brier"`
	Scored int      `json:"scored"`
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
	if !d.addChain(ctx, name, ChainConfig{}, insts, true) {
		return fmt.Errorf("%s has no period listed on %s (is the chain running?)", name, d.cfg.Environment)
	}
	d.save()
	return nil
}

// RestoreChain follows a chain saved by an earlier run. Unlike AddChain it doesn't need a period
// listed: a paused chain comes back as it was. Its periods arrive with the next instrument read.
func (d *Desk) RestoreChain(name string, cfg ChainConfig) error {
	if !chainName.MatchString(name) {
		return fmt.Errorf("%q isn't a chain name", name)
	}
	if d.cfg.Instruments == nil {
		return fmt.Errorf("outcome chains need a live exchange; %s doesn't list them", d.cfg.Environment)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d.addChain(ctx, name, cfg, nil, false)
	d.readPeriodsSoon()
	return nil
}

// addChain adds a chain with the periods in insts. With mustList it adds nothing, and says so,
// when none of insts is one of its periods.
func (d *Desk) addChain(ctx context.Context, name string, cfg ChainConfig, insts []tm.Instrument, mustList bool) bool {
	periods := map[string]Period{}
	for _, inst := range insts {
		if p, ok := periodOf(name, inst); ok && !gone[p.State] {
			periods[p.InstrumentID] = p
		}
	}
	if mustList && len(periods) == 0 {
		return false
	}
	c := &chainState{params: DefaultChainParams(), blend: d.chainBlend(ctx, name), periods: periods, samples: map[string][]CalSample{}}
	if cfg.Params != nil {
		c.params = *cfg.Params
	}
	d.mu.Lock()
	_, exists := d.chains[name]
	var observables []string
	if !exists {
		c.brier = d.calScores[name]
		d.chains[name] = c
		observables = d.newObservablesLocked(c)
	}
	first := len(d.chains) == 1
	d.mu.Unlock()
	if exists {
		return true
	}
	d.subscribe(c.blend)
	if first && d.cfg.OnChain != nil {
		d.cfg.OnChain()
	}
	d.watchObservables(observables)
	d.log.Info("following chain", "chain", name, "periods", len(periods), "reference", c.blend.Describe())
	return true
}

// chainBlend is the reference a chain prices from: the sources found for its underlying (BTC for
// BTC-UD5M), or Coinbase's USD pair when none are.
func (d *Desk) chainBlend(ctx context.Context, name string) reference.BlendConfig {
	code, _, _ := strings.Cut(name, "-UD")
	cfg := reference.Single(code + "-USD")
	if d.cfg.Suggest != nil {
		if srcs := d.cfg.Suggest(ctx, code, false); len(srcs) > 0 {
			cfg = reference.BlendConfig{Sources: srcs, Weighting: reference.WeightFixed}
		}
	}
	if n, err := cfg.Normalized(); err == nil {
		return n
	}
	return reference.Single(code + "-USD")
}

// newObservablesLocked notes the observables c's periods are judged by that no chain had yet, so
// their INDEX stream can be subscribed.
func (d *Desk) newObservablesLocked(c *chainState) []string {
	var out []string
	for _, p := range c.periods {
		if p.ObservableID == "" || p.ObservableID == "0" {
			continue
		}
		if _, ok := d.indexes[p.ObservableID]; !ok {
			d.indexes[p.ObservableID] = &indexState{}
			out = append(out, p.ObservableID)
		}
	}
	return out
}

func (d *Desk) watchObservables(ids []string) {
	for _, id := range ids {
		d.log.Info("watching index", "observable", id)
		if d.cfg.OnObservable != nil {
			d.cfg.OnObservable(id)
		}
	}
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
	now := time.Now()
	out := make([]ChainStatus, 0, len(d.chains))
	for name, c := range d.chains {
		cs := ChainStatus{Name: name, Periods: make([]Period, 0, len(c.periods)), Params: c.params,
			Reference: c.blend.Describe(), Brier: c.brier.score(), Scored: c.brier.n}
		for _, p := range c.periods {
			if p.Outcome == "" {
				p.Price = d.priceLocked(c, p, now)
			}
			cs.Periods = append(cs.Periods, p)
		}
		sort.Slice(cs.Periods, func(i, j int) bool { return cs.Periods[i].Symbol < cs.Periods[j].Symbol })
		out = append(out, cs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (d *Desk) chainConfigsLocked() map[string]ChainConfig {
	out := make(map[string]ChainConfig, len(d.chains))
	for name, c := range d.chains {
		p := c.params
		out[name] = ChainConfig{Params: &p}
	}
	return out
}

// Chain is one followed chain, priced, or false if it isn't followed.
func (d *Desk) Chain(name string) (ChainStatus, bool) {
	for _, c := range d.Chains() {
		if c.Name == name {
			return c, true
		}
	}
	return ChainStatus{}, false
}

// UpdateChainParams applies a partial update to a chain's parameters.
func (d *Desk) UpdateChainParams(name string, patch []byte) (ChainParams, error) {
	d.mu.Lock()
	c, ok := d.chains[name]
	if !ok {
		d.mu.Unlock()
		return ChainParams{}, fmt.Errorf("%s isn't followed", name)
	}
	p, err := c.params.Merge(patch)
	if err == nil {
		c.params = p
	}
	d.mu.Unlock()
	if err == nil {
		d.save()
	}
	return p, err
}

// OnInstrument takes one instrument's new state from the INSTRUMENT channel: a period is added
// when it's first seen, updated after, and dropped once it has paid out.
func (d *Desk) OnInstrument(inst tm.Instrument) {
	d.mu.Lock()
	var news, observables []string
	for name, c := range d.chains {
		p, ok := periodOf(name, inst)
		if !ok {
			continue
		}
		d.scoreLocked(name, c, p)
		periods := c.periods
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
		observables = append(observables, d.newObservablesLocked(c)...)
	}
	d.mu.Unlock()
	d.watchObservables(observables)
	for _, n := range news {
		d.log.Info("period: " + n)
	}
}

// setPeriods replaces every chain's periods with those in a full read of the instruments, so a
// period the exchange no longer lists (or whose last update the feed missed) doesn't linger.
func (d *Desk) setPeriods(insts []tm.Instrument) {
	d.mu.Lock()
	var observables []string
	for name, c := range d.chains {
		periods := map[string]Period{}
		for _, inst := range insts {
			p, ok := periodOf(name, inst)
			if !ok {
				continue
			}
			d.scoreLocked(name, c, p)
			if !gone[p.State] {
				periods[p.InstrumentID] = p
			}
		}
		for id := range c.samples {
			if _, ok := periods[id]; !ok {
				delete(c.samples, id) // gone without a verdict we saw
			}
		}
		c.periods = periods
		observables = append(observables, d.newObservablesLocked(c)...)
	}
	d.mu.Unlock()
	d.watchObservables(observables)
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

// --- pricing ---------------------------------------------------------------------------------

const (
	// indexSilence: an index with no bar for this long isn't live, whatever its last state said.
	indexSilence = 5 * time.Second
	// chainRefStale: a reference price older than this isn't used.
	chainRefStale = 10 * time.Second
	// indexKeep is how much index history is kept, for the settlement window.
	indexKeep = 10 * time.Minute
	// basisWeight is how much each index bar moves the basis.
	basisWeight = 0.2
)

// OnIndex takes one bar, or a feed-state change, from the INDEX channel.
func (d *Desk) OnIndex(ix tm.Index) {
	id := string(ix.ObservableID)
	start, end := nsTime(ix.IntervalStart), nsTime(ix.IntervalEnd)
	last, _ := strconv.ParseFloat(ix.Last, 64)
	twap, _ := strconv.ParseFloat(ix.Twap, 64)
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.indexes[id]
	if !ok {
		return
	}
	st.state = ix.State
	if end.IsZero() || last <= 0 || ix.State != "ACTIVE" {
		return
	}
	st.last, st.seen = last, now
	if n := len(st.bars); twap > 0 && !start.IsZero() && (n == 0 || end.After(st.bars[n-1].end)) {
		st.bars = append(st.bars, indexBar{start: start, end: end, twap: twap})
	}
	cut := 0
	for cut < len(st.bars) && now.Sub(st.bars[cut].end) > indexKeep {
		cut++
	}
	st.bars = st.bars[cut:]
	for _, c := range d.chains {
		if !c.judgedBy(id) {
			continue
		}
		if mid, ok := d.chainMidLocked(c, now); ok {
			if b := last - mid; c.basisSet {
				c.basis += basisWeight * (b - c.basis)
			} else {
				c.basis, c.basisSet = b, true
			}
		}
	}
}

func (c *chainState) judgedBy(observable string) bool {
	for _, p := range c.periods {
		if p.ObservableID == observable {
			return true
		}
	}
	return false
}

// chainMidLocked is the chain's reference price now, if it has a good one.
func (d *Desk) chainMidLocked(c *chainState, now time.Time) (float64, bool) {
	v := reference.Evaluate(c.blend, d.latestLocked(c.blend), now, chainRefStale)
	if v.Problem != "" || v.Mid == nil || !v.Mid.IsPositive() {
		return 0, false
	}
	return v.Mid.InexactFloat64(), true
}

// onChainTickLocked feeds a reference tick to the volatility of every chain priced from it.
func (d *Desk) onChainTickLocked(t reference.Tick) {
	for _, c := range d.chains {
		if !c.blend.Has(t.Reference) {
			continue
		}
		if mid, ok := d.chainMidLocked(c, t.Seen); ok {
			c.vol.add(t.Seen, mid, float64(c.params.VolHalfLifeSecs))
		}
	}
}

// priceLocked prices one period of c at now.
func (d *Desk) priceLocked(c *chainState, p Period, now time.Time) *PeriodPrice {
	pr := &PeriodPrice{TauSecs: math.Max(p.ExpiryTime.Sub(now).Seconds(), 0), Bids: []decimal.Decimal{}, Asks: []decimal.Decimal{}}
	sigma := c.vol.sigma(c.params)
	pr.VolPct = sigma * math.Sqrt(secondsPerYear) * 100
	v := reference.Evaluate(c.blend, d.latestLocked(c.blend), now, chainRefStale)
	ix := d.indexes[p.ObservableID]
	switch {
	case ix == nil || ix.seen.IsZero():
		pr.Problem = "no index from the exchange yet"
	case ix.state != "ACTIVE":
		pr.Problem = "the exchange's index feed is " + strings.ToLower(ix.state)
	case now.Sub(ix.seen) > indexSilence:
		pr.Problem = fmt.Sprintf("no index bar for %.0fs", now.Sub(ix.seen).Seconds())
	case v.Problem != "":
		pr.Problem = "reference: " + v.Problem
	case v.Mid == nil || !v.Mid.IsPositive():
		pr.Problem = "no reference price"
	}
	if v.Mid == nil || !v.Mid.IsPositive() {
		return pr
	}
	mid := v.Mid.InexactFloat64()
	s := mid + c.basis
	pr.S = &s
	k := s
	if p.Strike != nil {
		k = p.Strike.InexactFloat64()
	}
	pr.K = &k
	if pr.Problem == "" {
		if gap := math.Abs(ix.last-mid) / mid * 10_000; gap > c.params.MaxIndexGapBps {
			pr.Problem = fmt.Sprintf("the index and the reference are %.0f bps apart", gap)
		}
	}
	if pr.Problem != "" {
		return pr
	}
	w := float64(c.params.WindowSecs)
	a, covered := windowMean(ix.bars, p.ExpiryTime.Add(-time.Duration(c.params.WindowSecs)*time.Second), now)
	if covered > 0 {
		pr.WindowMean = &a
	}
	fair := fairYes(s, k, sigma*s, p.ExpiryTime.Sub(now).Seconds(), w, a, covered)
	pr.Fair = &fair
	pr.Bids, pr.Asks = shadowLadder(fair, c.params)
	return pr
}

// --- calibration -----------------------------------------------------------------------------

// calibrationLate: a minute mark is noted up to this long after it, then skipped.
const calibrationLate = 10 * time.Second

// sampleCalibration notes fair value for every period at open and each whole minute after.
func (d *Desk) sampleCalibration(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.chains {
		for id, p := range c.periods {
			if p.OpenTime.IsZero() || p.Outcome != "" || now.Before(p.OpenTime) || !now.Before(p.ExpiryTime) {
				continue
			}
			at := int(now.Sub(p.OpenTime) / time.Minute * 60)
			mark := p.OpenTime.Add(time.Duration(at) * time.Second)
			if now.Sub(mark) > calibrationLate || slices.ContainsFunc(c.samples[id], func(s CalSample) bool { return s.AtSecs == at }) {
				continue
			}
			if pr := d.priceLocked(c, p, now); pr.Fair != nil {
				c.samples[id] = append(c.samples[id], CalSample{AtSecs: at, Fair: *pr.Fair})
			}
		}
	}
}

// scoreLocked scores a period's notes against its verdict, once, when the verdict is first seen.
func (d *Desk) scoreLocked(chain string, c *chainState, p Period) {
	notes, ok := c.samples[p.InstrumentID]
	if !ok {
		return
	}
	if p.Outcome == "" {
		if gone[p.State] {
			delete(c.samples, p.InstrumentID)
		}
		return
	}
	delete(c.samples, p.InstrumentID)
	r := CalRecord{Chain: chain, Symbol: p.Symbol, Expiry: p.ExpiryTime, Outcome: p.Outcome, Samples: notes}
	c.brier.add(r)
	if d.cfg.CalibrationFile == "" {
		return
	}
	line, _ := json.Marshal(r)
	f, err := os.OpenFile(d.cfg.CalibrationFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		d.log.Warn("writing the calibration log failed", "file", d.cfg.CalibrationFile, "err", err)
	}
}

// loadCalibration reads the scores so far from the calibration log, by chain. A missing file is
// no scores yet; an unreadable line is skipped.
func loadCalibration(path string) map[string]brierSum {
	out := map[string]brierSum{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		var r CalRecord
		if json.Unmarshal([]byte(line), &r) != nil || r.Chain == "" {
			continue
		}
		s := out[r.Chain]
		s.add(r)
		out[r.Chain] = s
	}
	return out
}
