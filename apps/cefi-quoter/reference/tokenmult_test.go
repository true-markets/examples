package reference

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The contract's answers are read in one batch, whatever order they come back in. A token without
// scheduling still counts; an address with no multiplier is left out and named.
func TestReadTokenMultipliers(t *testing.T) {
	word := func(n uint64) string { return fmt.Sprintf("0x%064x", n) }
	answers := map[string]map[string]string{
		"0xspy":   {selUIMultiplier: word(1003984856563594500), selNewUIMultiplier: word(1003984856563594500), selEffectiveAt: word(1797556544)},
		"0xplain": {selUIMultiplier: word(2000000000000000000), selNewUIMultiplier: "0x", selEffectiveAt: "0x"},
		"0xnone":  {selUIMultiplier: "0x"},
	}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var calls []struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&calls); err != nil {
			t.Error(err)
		}
		var out []map[string]any
		for i := len(calls) - 1; i >= 0; i-- {
			c := calls[i].Params[0].(map[string]any)
			out = append(out, map[string]any{"jsonrpc": "2.0", "id": calls[i].ID, "result": answers[c["to"].(string)][c["data"].(string)]})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	got, err := ReadTokenMultipliers(context.Background(), srv.URL, []string{"0xspy", "0xnone", "0xplain"})
	if err == nil || !strings.Contains(err.Error(), "0xnone") || strings.Contains(err.Error(), "0xspy") {
		t.Fatalf("err %v", err)
	}
	if len(got) != 2 || requests != 1 {
		t.Fatalf("%d requests, got %+v", requests, got)
	}
	if m := got["0xspy"]; !m.Current.Equal(d("1.0039848565635945")) || m.EffectiveAt.Unix() != 1797556544 || m.Pending(time.Unix(1797556544, 0)) {
		t.Fatalf("spy %+v", m)
	}
	if m := got["0xplain"]; !m.At(time.Now()).Equal(d("2")) || !m.EffectiveAt.IsZero() {
		t.Fatalf("plain %+v", m)
	}

	srv.Close()
	if got, err := ReadTokenMultipliers(context.Background(), srv.URL, []string{"0xspy"}); err == nil || len(got) != 0 {
		t.Fatalf("with the chain down: %v %v", got, err)
	}
}

// A scheduled multiplier takes over at its time, without another read.
func TestTokenMultiplierAt(t *testing.T) {
	now := time.Now()
	m := TokenMultiplier{Current: d("1"), Next: d("1.002"), EffectiveAt: now.Add(time.Minute), ReadAt: now}
	if !m.At(now).Equal(d("1")) || !m.At(now.Add(time.Minute)).Equal(d("1.002")) {
		t.Fatalf("now %s, then %s", m.At(now), m.At(now.Add(time.Minute)))
	}
	// Already past when it was read: the contract's own current value stands.
	m.EffectiveAt = now.Add(-time.Hour)
	if !m.At(now).Equal(d("1")) {
		t.Fatalf("past change: %s", m.At(now))
	}
}
