package admin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/true-markets/examples/apps/cefi-quoter/paper"
	"github.com/true-markets/examples/apps/cefi-quoter/quoter"
	"github.com/true-markets/examples/apps/cefi-quoter/tm"
)

func TestAdminAPI(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	params := quoter.Params{SizeUnit: quoter.SizeInBase, SpreadBps: 10, Levels: 2, LevelSpreadMult: 1.5, QuoteSize: decimal.RequireFromString("0.001"), LevelSizeMult: 1, RefStaleMs: 3000}
	x := paper.New("USDC", map[string]decimal.Decimal{"USDC": decimal.NewFromInt(1000), "BTC": decimal.NewFromInt(1), "ETH": decimal.NewFromInt(1)})
	desk := quoter.NewDesk(quoter.DeskConfig{
		Mode: "paper", Environment: "paper", IDPrefix: "cq", Defaults: params,
		Catalog: x.Listings(), Venue: x, NewTransport: x.Transport, Log: log,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go desk.Run(ctx)
	srv := httptest.NewServer(Handler(desk, "s3cret", log))
	defer srv.Close()

	do := func(method, path, token, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	const tok = "s3cret"

	if code, _ := do("GET", "/api/status", "", ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, body := do("GET", "/api/status", tok, ""); code != 200 || !strings.Contains(body, `"books":[]`) || !strings.Contains(body, `"symbol":"BTC-USDC"`) {
		t.Fatalf("status: %d %s", code, body)
	}
	if code, body := do("GET", "/api/status", tok, ""); code != 200 || !strings.Contains(body, `"chains":[]`) {
		t.Fatalf("status without chains: %d %s", code, body)
	}
	// Paper mode lists no outcome markets, so it follows no chain; the name is checked first.
	if code, body := do("POST", "/api/chains", tok, `{"chain": "btc-ud5m"}`); code != 400 || !strings.Contains(body, "live exchange") {
		t.Fatalf("chain in paper mode: %d %s", code, body)
	}
	if code, body := do("POST", "/api/chains", tok, `{"chain": "<b>BTC</b>"}`); code != 400 || !strings.Contains(body, "isn't a chain name") {
		t.Fatalf("bad chain name: %d %s", code, body)
	}
	if code, _ := do("DELETE", "/api/chains/BTC-UD5M", tok, ""); code != 404 {
		t.Fatalf("removed a chain not followed: %d", code)
	}
	for _, r := range [][2]string{{"GET", "/api/chains/BTC-UD5M"}, {"GET", "/api/chains/BTC-UD5M/params"}, {"PATCH", "/api/chains/BTC-UD5M/params"}} {
		if code, _ := do(r[0], r[1], tok, `{"spread": "0.03"}`); code != 404 {
			t.Fatalf("%s %s on a chain not followed: %d", r[0], r[1], code)
		}
	}
	if code, body := do("POST", "/api/books", tok, `{"symbol": "DOGE-USDC"}`); code != 400 || !strings.Contains(body, "not a book") {
		t.Fatalf("unknown book: %d %s", code, body)
	}
	if code, body := do("POST", "/api/books", tok, `{"symbol": "BTC-USDC"}`); code != 200 || !strings.Contains(body, `"reference":"BTC-USD"`) {
		t.Fatalf("add: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/books", tok, `{"symbol": "BTC-USDC"}`); code != 400 {
		t.Fatalf("added twice: %d", code)
	}
	if code, body := do("GET", "/api/books/BTC-USDC", tok, ""); code != 200 || !strings.Contains(body, `"state":"stopped"`) {
		t.Fatalf("book: %d %s", code, body)
	}
	if code, _ := do("GET", "/api/books/ETH-USDC", tok, ""); code != 404 {
		t.Fatalf("book not added: %d", code)
	}
	if code, body := do("GET", "/api/books/BTC-USDC/params", tok, ""); code != 200 || !strings.Contains(body, `"schema"`) || !strings.Contains(body, `"quoteSize":"0.001"`) {
		t.Fatalf("params: %d %s", code, body)
	}
	if code, body := do("PATCH", "/api/books/BTC-USDC/params", tok, `{"spreadBps": -1}`); code != 400 || !strings.Contains(body, "spreadBps") {
		t.Fatalf("bad patch: %d %s", code, body)
	}
	if code, _ := do("PATCH", "/api/books/BTC-USDC/params", tok, `{"spreadBps": 20}`); code != 200 || desk.Engine("BTC-USDC").Params().SpreadBps != 20 {
		t.Fatalf("patch: %d", code)
	}
	if code, _ := do("POST", "/api/books/BTC-USDC/start", tok, ""); code != 200 || !desk.Engine("BTC-USDC").Enabled() {
		t.Fatal("start")
	}
	if code, body := do("DELETE", "/api/books/BTC-USDC", tok, ""); code != 409 || !strings.Contains(body, "stop") {
		t.Fatalf("removed a running book: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/stop", tok, ""); code != 200 || desk.Engine("BTC-USDC").Enabled() {
		t.Fatal("stop all")
	}
	if code, _ := do("DELETE", "/api/books/BTC-USDC", tok, ""); code != 200 || desk.Engine("BTC-USDC") != nil {
		t.Fatalf("remove: %d", code)
	}
}

// A followed chain: read it priced, read and change its parameters.
func TestAdminChainAPI(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var inst tm.Instrument
	if err := json.Unmarshal([]byte(`{"id": "1", "status": "DISABLED", "info": {"symbol": "BTC-UD5M-2612102200"},
		"listing": {"type": "OUTCOME"}, "terms": {"resolver_id": "77"}}`), &inst); err != nil {
		t.Fatal(err)
	}
	desk := quoter.NewDesk(quoter.DeskConfig{
		Mode: "live", Environment: "uat", Log: log,
		Instruments: func(context.Context) ([]tm.Instrument, error) { return []tm.Instrument{inst}, nil },
	})
	srv := httptest.NewServer(Handler(desk, "", log))
	defer srv.Close()
	do := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := do("POST", "/api/chains", `{"chain": "BTC-UD5M"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	// No index yet: the period shows, unpriced, with the reason.
	if code, body := do("GET", "/api/chains/BTC-UD5M", ""); code != 200 || !strings.Contains(body, `"fair":null`) || !strings.Contains(body, "no index from the exchange yet") || !strings.Contains(body, `"brier":null`) {
		t.Fatalf("chain: %d %s", code, body)
	}
	if code, body := do("GET", "/api/chains/BTC-UD5M/params", ""); code != 200 || !strings.Contains(body, `"schema"`) || !strings.Contains(body, `"spread":"0.02"`) {
		t.Fatalf("params: %d %s", code, body)
	}
	if code, body := do("PATCH", "/api/chains/BTC-UD5M/params", `{"levels": 0}`); code != 400 || !strings.Contains(body, "levels") {
		t.Fatalf("bad params: %d %s", code, body)
	}
	if code, body := do("PATCH", "/api/chains/BTC-UD5M/params", `{"spread": "0.03"}`); code != 200 || !strings.Contains(body, `"spread":"0.03"`) {
		t.Fatalf("patch: %d %s", code, body)
	}
	if c, _ := desk.Chain("BTC-UD5M"); !c.Params.Spread.Equal(decimal.RequireFromString("0.03")) {
		t.Fatalf("params not kept: %+v", c.Params)
	}

	// Start and stop quoting; a started chain can't be removed.
	if code, body := do("POST", "/api/chains/BTC-UD5M/start", ""); code != 200 || !strings.Contains(body, `"quoting":true`) {
		t.Fatalf("start: %d %s", code, body)
	}
	if c, _ := desk.Chain("BTC-UD5M"); !c.Quoting {
		t.Fatal("chain not quoting after start")
	}
	if code, body := do("DELETE", "/api/chains/BTC-UD5M", ""); code != 409 || !strings.Contains(body, "stop BTC-UD5M") {
		t.Fatalf("remove while quoting: %d %s", code, body)
	}
	if code, body := do("POST", "/api/chains/BTC-UD5M/stop", ""); code != 200 || !strings.Contains(body, `"quoting":false`) {
		t.Fatalf("stop: %d %s", code, body)
	}
	if code, _ := do("POST", "/api/chains/ETH-UD5M/start", ""); code != 404 {
		t.Fatalf("start an unfollowed chain: %d", code)
	}
	if code, body := do("DELETE", "/api/chains/BTC-UD5M", ""); code != 200 {
		t.Fatalf("remove: %d %s", code, body)
	}
	if code, _ := do("DELETE", "/api/chains/BTC-UD5M", ""); code != 404 {
		t.Fatalf("remove twice: %d", code)
	}
}
