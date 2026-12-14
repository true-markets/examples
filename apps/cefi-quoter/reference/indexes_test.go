package reference

import (
	"strings"
	"testing"
	"time"
)

// The multiplier is the token over the index, to four figures, and says where it came from.
func TestIndexRatio(t *testing.T) {
	at := time.Date(2026, 12, 5, 2, 25, 0, 0, time.UTC)
	m, note, err := indexRatio(d("725.40"), d("7252.4"), "xyz:SP500", "SPYx/USD", at)
	if err != nil || !m.Equal(d("0.1000")) {
		t.Fatalf("SPY: %s %v", m, err)
	}
	if !strings.Contains(note, "Kraken SPYx/USD 725.40 ÷ the index 7252.4") || !strings.Contains(note, "Dec 5 02:25 UTC") {
		t.Fatalf("note %q", note)
	}
	if m, _, _ = indexRatio(d("649.76"), d("26650"), "xyz:XYZ100", "QQQx/USD", at); !m.Equal(d("0.02438")) {
		t.Fatalf("QQQ: %s", m)
	}
	if _, _, err := indexRatio(d("0"), d("26650"), "xyz:XYZ100", "QQQx/USD", at); err == nil {
		t.Fatal("no token price should be refused")
	}
}

// Only an index ETF gets an index perp, and only while Hyperliquid lists it; with no token on
// Kraken to measure against, it falls back to the usual ratio and says so.
func TestIndexSource(t *testing.T) {
	coins := map[string]bool{"xyz:SP500": true}
	if _, ok := indexSource(t.Context(), "GOOGL", coins, nil); ok {
		t.Fatal("GOOGL isn't an index ETF")
	}
	if _, ok := indexSource(t.Context(), "QQQ", coins, nil); ok {
		t.Fatal("xyz:XYZ100 isn't listed here")
	}
	s, ok := indexSource(t.Context(), "SPY", coins, map[string]string{})
	if !ok || s.Ref != "hyperliquid:xyz:SP500" || s.Weight != 1 || !s.Multiplier.Equal(d("0.1")) || !strings.Contains(s.Note, "Kraken lists no SPYx/USD") {
		t.Fatalf("%+v", s)
	}
}
