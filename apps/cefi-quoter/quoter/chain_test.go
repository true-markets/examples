package quoter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/reference"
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
	return newChainDeskLogging(t, "", listed...)
}

// newChainDeskLogging is newChainDesk with a calibration log.
func newChainDeskLogging(t *testing.T, calibration string, listed ...string) *chainDesk {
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
		OnChain:         func() { cd.onChain++ },
		CalibrationFile: calibration,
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
	if err := cd.RestoreChain("BTC-UD5M", ChainConfig{}); err != nil {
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
	if err := paper.RestoreChain("BTC-UD5M", ChainConfig{}); err == nil {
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

// pricedDesk follows BTC-UD5M with one active period, opened two minutes ago at a strike of
// 100,000, with the reference and the exchange's index both at 100,100.
func pricedDesk(t *testing.T, calibration string) (*chainDesk, time.Time) {
	t.Helper()
	open := time.Now().Add(-2 * time.Minute)
	cd := newChainDeskLogging(t, calibration, periodJSON("BTC-UD5M-2612102200", "1", "ACTIVE", "100000", "INVALID", open))
	if err := cd.AddChain(context.Background(), "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	cd.tick(100_100)
	cd.index("ACTIVE", 100_100)
	return cd, open
}

func (cd *chainDesk) tick(mid float64) {
	now := time.Now()
	m := decimal.NewFromFloat(mid)
	cd.OnTick(reference.Tick{Reference: "BTC-USD", Mid: m, Bid: m, Ask: m, Time: now, Seen: now})
}

func (cd *chainDesk) index(state string, last float64) { cd.indexAt(state, last, time.Now()) }

// indexAt sends the one-second bar ending at end.
func (cd *chainDesk) indexAt(state string, last float64, now time.Time) {
	l := strconv.FormatFloat(last, 'f', -1, 64)
	cd.OnMarket(tm.Message{Channel: "INDEX", Update: "UPDATE", Data: json.RawMessage(fmt.Sprintf(
		`{"observable_id": "77", "interval_start": "%d", "interval_end": "%d", "last": %q, "twap": %q, "settlement_value": "0", "state": %q}`,
		now.Add(-time.Second).UnixNano(), now.UnixNano(), l, l, state))})
}

func (cd *chainDesk) price(t *testing.T) PeriodPrice {
	t.Helper()
	c, ok := cd.Chain("BTC-UD5M")
	if !ok || len(c.Periods) != 1 || c.Periods[0].Price == nil {
		t.Fatalf("no priced period: %+v", c)
	}
	return *c.Periods[0].Price
}

func TestChainPricesAnActivePeriod(t *testing.T) {
	cd, _ := pricedDesk(t, "")
	pr := cd.price(t)
	if pr.Problem != "" || pr.Fair == nil {
		t.Fatalf("not priced: %+v", pr)
	}
	// 100 points above the strike with three minutes to go at the 20% floor (≈1.1 points per √s):
	// sd ≈ 1.1·√(180−40) ≈ 13, so YES is all but certain, and the ladder runs out at the top.
	if *pr.Fair < 0.99 || *pr.S != 100_100 || *pr.K != 100_000 || math.Abs(pr.TauSecs-180) > 2 || math.Abs(pr.VolPct-20) > 1e-9 {
		t.Fatalf("%+v fair %v", pr, *pr.Fair)
	}
	if len(pr.Asks) != 0 || len(pr.Bids) == 0 {
		t.Fatalf("ladder bids %v asks %v", pr.Bids, pr.Asks)
	}
	// Level with the strike it's a coin flip, with a full ladder each side.
	cd.tick(100_000)
	cd.index("ACTIVE", 100_000)
	pr = cd.price(t)
	if math.Abs(*pr.Fair-0.5) > 0.05 || len(pr.Bids) != 3 || len(pr.Asks) != 3 {
		t.Fatalf("at the strike: fair %v, %+v", *pr.Fair, pr)
	}
}

func TestChainWontPriceOnABadFeed(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		spoil      func(cd *chainDesk)
	}{
		{"index stale", "index feed is stale", func(cd *chainDesk) { cd.index("STALE", 0) }},
		{"index silent", "no index bar for", func(cd *chainDesk) {
			cd.mu.Lock()
			cd.indexes["77"].seen = time.Now().Add(-10 * time.Second)
			cd.mu.Unlock()
		}},
		{"index and reference apart", "bps apart", func(cd *chainDesk) { cd.index("ACTIVE", 101_000) }},
		{"reference stale", "reference:", func(cd *chainDesk) {
			cd.mu.Lock()
			old := cd.latest["BTC-USD"]
			old.Seen = time.Now().Add(-time.Minute)
			cd.latest["BTC-USD"] = old
			cd.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cd, _ := pricedDesk(t, "")
			tc.spoil(cd)
			if pr := cd.price(t); pr.Fair != nil || !strings.Contains(pr.Problem, tc.want) || len(pr.Bids)+len(pr.Asks) != 0 {
				t.Fatalf("want %q, got %+v", tc.want, pr)
			}
		})
	}
	// Before any index arrives.
	cd := newChainDesk(t, periodJSON("BTC-UD5M-2612102200", "1", "ACTIVE", "100000", "INVALID", time.Now()))
	if err := cd.AddChain(context.Background(), "BTC-UD5M"); err != nil {
		t.Fatal(err)
	}
	cd.tick(100_000)
	if pr := cd.price(t); pr.Fair != nil || pr.Problem != "no index from the exchange yet" {
		t.Fatalf("%+v", pr)
	}
}

func TestChainBasisLinesTheReferenceUpWithTheIndex(t *testing.T) {
	cd, _ := pricedDesk(t, "")
	// The index sits 30 points over the reference, bar after bar: S follows the index.
	for range 40 {
		cd.index("ACTIVE", 100_130)
	}
	if s := *cd.price(t).S; math.Abs(s-100_130) > 0.1 {
		t.Fatalf("S = %v, want the index's 100130", s)
	}
}

// Fair value noted during a period is scored when it resolves, logged, and read back by the next
// run, which picks the score up where this one left off.
func TestChainCalibrationSurvivesARestart(t *testing.T) {
	file := t.TempDir() + "/calibration.jsonl"
	cd, open := pricedDesk(t, file)
	cd.sampleCalibration(open.Add(2 * time.Minute))
	cd.sampleCalibration(open.Add(2*time.Minute + time.Second)) // same mark: noted once
	cd.sampleCalibration(open.Add(90 * time.Second))            // half way between marks: nothing
	fair := *cd.price(t).Fair
	cd.push(periodJSON("BTC-UD5M-2612102200", "1", "RESOLVED", "100000", "YES", open))
	cd.push(periodJSON("BTC-UD5M-2612102200", "1", "SETTLED", "100000", "YES", open)) // scored once
	c, _ := cd.Chain("BTC-UD5M")
	if c.Scored != 1 || c.Brier == nil || math.Abs(*c.Brier-(fair-1)*(fair-1)) > 1e-6 {
		t.Fatalf("scored %d brier %v, fair %v", c.Scored, c.Brier, fair)
	}
	raw, err := os.ReadFile(file)
	if err != nil || strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), `"atSecs":120`) {
		t.Fatalf("log %q %v", raw, err)
	}
	again, _ := pricedDesk(t, file)
	if c2, _ := again.Chain("BTC-UD5M"); c2.Scored != 1 || *c2.Brier != *c.Brier {
		t.Fatalf("after a restart: scored %d brier %v", c2.Scored, c2.Brier)
	}
}

// A period that goes without a verdict (delisted before it opened) leaves nothing to score.
func TestChainDropsNotesWithoutAVerdict(t *testing.T) {
	cd, open := pricedDesk(t, "")
	cd.sampleCalibration(open.Add(2 * time.Minute))
	cd.push(periodJSON("BTC-UD5M-2612102200", "1", "DELISTED", "100000", "INVALID", open))
	cd.mu.Lock()
	notes := len(cd.chains["BTC-UD5M"].samples)
	cd.mu.Unlock()
	if notes != 0 {
		t.Fatalf("%d periods' notes kept", notes)
	}
}

// σ is measured on the exchange's index, bar to bar; the reference's jitter doesn't move it.
func TestChainVolatilityFollowsTheIndex(t *testing.T) {
	cd, _ := pricedDesk(t, "")
	t0 := time.Now().Add(time.Second) // after the bar pricedDesk sent: older bars are out of order
	px := 100_100.0                   // where pricedDesk left the index
	for i := 0; i <= 600; i++ {
		cd.indexAt("ACTIVE", px, t0.Add(time.Duration(i)*time.Second))
		cd.tick(100_000 * (1 + 0.01*float64(i%2))) // the reference jumps 1% every tick
		if i%2 == 0 {
			px *= 1.0001
		} else {
			px /= 1.0001
		}
	}
	// 0.01% a second is 0.0001 per √s, about 56%/yr; the reference's jumps would read far higher.
	want := 0.0001 * math.Sqrt(secondsPerYear) * 100
	if got := cd.price(t).VolPct; math.Abs(got-want) > 1 {
		t.Fatalf("σ = %.1f%%/yr, want the index's %.1f%%/yr", got, want)
	}
}
