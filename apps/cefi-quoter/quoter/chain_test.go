package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

// periodJSON is one instrument as the exchange sends it, on REST and on the INSTRUMENT channel.
func periodJSON(symbol, id, status, strike, outcome string, open time.Time) string {
	return fmt.Sprintf(`{"id": %q, "status": %q,
		"info": {"symbol": %q, "base_asset_id": "y%s", "quote_asset_id": "usdc"},
		"listing": {"type": "OUTCOME", "resolver_kind": "PRICE_INDEX", "resolution_mode": "UPDOWN"},
		"predicate": {"strike": %q, "open_time": "%d"},
		"terms": {"expiry_time": "%d", "no_asset_id": "n%s", "resolver_id": "77"},
		"resolution": {"outcome": %q}}`,
		id, status, symbol, id, strike, open.UnixNano(), open.Add(5*time.Minute).UnixNano(), id, outcome)
}

func instrument(t *testing.T, raw string) tm.Instrument {
	t.Helper()
	var inst tm.Instrument
	if err := json.Unmarshal([]byte(raw), &inst); err != nil {
		t.Fatal(err)
	}
	return inst
}

type chainDesk struct {
	*Desk
	mu      sync.Mutex
	listed  []tm.Instrument
	reads   int
	onChain int
	saved   map[string]ChainConfig
}

func newChainDesk(t *testing.T, listed ...string) *chainDesk {
	t.Helper()
	cd := &chainDesk{}
	for _, raw := range listed {
		cd.listed = append(cd.listed, instrument(t, raw))
	}
	cd.Desk = NewDesk(DeskConfig{
		Mode: "live", Environment: "uat", Defaults: testParams(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Instruments: func(context.Context) ([]tm.Instrument, error) {
			cd.mu.Lock()
			defer cd.mu.Unlock()
			cd.reads++
			return append([]tm.Instrument(nil), cd.listed...), nil
		},
		OnChain: func() { cd.onChain++ },
		Save: func(_ map[string]BookConfig, c map[string]ChainConfig, _ Settings) error {
			cd.saved = c
			return nil
		},
	})
	return cd
}

// push sends an instrument update the way the market feed delivers it.
func (cd *chainDesk) push(raw string) {
	cd.OnMarket(tm.Message{Channel: "INSTRUMENT", Update: "UPDATE", Data: json.RawMessage(raw)})
}

func (cd *chainDesk) periods(t *testing.T, chain string) map[string]Period {
	t.Helper()
	for _, c := range cd.Chains() {
		if c.Name == chain {
			out := map[string]Period{}
			for _, p := range c.Periods {
				out[p.Symbol] = p
			}
			return out
		}
	}
	t.Fatalf("%s isn't followed", chain)
	return nil
}

// A chain's period goes through its whole life: listed before the pre-open, its opening auction,
// the strike set at the open, the verdict, and dropped once paid. Instruments of other chains and
// spot books never show up in it.
func TestChainFollowsAPeriodThroughItsLife(t *testing.T) {
	open := time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC)
	const sym = "BTC-UD5M-2612102100"
	spot := `{"id": "1", "status": "ACTIVE", "info": {"symbol": "BTC-UD5M-X", "base_asset_id": "btc", "quote_asset_id": "usdc"}}`
	cd := newChainDesk(t, spot, periodJSON(sym, "10", "INITIALIZED", "0", "INVALID", open))
	ctx := context.Background()

	for _, bad := range []string{"", "btc-ud5m", "BTC", "BTC-UD5M-2612102100", "<script>"} {
		if err := cd.AddChain(ctx, bad); err == nil || !strings.Contains(err.Error(), "isn't a chain name") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if err := cd.AddChain(ctx, "ETH-UD5M"); err == nil || !strings.Contains(err.Error(), "no period listed") {
		t.Fatalf("a chain with nothing listed: %v", err)
	}
	if err := cd.AddChain(ctx, "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	if err := cd.AddChain(ctx, "BTC-UD5M"); err != nil {
		t.Fatalf("adding a chain again: %v", err)
	}
	if cd.onChain != 1 {
		t.Fatalf("INSTRUMENT subscribed %d times, want once", cd.onChain)
	}
	if _, ok := cd.saved["BTC-UD5M"]; !ok || len(cd.saved) != 1 {
		t.Fatalf("saved %v", cd.saved)
	}
	p := cd.periods(t, "BTC-UD5M")
	if len(p) != 1 || p[sym].State != "INITIALIZED" || p[sym].Strike != nil || !p[sym].OpenTime.Equal(open) ||
		!p[sym].ExpiryTime.Equal(open.Add(5*time.Minute)) || p[sym].NoAssetID != "n10" || p[sym].YesAssetID != "y10" || p[sym].ObservableID != "77" || p[sym].Outcome != "" {
		t.Fatalf("listed: %+v", p)
	}

	cd.push(periodJSON(sym, "10", "OPENING", "0", "INVALID", open))
	cd.push(periodJSON("ETH-UD5M-2612102100", "20", "OPENING", "0", "INVALID", open)) // not followed
	cd.push(`{"id": "1", "status": "HALTED", "info": {"symbol": "BTC-UD5M-X"}}`)      // spot
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 1 || p[sym].State != "OPENING" {
		t.Fatalf("opening: %+v", p)
	}
	cd.push(periodJSON(sym, "10", "ACTIVE", "92011.25", "INVALID", open))
	if p := cd.periods(t, "BTC-UD5M"); p[sym].State != "ACTIVE" || p[sym].Strike == nil || p[sym].Strike.String() != "92011.25" {
		t.Fatalf("active: %+v", p[sym])
	}
	// The next period is listed while this one trades; an array of updates is read too.
	next := "BTC-UD5M-2612102105"
	cd.push("[" + periodJSON(next, "11", "INITIALIZED", "0", "INVALID", open.Add(5*time.Minute)) + "]")
	cd.push(periodJSON(sym, "10", "RESOLVED", "92011.25", "YES", open))
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 2 || p[sym].Outcome != "YES" || p[next].State != "INITIALIZED" {
		t.Fatalf("resolved: %+v", p)
	}
	cd.push(periodJSON(sym, "10", "SETTLED", "92011.25", "YES", open))
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 1 || p[next].Symbol != next {
		t.Fatalf("settled: %+v", p)
	}

	if err := cd.RemoveChain("BTC-UD5M"); err != nil || len(cd.Chains()) != 0 || len(cd.saved) != 0 {
		t.Fatalf("remove: %v %v %v", err, cd.Chains(), cd.saved)
	}
	if err := cd.RemoveChain("BTC-UD5M"); err == nil {
		t.Fatal("removed a chain twice")
	}
}

// A chain rolls a new period every five minutes for hours; the live periods stay a handful, not a
// growing list, whether the feed delivers every update or a read of the instruments catches up.
func TestChainStaysFlatAsPeriodsRoll(t *testing.T) {
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	period := func(i int, status string) string {
		open := start.Add(time.Duration(i) * 5 * time.Minute)
		return periodJSON("BTC-UD5M-"+open.Format("0601021504"), fmt.Sprint(100+i), status, "90000", "", open)
	}
	cd := newChainDesk(t, period(0, "OPENING"))
	if err := cd.AddChain(context.Background(), "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 36; i++ { // three hours
		cd.push(period(i, "INITIALIZED"))
		cd.push(period(i-1, "ACTIVE"))
		cd.push(period(i-1, "RESOLVED"))
		if i >= 2 {
			cd.push(period(i-2, "SETTLED"))
		}
		if n := len(cd.periods(t, "BTC-UD5M")); n > 3 {
			t.Fatalf("after %d periods, %d are live", i, n)
		}
	}
	// A settle the feed missed is dropped at the next read, when the exchange no longer lists it.
	cd.mu.Lock()
	cd.listed = []tm.Instrument{instrument(t, period(35, "INITIALIZED"))}
	cd.mu.Unlock()
	cd.readPeriodsSoon()
	cd.maybeReadPeriods(context.Background())
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 1 {
		t.Fatalf("after a read: %+v", p)
	}
}

// A chain saved by the last run comes back even with no period listed (the chain is paused), and
// fills in from the next read of the instruments, as after the market feed reconnects.
func TestRestoredChainFillsInFromTheNextRead(t *testing.T) {
	cd := newChainDesk(t)
	if err := cd.RestoreChain("BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	cd.maybeReadPeriods(context.Background())
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 0 || cd.reads != 1 {
		t.Fatalf("paused chain: %+v, %d reads", p, cd.reads)
	}
	cd.maybeReadPeriods(context.Background()) // not due again yet
	if cd.reads != 1 {
		t.Fatalf("read again before due: %d", cd.reads)
	}
	cd.mu.Lock()
	cd.listed = []tm.Instrument{instrument(t, periodJSON("BTC-UD5M-2612102100", "10", "OPENING", "0", "", time.Now()))}
	cd.mu.Unlock()
	cd.SetConn(ConnMarket, true, "")
	cd.maybeReadPeriods(context.Background())
	if p := cd.periods(t, "BTC-UD5M"); len(p) != 1 || cd.reads != 2 {
		t.Fatalf("after reconnect: %+v, %d reads", p, cd.reads)
	}

	paper := NewDesk(DeskConfig{Mode: "paper", Environment: "paper", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := paper.RestoreChain("BTC-UD5M"); err == nil {
		t.Fatal("paper mode followed a chain")
	}
}

// TestChainFollowsRecordedFrames replays the INSTRUMENT frames the exchange sent for one real
// period (local stack, 2026-12-10): listed, opening, active, resolved YES, settled.
func TestChainFollowsRecordedFrames(t *testing.T) {
	raw, err := os.ReadFile("testdata/updown_period_frames.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	cd := newChainDesk(t, periodJSON("BTC-UD5M-2612102140", "1", "DISABLED", "0", "INVALID", time.Unix(1796938800, 0)))
	if err := cd.AddChain(context.Background(), "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	const sym = "BTC-UD5M-2612102145"
	var states []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m tm.Message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		cd.OnMarket(m)
		p, ok := cd.periods(t, "BTC-UD5M")[sym]
		if !ok {
			states = append(states, "dropped")
			continue
		}
		states = append(states, p.State)
		if p.State == "ACTIVE" && (p.Strike == nil || p.Strike.IsZero() || p.ObservableID == "" || p.NoAssetID == "") {
			t.Fatalf("active period is missing its terms: %+v", p)
		}
		if p.State == "RESOLVED" && p.Outcome != "YES" {
			t.Fatalf("resolved outcome = %q, want YES", p.Outcome)
		}
		if p.State != "RESOLVED" && p.Outcome != "" {
			t.Fatalf("%s period has outcome %q before it resolved", p.State, p.Outcome)
		}
	}
	if got, want := strings.Join(states, ","), "DISABLED,OPENING,ACTIVE,RESOLVED,dropped"; got != want {
		t.Fatalf("states = %s, want %s", got, want)
	}
}
