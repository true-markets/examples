package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// Listing is a book the exchange offers, which the desk can add.
type Listing struct {
	Symbol       string `json:"symbol"`
	InstrumentID string `json:"instrumentId"`
	BaseAssetID  string `json:"baseAssetId"`
	QuoteAssetID string `json:"quoteAssetId"`
	BaseSymbol   string `json:"baseSymbol"`
	QuoteSymbol  string `json:"quoteSymbol"`
	// Reference is where the book's fair value comes from unless it names another: for crypto,
	// the base asset in USD on Coinbase (BTC-USDC -> BTC-USD); for a tokenized stock, the stock's
	// perp on Hyperliquid (GOOGLC-USDC -> hyperliquid:xyz:GOOGL). Empty if there's no good default.
	Reference string `json:"reference"`
	// Underlying is what the book tracks, for finding more sources: a stock's ticker (GOOGL) or
	// a crypto asset (BTC). Stock says which.
	Underlying string `json:"underlying,omitempty"`
	Stock      bool   `json:"stock,omitempty"`
	// Token is the contract that says how many shares one token is worth, if there is one.
	Token *TokenContract `json:"token,omitempty"`
}

// TokenContract is where a base asset lives on its chain.
type TokenContract struct {
	Chain   string `json:"chain"`
	Address string `json:"address"`
}

// BookConfig is what's saved for each book: enough to add it again on the next start.
type BookConfig struct {
	Blend  *reference.BlendConfig `json:"blend,omitempty"`
	Params Params                 `json:"params"`
}

// DeskConfig is everything the desk needs that isn't a book.
type DeskConfig struct {
	Mode        string // live or paper
	Environment string // production, uat or paper
	ClientID    string
	Transport   string // rest or fix
	IDPrefix    string
	// OrderRate and OrderRatePerMin are the most new orders and modifies in any second and any
	// minute, across every book (see Pacer). 0 for no limit of our own; a rate-limit reject still
	// pauses sending.
	OrderRate       int
	OrderRatePerMin int
	Defaults        Params // for books added without their own settings
	Catalog         []Listing
	// RefreshCatalog lists the books on offer again, so instruments the exchange lists after the
	// start can be added without a restart. Optional; without it the catalog stays as it started.
	RefreshCatalog func(ctx context.Context) ([]Listing, error)
	Venue          Venue
	// NewTransport makes the order transport for one book.
	NewTransport func(Market) Transport
	// CheckReference fails if a reference source doesn't exist. Optional.
	CheckReference func(ctx context.Context, ref string) error
	// Subscribe starts streaming a reference source. Optional.
	Subscribe func(ref string)
	// Suggest lists the reference sources for an underlying. Optional.
	Suggest func(ctx context.Context, underlying string, stock bool) []reference.Source
	// ReadTokenMultipliers reads how many shares each token contract says one token is worth, by
	// address (see tokenmult.go). It may return some along with an error. Optional: without it,
	// every book's token multiplier is as set.
	ReadTokenMultipliers func(ctx context.Context, addresses []string) (map[string]reference.TokenMultiplier, error)
	// OnAdd subscribes the venue's feeds for a new book (its EBBO and DEPTH). Optional.
	OnAdd func(Market)
	// ResyncDepth asks the market feed for a fresh DEPTH snapshot of one book, after an update was
	// missed. Optional: without it the book prices exits off the best bid and ask until the feed
	// reconnects.
	ResyncDepth func(symbol string)
	// OnReference sees every book's blended reference price (the paper exchange fills from it).
	// Optional.
	OnReference func(symbol string, t reference.Tick)
	// Save stores the books and the quoter-wide settings after any change, so they come back on
	// the next start. Optional.
	Save func(map[string]BookConfig, Settings) error
	// Defi refills a book's base asset from DeFi when CeFi runs low on it (see topup.go).
	// Optional: without it, top-ups say they have no DeFi venue. DefiQuotesPerMin limits DeFi
	// quotes across every book.
	Defi             DefiVenue
	DefiQuotesPerMin int
	// QuoteReserve is the USDC no book may touch (Settings).
	QuoteReserve decimal.Decimal
	// SaveState stores position, PnL, activity and the trade journal, so a restart picks up where
	// this run left off (see state.go). Optional.
	SaveState func(State) error
	Log       *slog.Logger
}

// Desk runs every book in the process. It owns what the books share: one Ledger (so two books
// never spend the same balance), one balance read for all of them, one drop copy, one market-data
// connection and one reference feed, routed to the book each message is for.
type Desk struct {
	cfg     DeskConfig
	ledger  *Ledger
	pacer   *Pacer
	defi    *DefiBudget
	journal *Journal
	// feesReadAt is when the account's fills were last read for their fees. Only the desk loop
	// touches it.
	feesReadAt time.Time
	// feeRatesDue is when the account's fee rates are next read. Only the desk loop touches it.
	feeRatesDue time.Time
	// exchangeFees is the account's fee rates as last read, nil until then. Under mu.
	exchangeFees *ExchangeFees
	// feesErr is why the last read of the fee rates failed, empty once one works. Under mu.
	feesErr string
	// resyncAt is when each book last asked for a fresh DEPTH snapshot. Only OnMarket touches it.
	resyncAt map[string]time.Time
	log      *slog.Logger
	// catalog is the books on offer and names the asset symbols, refreshed by maybeRefreshCatalog.
	// Under catMu.
	catMu       sync.RWMutex
	catalog     map[string]Listing
	catalogList []Listing         // in the exchange's order, for Available
	names       map[string]string // asset id -> symbol
	catalogDue  time.Time         // when the catalog is next re-read; only the desk loop touches it
	started     time.Time

	tokenKick chan struct{} // asks runTokenMultipliers for a read now

	mu           sync.Mutex
	ctx          context.Context
	books        map[string]*deskBook // by symbol
	byInstrument map[string]*Engine
	conns        map[string]*ConnState
	latest       map[string]reference.Tick            // every reference source's last tick
	checked      map[string]time.Time                 // sources found to exist, and when
	tokens       map[string]reference.TokenMultiplier // each token contract's multiplier, by address
	saved        *State                               // the last run's state, for books still to be added
	lastState    []byte                               // the state last written, to skip unchanged writes
}

type deskBook struct {
	engine *Engine
	// pricing is held through a reprice. Ticks and the token multiplier's reads reprice from their
	// own goroutines, and the one that started first mustn't finish last with an older price.
	// Taken before d.mu and the engine's lock.
	pricing sync.Mutex
	blend   reference.BlendConfig
	view    reference.BlendView
	// flagged is each source's last state worth an event (out of line, or a suspected corporate
	// action), so the events log one line per change rather than one per tick.
	flagged map[string]string
	// resting is what the last run left resting on this book, until RecoverMissedFills checks it.
	resting []OrderState
	// since is when the blend was set: for blendWarmup after it, the book waits for every
	// weighted source rather than quote off the first one to speak.
	since time.Time
	// autoAt is when auto-adjusting multipliers last moved (or the blend was set); autoDirty says
	// they moved since the books were last saved; autoLogged is each one as the events last told it.
	autoAt     time.Time
	autoDirty  bool
	autoLogged map[string]decimal.Decimal
	// tokenAccepted: a person has just saved this reference, so a big change in the token's
	// multiplier is theirs to have checked.
	tokenAccepted bool
	cancel        context.CancelFunc
	done          chan struct{}
}

func NewDesk(cfg DeskConfig) *Desk {
	d := &Desk{
		cfg:          cfg,
		ledger:       NewLedger(),
		pacer:        NewPacer(cfg.OrderRate, cfg.OrderRatePerMin),
		defi:         NewDefiBudget(cfg.DefiQuotesPerMin),
		journal:      NewJournal(),
		resyncAt:     map[string]time.Time{},
		log:          cfg.Log,
		catalog:      map[string]Listing{},
		names:        map[string]string{},
		started:      time.Now(),
		books:        map[string]*deskBook{},
		byInstrument: map[string]*Engine{},
		conns:        map[string]*ConnState{},
		latest:       map[string]reference.Tick{},
		checked:      map[string]time.Time{},
		tokens:       map[string]reference.TokenMultiplier{},
		tokenKick:    make(chan struct{}, 1),
	}
	d.ledger.SetReserve(cfg.QuoteReserve)
	d.setCatalog(cfg.Catalog)
	d.catalogDue = time.Now().Add(catalogEvery)
	for _, c := range []string{ConnDropCopy, ConnMarket, ConnReference} {
		d.conns[c] = &ConnState{Since: time.Now(), Reason: "connecting"}
	}
	return d
}

func (d *Desk) Ledger() *Ledger { return d.ledger }

// Trades is every fill this run, newest first (up to limit; 0 for all), with mark-outs.
func (d *Desk) Trades(limit int) TradesReport { return d.journal.Report(limit) }

// Rejects is every book's kept rejects, newest first, at most limit.
func (d *Desk) Rejects(limit int) []Reject {
	out := []Reject{}
	for _, e := range d.engines() {
		out = append(out, e.Rejects()...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// --- books -----------------------------------------------------------------------------------

// Add starts managing a book, stopped (or quoting, if enabled). blend nil uses the listing's
// default reference; params nil uses the desk's defaults.
func (d *Desk) Add(ctx context.Context, symbol string, blend *reference.BlendConfig, params *Params, enabled bool) (Market, error) {
	l, ok := d.listingOrRefresh(ctx, symbol)
	if !ok {
		return Market{}, fmt.Errorf("%s is not a book on %s", symbol, d.cfg.Environment)
	}
	cfg, err := d.blendFor(ctx, l, blend)
	if err != nil {
		return Market{}, err
	}
	p := d.cfg.Defaults
	if params != nil {
		p = *params
	}
	if err := p.Validate(); err != nil {
		return Market{}, err
	}
	d.mu.Lock()
	_, exists := d.books[symbol]
	d.mu.Unlock()
	if exists {
		return Market{}, fmt.Errorf("%s is already added", symbol)
	}

	market := Market{
		Symbol: l.Symbol, InstrumentID: l.InstrumentID, BaseAssetID: l.BaseAssetID, QuoteAssetID: l.QuoteAssetID,
		BaseSymbol: l.BaseSymbol, QuoteSymbol: l.QuoteSymbol, Reference: cfg.Primary(), Blend: cfg,
	}
	book := NewBook(d.cfg.IDPrefix, l.InstrumentID)
	e := NewEngine(market, p, d.cfg.Venue, d.ledger, d.cfg.NewTransport(market), book, enabled, d.log.With("book", symbol))
	e.journal = d.journal
	e.pacer = d.pacer
	e.defi, e.defiBudget = d.cfg.Defi, d.defi

	d.mu.Lock()
	if _, exists := d.books[symbol]; exists {
		d.mu.Unlock()
		return Market{}, fmt.Errorf("%s is already added", symbol)
	}
	d.ledger.Register(book, l.BaseAssetID, l.QuoteAssetID)
	if d.exchangeFees != nil {
		x := *d.exchangeFees
		e.exchangeFees = &x // a book added later prices with the rates already read
	}
	db := &deskBook{engine: e, blend: cfg, flagged: map[string]string{}, since: time.Now()}
	d.restoreBookLocked(db, symbol)
	d.books[symbol] = db
	d.byInstrument[l.InstrumentID] = e
	for name, c := range d.conns {
		e.SetConn(name, c.Up, c.Reason)
	}
	if d.ctx != nil {
		d.startLocked(db)
	}
	d.mu.Unlock()

	d.subscribe(cfg)
	if d.cfg.OnAdd != nil {
		d.cfg.OnAdd(market)
	}
	d.kickTokens()
	d.log.Info("book added", "book", symbol, "reference", cfg.Describe(), "enabled", enabled)
	d.save()
	return market, nil
}

// blendFor checks a book's reference: every source must exist. nil means the listing's default.
func (d *Desk) blendFor(ctx context.Context, l Listing, blend *reference.BlendConfig) (reference.BlendConfig, error) {
	var cfg reference.BlendConfig
	if blend != nil {
		cfg = *blend
	} else {
		if l.Reference == "" {
			return cfg, fmt.Errorf("%s has no default reference price; name one (a Coinbase product like BTC-USD, hyperliquid:xyz:TICKER, or kraken:TICKERx/USD)", l.Symbol)
		}
		cfg = reference.Single(l.Reference)
	}
	cfg, err := cfg.Normalized()
	if err != nil {
		return cfg, fmt.Errorf("%s reference: %w", l.Symbol, err)
	}
	for _, s := range cfg.Sources {
		if err := d.check(ctx, s.Ref); err != nil {
			return cfg, fmt.Errorf("%s for %s: %w", reference.Describe(s.Ref), l.Symbol, err)
		}
	}
	return cfg, nil
}

// check asks the source whether a reference exists, remembering a yes for a while: the preview
// asks every couple of seconds.
func (d *Desk) check(ctx context.Context, ref string) error {
	if d.cfg.CheckReference == nil {
		return nil
	}
	d.mu.Lock()
	at, ok := d.checked[ref]
	d.mu.Unlock()
	if ok && time.Since(at) < 10*time.Minute {
		return nil
	}
	if err := d.cfg.CheckReference(ctx, ref); err != nil {
		return err
	}
	d.mu.Lock()
	d.checked[ref] = time.Now()
	d.mu.Unlock()
	return nil
}

func (d *Desk) subscribe(cfg reference.BlendConfig) {
	if d.cfg.Subscribe == nil {
		return
	}
	for _, s := range cfg.Sources {
		d.cfg.Subscribe(s.Ref)
	}
}

// SetBlend changes a book's reference: its sources, weights and multipliers. It takes effect on
// the next tick, quoting or not.
func (d *Desk) SetBlend(ctx context.Context, symbol string, blend reference.BlendConfig) (Market, error) {
	l, ok := d.listing(symbol)
	if !ok || d.Engine(symbol) == nil {
		return Market{}, fmt.Errorf("%s isn't added", symbol)
	}
	cfg, err := d.blendFor(ctx, l, &blend)
	if err != nil {
		return Market{}, err
	}
	d.subscribe(cfg)
	d.mu.Lock()
	db := d.books[symbol]
	if db == nil {
		d.mu.Unlock()
		return Market{}, fmt.Errorf("%s isn't added", symbol)
	}
	// A client that doesn't know about auto sends the multiplier back as it was: keep following.
	if cfg.AutoTokenMultiplier == nil && cfg.TokenMultiplier.Equal(db.blend.TokenMultiplier) {
		cfg.AutoTokenMultiplier = db.blend.AutoTokenMultiplier
	}
	if cfg.TokenMultiplier.Equal(db.blend.TokenMultiplier) {
		cfg.TokenMultiplierAt = db.blend.TokenMultiplierAt
	} else {
		cfg.TokenMultiplierAt = nil
	}
	db.blend = cfg
	db.tokenAccepted = true
	db.flagged = map[string]string{}
	db.since = time.Now()
	db.autoAt, db.autoLogged = db.since, nil
	e := db.engine
	d.mu.Unlock()
	e.mu.Lock()
	e.market.Reference, e.market.Blend = cfg.Primary(), cfg
	e.eventLocked("reference", "reference set to "+cfg.Describe())
	m := e.market
	e.mu.Unlock()
	d.kickTokens()
	d.log.Info("reference changed", "book", symbol, "reference", cfg.Describe())
	d.reprice(symbol, false)
	d.save()
	return m, nil
}

// Preview is a reference config evaluated against live prices, before it's saved: each source's
// price and the blend they make, and, for a book already quoting, the book's own price next to it.
type Preview struct {
	Symbol string              `json:"symbol"`
	Blend  reference.BlendView `json:"blend"`
	// The book on the exchange, if it's added and its market data is in.
	BookBid *decimal.Decimal `json:"bookBid"`
	BookAsk *decimal.Decimal `json:"bookAsk"`
	BookMid *decimal.Decimal `json:"bookMid"`
	// BookGapBps is the book's mid against the blend: a large, steady gap suggests the token
	// carries a multiplier the token multiplier doesn't have yet.
	BookGapBps *float64 `json:"bookGapBps"`
	// TokenMultiplier is what the token multiplier would be for the blend to match the book's mid.
	TokenMultiplier *decimal.Decimal `json:"tokenMultiplier"`
	// Token is what the token's contract says, for a token that has one.
	Token    *TokenView `json:"token,omitempty"`
	Warnings []string   `json:"warnings"`
}

// Preview evaluates a reference config for a book. Its sources are checked and subscribed, so a
// first preview may show them waiting; ask again in a second or two. Sources stay subscribed
// until the quoter restarts.
func (d *Desk) Preview(ctx context.Context, symbol string, blend reference.BlendConfig) (Preview, error) {
	l, ok := d.listing(symbol)
	if !ok {
		return Preview{}, fmt.Errorf("%s is not a book on %s", symbol, d.cfg.Environment)
	}
	cfg, err := d.blendFor(ctx, l, &blend)
	if err != nil {
		return Preview{}, err
	}
	d.subscribe(cfg)
	token, tokenWarn := d.previewToken(ctx, symbol, &cfg)
	maxAge := time.Duration(d.cfg.Defaults.RefStaleMs) * time.Millisecond
	d.mu.Lock()
	latest := d.latestLocked(cfg)
	db := d.books[symbol]
	d.mu.Unlock()
	if db != nil {
		maxAge = time.Duration(db.engine.Params().RefStaleMs) * time.Millisecond
	}
	pv := Preview{Symbol: symbol, Blend: reference.Evaluate(cfg, latest, time.Now(), maxAge), Token: token, Warnings: []string{}}
	if tokenWarn != "" {
		pv.Warnings = append(pv.Warnings, tokenWarn)
	}
	if db != nil {
		e := db.engine
		e.mu.Lock()
		if e.bestBid != nil && e.bestAsk != nil {
			b, a := *e.bestBid, *e.bestAsk
			m := b.Add(a).Div(decimal.NewFromInt(2))
			pv.BookBid, pv.BookAsk, pv.BookMid = &b, &a, &m
		}
		e.mu.Unlock()
	}
	if pv.BookMid != nil && pv.Blend.Mid != nil && pv.Blend.Mid.IsPositive() {
		gap := pv.BookMid.Div(*pv.Blend.Mid).Sub(decimal.NewFromInt(1)).Mul(tenK).InexactFloat64()
		pv.BookGapBps = &gap
		if pv.Blend.PerShare != nil && pv.Blend.PerShare.IsPositive() {
			tm := pv.BookMid.Div(*pv.Blend.PerShare).Round(6)
			pv.TokenMultiplier = &tm
		}
		if gap > 200 || gap < -200 {
			pv.Warnings = append(pv.Warnings, fmt.Sprintf("%s trades %+.0f bps from this reference. Our own quotes are part of that book, so the gap is only telling when other people's orders make up the touch; if they do, the token may represent more or less than one share: try a token multiplier of %s", symbol, gap, pv.TokenMultiplier))
		}
	}
	if pv.Blend.Used == 1 && len(cfg.Sources) == 1 {
		pv.Warnings = append(pv.Warnings, "one source: nothing to check it against, so a bad or pushed price goes straight into the quotes. Add a second source, even at weight 0 to watch it")
	}
	return pv, nil
}

// SuggestSources lists the reference sources found for a book's underlying.
func (d *Desk) SuggestSources(ctx context.Context, symbol string) ([]reference.Source, error) {
	l, ok := d.listing(symbol)
	if !ok {
		return nil, fmt.Errorf("%s is not a book on %s", symbol, d.cfg.Environment)
	}
	if d.cfg.Suggest == nil || l.Underlying == "" {
		if l.Reference == "" {
			return []reference.Source{}, nil
		}
		return []reference.Source{{Ref: l.Reference, Weight: 1}}, nil
	}
	out := d.cfg.Suggest(ctx, l.Underlying, l.Stock)
	if out == nil {
		out = []reference.Source{}
	}
	return out, nil
}

func (d *Desk) latestLocked(cfg reference.BlendConfig) map[string]reference.Tick {
	out := make(map[string]reference.Tick, len(cfg.Sources))
	for _, s := range cfg.Sources {
		if t, ok := d.latest[s.Ref]; ok {
			out[s.Ref] = t
		}
	}
	return out
}

// Remove stops managing a book. It must be stopped with nothing resting.
func (d *Desk) Remove(symbol string) error {
	d.mu.Lock()
	db := d.books[symbol]
	if db == nil {
		d.mu.Unlock()
		return fmt.Errorf("%s isn't added", symbol)
	}
	if !db.engine.Idle() {
		d.mu.Unlock()
		return fmt.Errorf("stop %s and let its orders come down before removing it", symbol)
	}
	delete(d.books, symbol)
	delete(d.byInstrument, db.engine.market.InstrumentID)
	d.ledger.Unregister(db.engine.book)
	d.mu.Unlock()
	if db.cancel != nil {
		db.cancel()
		<-db.done
	}
	d.log.Info("book removed", "book", symbol)
	d.save()
	return nil
}

// Engine is one book's engine, or nil.
func (d *Desk) Engine(symbol string) *Engine {
	d.mu.Lock()
	defer d.mu.Unlock()
	if db := d.books[symbol]; db != nil {
		return db.engine
	}
	return nil
}

func (d *Desk) engines() []*Engine {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*Engine, 0, len(d.books))
	for _, db := range d.books {
		out = append(out, db.engine)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].market.Symbol < out[j].market.Symbol })
	return out
}

// UpdateParams changes one book's parameters and saves them.
func (d *Desk) UpdateParams(symbol string, patch []byte) (Params, error) {
	e := d.Engine(symbol)
	if e == nil {
		return Params{}, fmt.Errorf("%s isn't added", symbol)
	}
	p, err := e.UpdateParams(patch)
	if err == nil {
		d.save()
	}
	return p, err
}

func (d *Desk) settingsLocked() Settings {
	return Settings{QuoteReserve: d.cfg.QuoteReserve, OrderRate: d.cfg.OrderRate, OrderRatePerMin: d.cfg.OrderRatePerMin, DefiQuotesPerMin: d.cfg.DefiQuotesPerMin}
}

// Settings are the quoter-wide settings in force.
func (d *Desk) Settings() Settings {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.settingsLocked()
}

// UpdateSettings applies a partial JSON update to the quoter-wide settings, puts it in force and
// saves it.
func (d *Desk) UpdateSettings(patch []byte) (Settings, error) {
	d.mu.Lock()
	cur := d.settingsLocked()
	next, err := cur.Merge(patch)
	if err != nil {
		d.mu.Unlock()
		return cur, err
	}
	d.cfg.OrderRate, d.cfg.OrderRatePerMin = next.OrderRate, next.OrderRatePerMin
	d.pacer.SetLimits(next.OrderRate, next.OrderRatePerMin)
	d.cfg.QuoteReserve = next.QuoteReserve
	d.ledger.SetReserve(next.QuoteReserve)
	d.cfg.DefiQuotesPerMin = next.DefiQuotesPerMin
	d.defi.SetLimit(next.DefiQuotesPerMin)
	d.mu.Unlock()
	if next.QuoteReserve.Equal(cur.QuoteReserve) {
		next.QuoteReserve = cur.QuoteReserve
	}
	if next != cur {
		d.log.Info("quoter settings changed", "quoteReserve", next.QuoteReserve, "orderRateLimit", next.OrderRate, "orderRateLimitPerMin", next.OrderRatePerMin, "defiQuotesPerMin", next.DefiQuotesPerMin)
	}
	d.save()
	return next, nil
}

// SetEnabled starts or stops every book.
func (d *Desk) SetEnabled(on bool) {
	for _, e := range d.engines() {
		e.SetEnabled(on)
	}
}

func (d *Desk) save() {
	if d.cfg.Save == nil {
		return
	}
	d.mu.Lock()
	out := map[string]BookConfig{}
	for sym, db := range d.books {
		b := db.blend
		out[sym] = BookConfig{Blend: &b, Params: db.engine.Params()}
	}
	settings := d.settingsLocked()
	d.mu.Unlock()
	if err := d.cfg.Save(out, settings); err != nil {
		d.log.Warn("saving books failed", "err", err)
	}
}

// --- running ---------------------------------------------------------------------------------

// Run starts every book's loop and reads balances for all of them until ctx ends.
func (d *Desk) Run(ctx context.Context) {
	d.mu.Lock()
	d.ctx = ctx
	for _, db := range d.books {
		d.startLocked(db)
	}
	d.mu.Unlock()

	go d.runTokenMultipliers(ctx)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	lastSave, lastBooksSave := time.Now(), time.Now()
	for {
		d.maybeReadBalances(ctx)
		d.maybeReadFees(ctx)
		d.maybeReadFeeRates(ctx)
		d.maybeRefreshCatalog(ctx)
		if time.Since(lastSave) >= stateEvery {
			d.SaveState(false)
			lastSave = time.Now()
		}
		if time.Since(lastBooksSave) >= autoSaveEvery {
			d.saveAutoAdjusted()
			lastBooksSave = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (d *Desk) startLocked(db *deskBook) {
	ctx, cancel := context.WithCancel(d.ctx)
	db.cancel, db.done = cancel, make(chan struct{})
	go func() {
		defer close(db.done)
		db.engine.Run(ctx)
	}()
}

// maybeReadBalances reads GET /balances for every book at once. The WebSocket has no balance
// channel, so this is the one thing polled. In between, the ledger follows our own holds live and
// debits fills.
func (d *Desk) maybeReadBalances(ctx context.Context) {
	if !d.ledger.Due(balanceEvery, balanceMaxStale) {
		return
	}
	first := d.ledger.ReadAt().IsZero()
	b, err := d.cfg.Venue.Balances(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("reading balances failed", "err", err)
		}
		d.ledger.Retry()
		return
	}
	d.ledger.OnBalances(b)
	for _, e := range d.engines() {
		e.Nudge()
	}
	if first {
		var parts []string
		for _, a := range d.ledger.Snapshot(d.assetNames()) {
			if a.Symbol != "" {
				parts = append(parts, a.Free.String()+" "+a.Symbol)
			}
		}
		sort.Strings(parts)
		d.log.Info("balances read", "free", strings.Join(parts, ", "))
	}
}

// FeeSource is a venue that lists the account's fills with the fee charged for each.
type FeeSource interface {
	Trades(ctx context.Context, max int) ([]tm.TradeFill, error)
}

// maybeReadFees gives recent fills their fees. The drop copy doesn't carry the fee, so while any
// fill from the last hour is without one, the account's fills are read on the balance cadence
// and each fee goes to its trade and its book's position.
func (d *Desk) maybeReadFees(ctx context.Context) {
	src, ok := d.cfg.Venue.(FeeSource)
	if !ok || time.Since(d.feesReadAt) < balanceEvery || !d.journal.WaitingForFees(time.Now()) {
		return
	}
	d.feesReadAt = time.Now()
	fills, err := src.Trades(ctx, 3)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("reading fills for their fees failed", "err", err)
		}
		return
	}
	for symbol, fees := range d.journal.ApplyFees(fills) {
		if e := d.Engine(symbol); e != nil {
			for _, f := range fees {
				e.AddFee(f)
			}
		}
	}
}

// Shutdown stops every book and waits up to timeout for their cancels to be confirmed. It returns
// how many orders are still resting.
func (d *Desk) Shutdown(ctx context.Context, timeout time.Duration) int {
	engines := d.engines()
	for _, e := range engines {
		e.SetEnabled(false)
	}
	deadline := time.Now().Add(timeout)
	for {
		left := 0
		for _, e := range engines {
			e.pullQuotes(ctx, "shutting down")
			left += e.book.Len()
		}
		if left == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// --- feeds -----------------------------------------------------------------------------------

// SetConn records a shared connection going up or down, for every book.
func (d *Desk) SetConn(name string, up bool, reason string) {
	d.mu.Lock()
	d.conns[name] = &ConnState{Up: up, Reason: reason, Since: time.Now()}
	d.mu.Unlock()
	for _, e := range d.engines() {
		e.SetConn(name, up, reason)
	}
}

// OnDropCopy routes a drop copy to the book its instrument belongs to.
func (d *Desk) OnDropCopy(m tm.Message) {
	if m.Channel != "DROPCOPY" || len(m.Data) == 0 {
		return
	}
	var dc tm.DropCopy
	if err := json.Unmarshal(m.Data, &dc); err != nil {
		d.log.Warn("unparseable drop copy", "err", err)
		return
	}
	d.mu.Lock()
	e := d.byInstrument[string(dc.InstrumentID)]
	d.mu.Unlock()
	if e != nil {
		e.OnDropCopy(dc)
	}
}

// OnMarket routes an EBBO or DEPTH update to its book.
func (d *Desk) OnMarket(m tm.Message) {
	if m.Channel == "DEPTH" && len(m.Data) > 0 && m.Update != "SNAPSHOT_COMPLETE" {
		var dp tm.Depth
		if json.Unmarshal(m.Data, &dp) != nil {
			return
		}
		e := d.Engine(dp.Symbol)
		if e == nil || e.OnDepth(m.Update, dp, string(m.Seqnum)) {
			return
		}
		// A missed update: ask for a fresh snapshot, at most every few seconds per book.
		if d.cfg.ResyncDepth != nil && time.Since(d.resyncAt[dp.Symbol]) > 5*time.Second {
			d.resyncAt[dp.Symbol] = time.Now()
			d.log.Info("depth update missed, asking for a fresh snapshot", "book", dp.Symbol)
			d.cfg.ResyncDepth(dp.Symbol)
		}
		return
	}
	if m.Channel != "EBBO" || len(m.Data) == 0 {
		return
	}
	var eb tm.EBBO
	if json.Unmarshal(m.Data, &eb) != nil {
		return
	}
	if e := d.Engine(eb.Symbol); e != nil {
		e.OnEBBO(eb)
	}
}

// OnTick takes a tick from one reference source and reprices every book that blends it in.
func (d *Desk) OnTick(t reference.Tick) {
	d.mu.Lock()
	d.latest[t.Reference] = t
	var symbols []string
	for sym, db := range d.books {
		if db.blend.Has(t.Reference) {
			symbols = append(symbols, sym)
		}
	}
	d.mu.Unlock()
	for _, sym := range symbols {
		d.reprice(sym, t.Heartbeat)
	}
}

// reprice works out one book's blended reference from its sources' latest ticks, and hands it to
// the book: a price, or why there isn't one.
func (d *Desk) reprice(symbol string, heartbeat bool) {
	tok := d.tokenOf(symbol)
	d.mu.Lock()
	db := d.books[symbol]
	d.mu.Unlock()
	if db == nil {
		return
	}
	db.pricing.Lock()
	defer db.pricing.Unlock()
	now := time.Now()
	d.mu.Lock()
	tokenProblem, news := d.followTokenLocked(db, tok, now)
	cfg, latest, e, since := db.blend, d.latestLocked(db.blend), db.engine, db.since
	d.mu.Unlock()
	view := reference.Evaluate(cfg, latest, now, time.Duration(e.Params().RefStaleMs)*time.Millisecond)
	if wait := warmingUp(view, since, now); wait != "" {
		view.Mid, view.Problem = nil, wait
	}
	if tokenProblem != "" {
		view.Mid, view.Problem = nil, tokenProblem
	}

	d.mu.Lock()
	db.view = view
	news = append(news, d.autoAdjustLocked(db, cfg, view, since, now)...)
	for _, s := range view.Sources {
		mark := s.State
		if s.Action != nil && s.Action.Kind != "drift" {
			mark += " " + s.Action.Kind
		}
		if prev, ok := db.flagged[s.Ref]; ok && prev == mark {
			continue
		}
		prev := db.flagged[s.Ref]
		db.flagged[s.Ref] = mark
		switch {
		case s.State == "out" && s.Action != nil:
			news = append(news, s.Name+" left out of the reference: "+s.Action.Text)
		case s.State == "in" && strings.HasPrefix(prev, "out"):
			news = append(news, s.Name+" back in line with the other sources")
		case s.State == "watch" && s.Action != nil && s.Action.Kind != "drift":
			news = append(news, s.Name+" (watched): "+s.Action.Text)
		}
	}
	d.mu.Unlock()
	if len(news) > 0 {
		e.mu.Lock()
		for _, n := range news {
			e.eventLocked("reference", n)
		}
		e.mu.Unlock()
		for _, n := range news {
			d.log.Warn(n, "book", symbol)
		}
	}

	t, ok := view.Tick(cfg.Primary(), heartbeat)
	if !ok {
		e.OnReferenceProblem(view.Problem)
		return
	}
	e.OnReference(t)
	if d.cfg.OnReference != nil && !heartbeat {
		d.cfg.OnReference(symbol, t)
	}
}

// blendWarmup is how long after a start (or a change of sources) a book waits for every weighted
// source to report before it prices off the ones that have. The sources connect one at a time, and
// they rarely agree to the bps: a price from the first alone can sit several bps from the full
// blend, and quotes around it get picked off as the rest arrive.
const blendWarmup = 10 * time.Second

// warmingUp says why a blend with a price shouldn't be used yet ("" if it should): within
// blendWarmup of since, while a weighted source has no price at all.
func warmingUp(v reference.BlendView, since, now time.Time) string {
	if v.Mid == nil || now.Sub(since) >= blendWarmup {
		return ""
	}
	var missing []string
	for _, s := range v.Sources {
		if s.Weight > 0 && s.State == "waiting" {
			missing = append(missing, s.Name)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("waiting up to %s for %s before pricing off the rest", (blendWarmup - now.Sub(since)).Round(time.Second), strings.Join(missing, ", "))
}

// BookStatus is one book in full, with its reference blend.
func (d *Desk) BookStatus(symbol string) (Status, bool) {
	d.mu.Lock()
	db := d.books[symbol]
	d.mu.Unlock()
	if db == nil {
		return Status{}, false
	}
	s := db.engine.Status()
	d.mu.Lock()
	v, blend := db.view, db.blend
	d.mu.Unlock()
	if v.Sources == nil {
		v = reference.Evaluate(blend, nil, time.Now(), time.Second)
	}
	s.Blend = &v
	var warn string
	if s.Token, warn = d.tokenView(blend, d.tokenOf(symbol), time.Now()); warn != "" {
		s.Warnings = append(s.Warnings, warn)
	}
	return s, true
}

// OnCancelReject hands a FIX OrderCancelReject to every book; the one that sent it acts on it.
func (d *Desk) OnCancelReject(clOrdID, origClOrdID, responseTo, text string) {
	for _, e := range d.engines() {
		e.OnCancelReject(clOrdID, origClOrdID, responseTo, text)
	}
}

// OnGapFill is told when the FIX session answered a ResendRequest with a gap-fill: the exchange
// skipped the requests in that range, so every book gives up on its orders and quotes afresh.
func (d *Desk) OnGapFill(begin, next int) {
	why := fmt.Sprintf("FIX gap-filled seq %d-%d (the exchange skipped those requests)", begin, next-1)
	for _, e := range d.engines() {
		e.AbandonAll(why)
	}
}

// --- status ----------------------------------------------------------------------------------

// DeskStatus is the whole process at a glance: shared connections and balances, one line per
// book, and the books that could be added.
type DeskStatus struct {
	Mode        string `json:"mode"`
	Environment string `json:"environment"`
	Transport   string `json:"transport"`
	ClientID    string `json:"clientId"`
	// IDPrefix starts the client order id of every order the quoter places, so other tools can
	// tell its orders from the rest.
	IDPrefix       string                `json:"idPrefix"`
	StartedAt      time.Time             `json:"startedAt"`
	Connections    map[string]*ConnState `json:"connections"`
	Balances       []AssetBalance        `json:"balances"`
	BalancesReadAt *time.Time            `json:"balancesReadAt"`
	Books          []Summary             `json:"books"`
	Available      []Listing             `json:"available"`
	Warnings       []string              `json:"warnings"`
	// Totals adds every book up, per quote currency (PnL and volume can't be added across them).
	Totals []Totals `json:"totals"`
	// Trades rolls up every fill this run: edge at fill and mark-outs.
	Trades TradeSummary `json:"trades"`
	// RateLimit is the pacer shared by every book; the counts are in each book's Stats.
	RateLimit RateLimitStatus `json:"rateLimit"`
	// Fees is the account's fee rates as the exchange last returned them (GET /clients/fees), nil
	// until read; FeesError is why the last read failed.
	Fees      *ExchangeFees `json:"fees,omitempty"`
	FeesError string        `json:"feesError,omitempty"`
	// DefiQuotes is the DeFi quote budget every book's top-ups share.
	DefiQuotes DefiBudgetStatus `json:"defiQuotes"`
}

// Totals is every book on one quote currency, added up.
type Totals struct {
	Quote         string          `json:"quote"`
	Books         int             `json:"books"`
	Quoting       int             `json:"quoting"`
	RealizedPnl   decimal.Decimal `json:"realizedPnl"`
	UnrealizedPnl decimal.Decimal `json:"unrealizedPnl"`
	Fees          decimal.Decimal `json:"fees"`
	VolumeQuote   decimal.Decimal `json:"volumeQuote"`
	Orders        int             `json:"orders"`
	Stats         Stats           `json:"stats"`
}

func (d *Desk) Status() DeskStatus {
	s := DeskStatus{
		Mode: d.cfg.Mode, Environment: d.cfg.Environment, Transport: d.cfg.Transport, ClientID: d.cfg.ClientID, IDPrefix: d.cfg.IDPrefix,
		StartedAt: d.started, Connections: map[string]*ConnState{}, Books: []Summary{}, Available: []Listing{}, Warnings: []string{},
	}
	d.mu.Lock()
	for k, v := range d.conns {
		c := *v
		s.Connections[k] = &c
	}
	if d.exchangeFees != nil {
		x := *d.exchangeFees
		s.Fees = &x
	}
	s.FeesError = d.feesErr
	d.mu.Unlock()
	engines := d.engines()
	if len(engines) > 0 && engines[0].tx != nil {
		up, reason := engines[0].tx.Ready(), ""
		if !up {
			reason = engines[0].tx.Name() + " order entry not connected"
		}
		s.Connections[ConnOrders] = &ConnState{Up: up, Reason: reason}
	}
	s.Balances = d.ledger.Snapshot(d.assetNames())
	s.RateLimit = d.pacer.Status()
	s.DefiQuotes = d.defi.Status()
	s.DefiQuotes.Available = d.cfg.Defi != nil
	// Value each asset in the quote currency: the quote is 1, a base asset is priced by any book's
	// reference mid.
	prices := map[string]decimal.Decimal{}
	for _, e := range engines {
		m := e.market
		prices[m.QuoteAssetID] = decimal.NewFromInt(1)
		e.mu.Lock()
		if e.ref != nil && e.ref.Mid.IsPositive() {
			prices[m.BaseAssetID] = e.ref.Mid
		}
		e.mu.Unlock()
	}
	for i := range s.Balances {
		if px, ok := prices[s.Balances[i].AssetID]; ok {
			s.Balances[i].Price = &px
		}
	}
	sort.Slice(s.Balances, func(i, j int) bool { return s.Balances[i].Symbol < s.Balances[j].Symbol })
	if t := d.ledger.ReadAt(); !t.IsZero() {
		s.BalancesReadAt = &t
	}
	added := map[string]bool{}
	for _, e := range engines {
		s.Books = append(s.Books, e.Summary())
		added[e.market.Symbol] = true
	}
	d.catMu.RLock()
	catalog := d.catalogList
	d.catMu.RUnlock()
	for _, l := range catalog {
		if !added[l.Symbol] {
			s.Available = append(s.Available, l)
		}
	}
	s.Warnings = sharedFundsWarnings(s.Books)
	s.Totals = totals(s.Books)
	s.Trades = d.journal.Report(1).Total
	return s
}

func totals(books []Summary) []Totals {
	by := map[string]*Totals{}
	var order []string
	for _, b := range books {
		q := b.Market.QuoteSymbol
		t := by[q]
		if t == nil {
			t = &Totals{Quote: q}
			by[q] = t
			order = append(order, q)
		}
		t.Books++
		if b.State == "quoting" {
			t.Quoting++
		}
		t.RealizedPnl = t.RealizedPnl.Add(b.RealizedPnl)
		t.UnrealizedPnl = t.UnrealizedPnl.Add(b.UnrealizedPnl)
		t.Fees = t.Fees.Add(b.Fees)
		t.VolumeQuote = t.VolumeQuote.Add(b.VolumeQuote)
		t.Orders += b.Orders
		st := b.Stats
		t.Stats.Creates += st.Creates
		t.Stats.Modifies += st.Modifies
		t.Stats.Cancels += st.Cancels
		t.Stats.Rejects += st.Rejects
		t.Stats.Errors += st.Errors
		t.Stats.Fills += st.Fills
		t.Stats.Takes += st.Takes
		t.Stats.TakeFills += st.TakeFills
		t.Stats.RateLimited += st.RateLimited
		t.Stats.RateLimitPauses += st.RateLimitPauses
		t.Stats.TopUpQuotes += st.TopUpQuotes
		t.Stats.TopUps += st.TopUps
		t.Stats.ArbQuotes += st.ArbQuotes
		t.Stats.Arbs += st.Arbs
	}
	out := []Totals{}
	for _, q := range order {
		out = append(out, *by[q])
	}
	return out
}

// sharedFundsWarnings flags running books that draw on the same asset with no allocation between
// them. Nothing goes wrong at the exchange (the ledger hands each unit out once), but whichever
// book asks first can take all of it.
func sharedFundsWarnings(books []Summary) []string {
	type use struct {
		uncapped, total []string
		field           string
	}
	uses := map[string]*use{}
	add := func(asset, symbol string, capped bool, field string) {
		u := uses[asset]
		if u == nil {
			u = &use{field: field}
			uses[asset] = u
		}
		u.total = append(u.total, symbol)
		if !capped {
			u.uncapped = append(u.uncapped, symbol)
		}
	}
	for _, b := range books {
		if !b.Enabled {
			continue
		}
		add(b.Market.QuoteSymbol, b.Market.Symbol, b.MaxQuoteAlloc.IsPositive(), "maxQuoteAlloc")
		add(b.Market.BaseSymbol, b.Market.Symbol, b.BaseCapped, "maxBaseAlloc")
	}
	out := []string{}
	var assets []string
	for a := range uses {
		assets = append(assets, a)
	}
	sort.Strings(assets)
	for _, a := range assets {
		u := uses[a]
		if len(u.total) > 1 && len(u.uncapped) > 0 {
			out = append(out, fmt.Sprintf("%s all draw on %s, and %s has no %s, so whichever book asks first can take all of it; give each book an allocation", strings.Join(u.total, ", "), a, strings.Join(u.uncapped, ", "), u.field))
		}
	}
	return out
}

// catalogEvery is how often the books on offer are re-read; catalogRetry is how soon after a
// failed read.
const (
	catalogEvery = 5 * time.Minute
	catalogRetry = time.Minute
)

// setCatalog replaces the books on offer. A book already added keeps its listing even if the
// exchange stops listing it, so it can still be managed and removed.
func (d *Desk) setCatalog(listings []Listing) {
	added := map[string]bool{}
	for _, e := range d.engines() {
		added[e.market.Symbol] = true
	}
	d.catMu.Lock()
	defer d.catMu.Unlock()
	next := make(map[string]Listing, len(listings))
	list := make([]Listing, 0, len(listings))
	for _, l := range listings {
		if l.Token == nil {
			l.Token = d.catalog[l.Symbol].Token // the asset catalog may just have been out of reach
		}
		next[l.Symbol] = l
		list = append(list, l)
		d.names[l.BaseAssetID] = l.BaseSymbol
		d.names[l.QuoteAssetID] = l.QuoteSymbol
		if IsUSD(l.QuoteSymbol) {
			d.ledger.SetFeeAsset(l.QuoteAssetID)
		}
	}
	for sym, l := range d.catalog {
		if _, ok := next[sym]; !ok && added[sym] {
			next[sym] = l
		}
	}
	d.catalog, d.catalogList = next, list
}

// listing is the book on offer under symbol.
func (d *Desk) listing(symbol string) (Listing, bool) {
	d.catMu.RLock()
	defer d.catMu.RUnlock()
	l, ok := d.catalog[symbol]
	return l, ok
}

// listingOrRefresh is listing, re-reading the catalog first if symbol isn't in it: a book the
// exchange has just listed can be added straight away.
func (d *Desk) listingOrRefresh(ctx context.Context, symbol string) (Listing, bool) {
	if l, ok := d.listing(symbol); ok || d.cfg.RefreshCatalog == nil {
		return l, ok
	}
	d.refreshCatalog(ctx)
	return d.listing(symbol)
}

// assetNames is a copy of asset id -> symbol.
func (d *Desk) assetNames() map[string]string {
	d.catMu.RLock()
	defer d.catMu.RUnlock()
	return maps.Clone(d.names)
}

// maybeRefreshCatalog re-reads the books on offer when it's due.
func (d *Desk) maybeRefreshCatalog(ctx context.Context) {
	if d.cfg.RefreshCatalog == nil || time.Now().Before(d.catalogDue) {
		return
	}
	d.catalogDue = time.Now().Add(catalogRetry)
	if d.refreshCatalog(ctx) {
		d.catalogDue = time.Now().Add(catalogEvery)
	}
}

// refreshCatalog reads the books on offer and logs any new ones. It reports whether the read worked.
func (d *Desk) refreshCatalog(ctx context.Context) bool {
	listings, err := d.cfg.RefreshCatalog(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.log.Warn("re-reading the books on offer failed; keeping the last list", "err", err)
		}
		return false
	}
	var added []string
	for _, l := range listings {
		if _, ok := d.listing(l.Symbol); !ok {
			added = append(added, l.Symbol)
		}
	}
	d.setCatalog(listings)
	if len(added) > 0 {
		d.log.Info("new books on offer", "books", strings.Join(added, ", "))
	}
	return true
}

// autoAdjustLocked moves a book's auto-adjusting multipliers toward its other sources (see
// reference.AutoAdjust), unless the blend changed since this view was made. It returns an event
// for each multiplier that has moved autoLogBps since the events last said. d.mu is held.
func (d *Desk) autoAdjustLocked(db *deskBook, cfg reference.BlendConfig, view reference.BlendView, since, now time.Time) []string {
	if !db.since.Equal(since) {
		return nil
	}
	if db.autoAt.IsZero() {
		db.autoAt = now
		return nil
	}
	next, moved := reference.AutoAdjust(cfg, view, now.Sub(db.autoAt))
	db.autoAt = now
	if !moved {
		return nil
	}
	db.blend.Sources, db.autoDirty = next.Sources, true // the token multiplier may have moved meanwhile
	if db.autoLogged == nil {
		db.autoLogged = map[string]decimal.Decimal{}
	}
	var news []string
	for i, s := range next.Sources {
		if !s.AutoMultiplier {
			continue
		}
		was, ok := db.autoLogged[s.Ref]
		if !ok {
			was = cfg.Sources[i].Multiplier
			db.autoLogged[s.Ref] = was
		}
		if was.IsPositive() && s.Multiplier.Div(was).Sub(decimal.NewFromInt(1)).Abs().Mul(tenK).InexactFloat64() >= autoLogBps {
			news = append(news, fmt.Sprintf("%s multiplier auto-adjusted %s → %s, following the other sources", reference.Describe(s.Ref), was.Round(6), s.Multiplier.Round(6)))
			db.autoLogged[s.Ref] = s.Multiplier
		}
	}
	return news
}

const (
	autoLogBps    = 10               // an auto-adjusted multiplier gets an event each time it moves this much
	autoSaveEvery = 30 * time.Second // how often auto-adjusted multipliers are written to the books file
)

// saveAutoAdjusted writes the books when an auto-adjusting multiplier has moved, and keeps each
// engine's copy of its blend in step.
func (d *Desk) saveAutoAdjusted() {
	d.mu.Lock()
	type upd struct {
		e   *Engine
		cfg reference.BlendConfig
	}
	var ups []upd
	for _, db := range d.books {
		if db.autoDirty {
			db.autoDirty = false
			ups = append(ups, upd{db.engine, db.blend})
		}
	}
	d.mu.Unlock()
	if len(ups) == 0 {
		return
	}
	for _, u := range ups {
		u.e.mu.Lock()
		u.e.market.Blend = u.cfg
		u.e.mu.Unlock()
	}
	d.save()
}
