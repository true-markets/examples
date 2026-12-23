package quoter

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/true-markets/examples/apps/cefi-quoter/reference"
)

// fakeChain is a token contract whose multiplier a test sets.
type fakeChain struct {
	mu sync.Mutex
	m  *reference.TokenMultiplier // nil: can't be reached
}

func (c *fakeChain) set(mult string) {
	c.mu.Lock()
	c.m = &reference.TokenMultiplier{Current: d(mult)}
	c.mu.Unlock()
}

func (c *fakeChain) read(_ context.Context, addrs []string) (map[string]reference.TokenMultiplier, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		return nil, errors.New("chain down")
	}
	out := map[string]reference.TokenMultiplier{}
	for _, a := range addrs {
		m := *c.m
		m.ReadAt = time.Now()
		out[a] = m
	}
	return out, nil
}

// tokenDesk offers BTC-USDC as a token with a contract, and ETH-USDC as a plain asset.
func tokenDesk(t *testing.T, chain *fakeChain) *Desk {
	t.Helper()
	fx := newFake(map[string]string{"btc": "1", "usdc": "100000"})
	catalog := append([]Listing(nil), testCatalog...)
	catalog[0].Token = &TokenContract{Chain: "robinhood", Address: "0xspy"}
	desk := NewDesk(DeskConfig{
		Mode: "paper", Environment: "test", IDPrefix: "cq", Defaults: testParams(), Catalog: catalog,
		Venue: fx, NewTransport: fx.transport, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ReadTokenMultipliers: chain.read,
	})
	fx.desk = desk
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go desk.Run(ctx)
	for _, c := range []string{ConnDropCopy, ConnMarket, ConnReference} {
		desk.SetConn(c, true, "")
	}
	return desk
}

func addToken(t *testing.T, desk *Desk, blend *reference.BlendConfig) {
	t.Helper()
	p := testParams()
	if _, err := desk.Add(context.Background(), "BTC-USDC", blend, &p, false); err != nil {
		t.Fatal(err)
	}
}

func fairIs(desk *Desk, want string) func() bool {
	return func() bool {
		tick(desk, "BTC-USD", "700")
		s, _ := desk.BookStatus("BTC-USDC")
		return s.Blend.Mid != nil && s.Blend.Mid.Equal(d(want))
	}
}

func problemIs(desk *Desk, want string) func() bool {
	return func() bool {
		tick(desk, "BTC-USD", "700")
		s, _ := desk.BookStatus("BTC-USDC")
		return s.Blend.Mid == nil && strings.Contains(s.Blend.Problem, want)
	}
}

func hasWarning(s Status, want string) bool {
	for _, w := range s.Warnings {
		if strings.Contains(w, want) {
			return true
		}
	}
	return false
}

// A book left on 1 takes its multiplier from the contract, waits until there is one rather than
// price on a guess, and follows it. A split-sized change stops it until a person saves the reference.
func TestTokenMultiplierFollowsTheContract(t *testing.T) {
	chain := &fakeChain{}
	desk := tokenDesk(t, chain)
	saved := reference.Single("BTC-USD")
	saved.TokenMultiplier = d("1") // as every book was saved before this
	addToken(t, desk, &saved)
	waitFor(t, "waiting for the contract", problemIs(desk, "waiting to read"))
	chain.set("1.004")
	desk.kickTokens()
	waitFor(t, "following", fairIs(desk, "702.8"))
	waitFor(t, "its event", func() bool { // logged just after the price moves
		s, _ := desk.BookStatus("BTC-USDC")
		return hasEvent(s, "token multiplier 1 → 1.004")
	})
	if s, _ := desk.BookStatus("BTC-USDC"); s.Token == nil || !s.Token.Auto || !s.Token.OnChain.Equal(d("1.004")) {
		t.Fatalf("token %+v", s.Token)
	}
	chain.set("1.0065")
	desk.kickTokens()
	waitFor(t, "a dividend", fairIs(desk, "704.55"))

	chain.set("10.065")
	desk.kickTokens()
	waitFor(t, "held on a split", problemIs(desk, "corporate action"))
	desk.mu.Lock()
	cfg := desk.books["BTC-USDC"].blend
	desk.mu.Unlock()
	if !cfg.TokenMultiplier.Equal(d("1.0065")) {
		t.Fatalf("took the split: %s", cfg.TokenMultiplier)
	}
	cfg.AutoTokenMultiplier = nil // an older console doesn't send it: still following
	if _, err := desk.SetBlend(context.Background(), "BTC-USDC", cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "accepted", fairIs(desk, "7045.5"))
}

func hasEvent(s Status, want string) bool {
	for _, ev := range s.Events {
		if strings.Contains(ev.Message, want) {
			return true
		}
	}
	return false
}

// With the contract out of reach, a multiplier read by an earlier run is used, and said to be old.
func TestTokenMultiplierKeepsTheLastRead(t *testing.T) {
	desk := tokenDesk(t, &fakeChain{})
	on, at := true, time.Now().Add(-time.Hour)
	saved := reference.Single("BTC-USD")
	saved.TokenMultiplier, saved.AutoTokenMultiplier, saved.TokenMultiplierAt = d("1.004"), &on, &at
	addToken(t, desk, &saved)
	if !problemIs(desk, "waiting to read")() {
		t.Fatal("didn't give the contract a moment first")
	}
	desk.mu.Lock()
	desk.books["BTC-USDC"].since = time.Now().Add(-blendWarmup)
	desk.mu.Unlock()
	if !fairIs(desk, "702.8")() {
		t.Fatal("the last read wasn't used")
	}
	if s, _ := desk.BookStatus("BTC-USDC"); !hasWarning(s, "can't be read") {
		t.Fatalf("warnings %v", s.Warnings)
	}
}

// A multiplier set by hand is left alone, with a warning when the contract disagrees. An asset
// without a contract has none of this.
func TestTokenMultiplierSetByHand(t *testing.T) {
	chain := &fakeChain{}
	chain.set("1.004")
	desk := tokenDesk(t, chain)
	saved := reference.Single("BTC-USD")
	saved.TokenMultiplier = d("1.002")
	addToken(t, desk, &saved)
	waitFor(t, "fixed", fairIs(desk, "701.4"))
	waitFor(t, "warning", func() bool {
		s, _ := desk.BookStatus("BTC-USDC")
		return hasWarning(s, "20 bps off") && !s.Token.Auto
	})
	off, one := false, reference.Single("BTC-USD")
	one.AutoTokenMultiplier = &off
	if _, err := desk.SetBlend(context.Background(), "BTC-USDC", one); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto turned off on 1", fairIs(desk, "700"))

	addBook(t, desk, "ETH-USDC", testParams())
	tick(desk, "ETH-USD", "3000")
	if s, _ := desk.BookStatus("ETH-USDC"); s.Token != nil || !s.Blend.Mid.Equal(d("3000")) {
		t.Fatalf("a plain asset: token %+v mid %s", s.Token, s.Blend.Mid)
	}
}

// Trying out a reference for a book that isn't added yet reads the contract and prices with it.
func TestPreviewReadsTheTokenMultiplier(t *testing.T) {
	chain := &fakeChain{}
	desk := tokenDesk(t, chain)
	tick(desk, "BTC-USD", "700")
	pv, err := desk.Preview(context.Background(), "BTC-USDC", reference.Single("BTC-USD"))
	if err != nil || pv.Token == nil || pv.Token.OnChain != nil || !strings.Contains(strings.Join(pv.Warnings, " "), "won't quote on auto") {
		t.Fatalf("chain down: %+v %v", pv, err)
	}
	chain.set("1.004")
	if pv, err = desk.Preview(context.Background(), "BTC-USDC", reference.Single("BTC-USD")); err != nil || !pv.Token.Auto {
		t.Fatalf("%+v %v", pv, err)
	}
	tick(desk, "BTC-USD", "700")
	if pv, _ = desk.Preview(context.Background(), "BTC-USDC", reference.Single("BTC-USD")); pv.Blend.Mid == nil || !pv.Blend.Mid.Equal(d("702.8")) {
		t.Fatalf("blend %+v", pv.Blend)
	}
}
