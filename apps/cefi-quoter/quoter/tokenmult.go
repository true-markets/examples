package quoter

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
)

// Following a token's share multiplier. The reference sources price one share; the book trades one
// token, and its contract says how many shares that is (reference/tokenmult.go). A book on auto
// takes its token multiplier from there: read every minute, with a scheduled change taking effect
// at its time.
//
//   - A book whose multiplier has never been read doesn't quote: 1 is a guess, and the wrong one
//     after the first dividend.
//   - When reads fail after that, it keeps the last one, and says so.
//   - A change past tokenJumpBps is a split or a mistake, not a dividend, and the sources may not
//     have caught up with it. The book stops pricing until a person saves its reference again.

const (
	tokenEvery    = time.Minute
	tokenStale    = 10 * time.Minute // unread for this long gets a warning
	tokenJumpBps  = 500.0
	tokenDriftBps = 1.0 // a multiplier set by hand this far from the contract's gets a warning
)

// TokenView is a book's token multiplier next to what the token's contract says.
type TokenView struct {
	Chain   string `json:"chain"`
	Address string `json:"address"`
	// Auto: the book follows the contract.
	Auto bool `json:"auto"`
	// OnChain is the contract's multiplier now, nil until it's been read. ChangedAt is when it last
	// changed, as far as the contract says.
	OnChain   *decimal.Decimal `json:"onChain"`
	ReadAt    *time.Time       `json:"readAt"`
	ChangedAt *time.Time       `json:"changedAt,omitempty"`
	// Next is a change scheduled for NextAt.
	Next   *decimal.Decimal `json:"next,omitempty"`
	NextAt *time.Time       `json:"nextAt,omitempty"`
}

// followsToken says whether a book takes its multiplier from the contract. One that has never been
// asked does if it's still on the default of 1: anything else was set by hand.
func followsToken(c reference.BlendConfig) bool {
	if c.AutoTokenMultiplier != nil {
		return *c.AutoTokenMultiplier
	}
	return c.TokenMultiplier.Equal(decimal.NewFromInt(1))
}

func multGapBps(a, b decimal.Decimal) float64 {
	if !b.IsPositive() {
		return 0
	}
	return a.Div(b).Sub(decimal.NewFromInt(1)).Abs().Mul(tenK).InexactFloat64()
}

// tokenOf is the contract a book's multiplier can be read from: nil for a book on something else,
// or with reading turned off.
func (d *Desk) tokenOf(symbol string) *TokenContract {
	if d.cfg.ReadTokenMultipliers == nil {
		return nil
	}
	l, _ := d.listing(symbol)
	return l.Token
}

// followTokenLocked brings a book's token multiplier up to date with the contract. It returns why
// the book can't be priced ("" if it can), and an event for a change. d.mu is held.
func (d *Desk) followTokenLocked(db *deskBook, tok *TokenContract, now time.Time) (problem string, news []string) {
	if tok == nil {
		return "", nil
	}
	follows := followsToken(db.blend)
	read, ok := d.tokens[tok.Address]
	if !ok {
		// The last run's reading is good enough if this run can't get one soon.
		if follows && (db.blend.TokenMultiplierAt == nil || now.Sub(db.since) < blendWarmup) {
			return "waiting to read how many shares one token is worth from its contract", nil
		}
		return "", nil
	}
	if db.blend.AutoTokenMultiplier == nil {
		db.blend.AutoTokenMultiplier, db.autoDirty = &follows, true
	}
	if !follows {
		return "", nil
	}
	was, m := db.blend.TokenMultiplier, read.At(now)
	if !db.tokenAccepted && multGapBps(m, was) > tokenJumpBps {
		return fmt.Sprintf("the token's share multiplier went from %s to %s: a split or other corporate action. Check the sources reflect it, then save the book's reference to go on", was, m), nil
	}
	db.tokenAccepted = false
	if m.Equal(was) && db.blend.TokenMultiplierAt != nil {
		return "", nil
	}
	at := read.ReadAt
	db.blend.TokenMultiplier, db.blend.TokenMultiplierAt, db.autoDirty = m, &at, true
	if !m.Equal(was) {
		news = append(news, fmt.Sprintf("token multiplier %s → %s shares, read from the token's contract", was, m))
	}
	return "", news
}

// tokenView is what the screen shows for a book's multiplier, and any warning about it.
func (d *Desk) tokenView(c reference.BlendConfig, tok *TokenContract, now time.Time) (*TokenView, string) {
	if tok == nil {
		return nil, ""
	}
	d.mu.Lock()
	read, ok := d.tokens[tok.Address]
	d.mu.Unlock()
	v := &TokenView{Chain: tok.Chain, Address: tok.Address, Auto: followsToken(c)}
	if !ok {
		if v.Auto && c.TokenMultiplierAt != nil {
			return v, fmt.Sprintf("the token's share multiplier can't be read from its contract; using %s from %s", c.TokenMultiplier, c.TokenMultiplierAt.Local().Format("Jan 2 15:04"))
		}
		return v, ""
	}
	m, at := read.At(now), read.ReadAt
	v.OnChain, v.ReadAt = &m, &at
	switch {
	case read.Pending(now):
		next, when := read.Next, read.EffectiveAt
		v.Next, v.NextAt = &next, &when
	case !read.EffectiveAt.IsZero():
		when := read.EffectiveAt
		v.ChangedAt = &when
	}
	switch gap := multGapBps(c.TokenMultiplier, m); {
	case !v.Auto && gap >= tokenDriftBps:
		return v, fmt.Sprintf("the token multiplier is set to %s but the token's contract says %s shares, so the fair value is %.0f bps off; turn on auto in the book's reference to follow it", c.TokenMultiplier, m, gap)
	case v.Auto && now.Sub(at) > tokenStale:
		return v, fmt.Sprintf("the token's share multiplier hasn't been read from its contract since %s; using %s", at.Local().Format("Jan 2 15:04"), m)
	}
	return v, ""
}

// runTokenMultipliers reads the multipliers every minute, and straight away when a book is added
// or its reference changes. On its own, so a slow chain holds up nothing else.
func (d *Desk) runTokenMultipliers(ctx context.Context) {
	if d.cfg.ReadTokenMultipliers == nil {
		return
	}
	tick := time.NewTicker(tokenEvery)
	defer tick.Stop()
	failing := false
	for {
		err := d.readTokens(ctx, d.bookTokens())
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil && !failing:
			d.log.Warn("reading token share multipliers failed; keeping the last ones", "err", err)
		case err == nil && failing:
			d.log.Info("token share multipliers read again")
		}
		failing = err != nil
		for sym := range d.bookTokens() {
			d.reprice(sym, false)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-d.tokenKick:
		}
	}
}

// bookTokens is each added book's token contract, for the books that have one.
func (d *Desk) bookTokens() map[string]*TokenContract {
	out := map[string]*TokenContract{}
	for _, e := range d.engines() {
		if t := d.tokenOf(e.market.Symbol); t != nil {
			out[e.market.Symbol] = t
		}
	}
	return out
}

func (d *Desk) readTokens(ctx context.Context, toks map[string]*TokenContract) error {
	var addrs []string
	for _, t := range toks {
		addrs = append(addrs, t.Address)
	}
	slices.Sort(addrs)
	addrs = slices.Compact(addrs)
	if len(addrs) == 0 {
		return nil
	}
	got, err := d.cfg.ReadTokenMultipliers(ctx, addrs)
	d.mu.Lock()
	maps.Copy(d.tokens, got)
	d.mu.Unlock()
	return err
}

// kickTokens asks for a read now rather than at the next minute.
func (d *Desk) kickTokens() {
	select {
	case d.tokenKick <- struct{}{}:
	default:
	}
}

// previewToken fills in a reference being tried out with the contract's multiplier, if it's on
// auto. The contract is read if it hasn't been: the book may not be added yet.
func (d *Desk) previewToken(ctx context.Context, symbol string, cfg *reference.BlendConfig) (*TokenView, string) {
	tok := d.tokenOf(symbol)
	if tok == nil {
		return nil, ""
	}
	d.mu.Lock()
	_, ok := d.tokens[tok.Address]
	d.mu.Unlock()
	if !ok {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_ = d.readTokens(ctx, map[string]*TokenContract{symbol: tok}) // the view says it's unread
	}
	v, warn := d.tokenView(*cfg, tok, time.Now())
	if v.Auto {
		if v.OnChain == nil {
			return v, "the token's share multiplier can't be read from its contract just now; the book won't quote on auto until it has been"
		}
		cfg.TokenMultiplier = *v.OnChain
	}
	return v, warn
}
