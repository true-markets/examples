package reference

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// Index ETFs: SPY and QQQ hold an index, and Hyperliquid lists 24/7 perps on the indexes
// themselves (xyz:SP500, xyz:XYZ100), far deeper than any tokenized ETF. A perp on the index isn't
// the ETF, but the ETF tracks it closely: creation and redemption hold it within a few bps of what
// it holds, so the ETF is the index times a ratio that only moves with dividends and the fund's
// fees. That ratio is the perp's multiplier.
//
// It's measured, not fixed: the tokenized ETF's mid on Kraken over the index as Hyperliquid's
// oracle has it (the index itself, without the perp's funding premium). Measured while US markets
// are open it's the ETF's real ratio; on a weekend it carries whatever the token has drifted since
// the close. From there it auto-adjusts: the multiplier follows the token slowly while the token
// is trading, and holds while it's quiet (see AutoAdjust).
type indexPerp struct {
	Coin     string          // the Hyperliquid perp on the index
	Fallback decimal.Decimal // the ratio when it can't be measured (as of December 2026)
}

var indexPerps = map[string]indexPerp{
	"SPY": {Coin: StockDex + ":SP500", Fallback: decimal.RequireFromString("0.1000")},
	"QQQ": {Coin: StockDex + ":XYZ100", Fallback: decimal.RequireFromString("0.02438")},
}

// indexSource suggests the index perp for an index ETF, or reports false for any other ticker.
func indexSource(ctx context.Context, ticker string, coins map[string]bool, pairs map[string]string) (Source, bool) {
	ip, ok := indexPerps[ticker]
	if !ok || !coins[ip.Coin] {
		return Source{}, false
	}
	src := Source{Ref: Hyperliquid(ip.Coin), Weight: 1, Multiplier: ip.Fallback, AutoMultiplier: true}
	token := ticker + "x/USD"
	if pairs[token] == "" {
		src.Note = fmt.Sprintf("multiplier %s: the usual ratio of %s to the index; Kraken lists no %s to measure it against", ip.Fallback, ticker, token)
		return src, true
	}
	m, note, err := measureIndexRatio(ctx, ip.Coin, token)
	if err != nil {
		src.Note = fmt.Sprintf("multiplier %s: the usual ratio of %s to the index (couldn't measure it now: %v)", ip.Fallback, ticker, err)
		return src, true
	}
	src.Multiplier, src.Note = m, note
	return src, true
}

// measureIndexRatio is the token's mid on Kraken over the index (Hyperliquid's oracle for the
// perp), to four significant figures.
func measureIndexRatio(ctx context.Context, coin, krakenPair string) (decimal.Decimal, string, error) {
	oracle, err := hyperliquidOracle(ctx, coin)
	if err != nil {
		return decimal.Zero, "", err
	}
	mid, err := krakenMid(ctx, krakenPair)
	if err != nil {
		return decimal.Zero, "", err
	}
	return indexRatio(mid, oracle, coin, krakenPair, time.Now())
}

func indexRatio(tokenMid, oracle decimal.Decimal, coin, krakenPair string, at time.Time) (decimal.Decimal, string, error) {
	if !tokenMid.IsPositive() || !oracle.IsPositive() {
		return decimal.Zero, "", fmt.Errorf("no price to measure against")
	}
	m := fourFigures(tokenMid.Div(oracle))
	note := fmt.Sprintf("multiplier %s: Kraken %s %s ÷ the index %s (Hyperliquid's oracle for %s), at %s UTC",
		m, krakenPair, tokenMid.StringFixed(2), oracle, coin, at.UTC().Format("Jan 2 15:04"))
	return m, note, nil
}

// hyperliquidOracle is the oracle price Hyperliquid marks a perp's funding against: for an index
// perp, the index.
func hyperliquidOracle(ctx context.Context, coin string) (decimal.Decimal, error) {
	body := map[string]string{"type": "metaAndAssetCtxs"}
	if dex, _, ok := strings.Cut(coin, ":"); ok {
		body["dex"] = dex
	}
	var doc [2]json.RawMessage
	if err := postJSON(ctx, hyperliquidInfo, body, &doc); err != nil {
		return decimal.Zero, fmt.Errorf("hyperliquid: %w", err)
	}
	var meta struct {
		Universe []struct {
			Name string `json:"name"`
		} `json:"universe"`
	}
	var ctxs []struct {
		OraclePx string `json:"oraclePx"`
	}
	if err := json.Unmarshal(doc[0], &meta); err != nil {
		return decimal.Zero, fmt.Errorf("hyperliquid: %w", err)
	}
	if err := json.Unmarshal(doc[1], &ctxs); err != nil {
		return decimal.Zero, fmt.Errorf("hyperliquid: %w", err)
	}
	for i, a := range meta.Universe {
		if a.Name == coin && i < len(ctxs) {
			return decimal.NewFromString(ctxs[i].OraclePx)
		}
	}
	return decimal.Zero, fmt.Errorf("hyperliquid lists no %s", coin)
}

// krakenMid is a pair's mid from Kraken's REST ticker (GOOGLx/USD, as the WebSocket names it).
func krakenMid(ctx context.Context, pair string) (decimal.Decimal, error) {
	q := "?pair=" + strings.ReplaceAll(pair, "/", "")
	if strings.Contains(pair, "x/") {
		q += "&asset_class=tokenized_asset"
	}
	var doc struct {
		Error  []string `json:"error"`
		Result map[string]struct {
			A []string `json:"a"`
			B []string `json:"b"`
		} `json:"result"`
	}
	if err := getJSON(ctx, "https://api.kraken.com/0/public/Ticker"+q, &doc); err != nil {
		return decimal.Zero, fmt.Errorf("kraken: %w", err)
	}
	if len(doc.Error) > 0 {
		return decimal.Zero, fmt.Errorf("kraken: %s", strings.Join(doc.Error, "; "))
	}
	for _, t := range doc.Result {
		if len(t.A) == 0 || len(t.B) == 0 {
			break
		}
		ask, err1 := decimal.NewFromString(t.A[0])
		bid, err2 := decimal.NewFromString(t.B[0])
		if err1 != nil || err2 != nil || !bid.IsPositive() || ask.LessThan(bid) {
			break
		}
		return bid.Add(ask).Div(decimal.NewFromInt(2)), nil
	}
	return decimal.Zero, fmt.Errorf("kraken has no book for %s", pair)
}

// fourFigures rounds to four significant figures: 0.024382 -> 0.02438, 0.099969 -> 0.09997.
func fourFigures(d decimal.Decimal) decimal.Decimal {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(d.InexactFloat64(), 'g', 4, 64), 64)
	return decimal.NewFromFloat(f)
}
