package tm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StockListing is a CeFi instrument the public asset catalog lists as a tokenized stock.
type StockListing struct {
	Symbol string // the CeFi instrument, e.g. GOOGLC-USDC
	Name   string // e.g. Alphabet
	Slug   string // e.g. alphabet-coinbase-tokenized-stock: names the issuer on most listings
	Issuer string // coinbase or robinhood; the catalog's own field, preferred over the slug
	// Chain and Address are the token's contract, when the catalog lists the same asset from the
	// same issuer on exactly one chain.
	Chain   string
	Address string
}

// StockListings asks the public asset catalog (no key) which CeFi instruments are tokenized
// stocks, by symbol.
func StockListings(ctx context.Context, catalogURL string) (map[string]StockListing, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := strings.TrimRight(catalogURL, "/") + "/v1/gateway/assets?" + url.Values{"asset_class": {"stock"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("asset catalog: HTTP %d", res.StatusCode)
	}
	var doc struct {
		Data []struct {
			Venue          string `json:"venue"`
			EconomicAsset  string `json:"economic_asset_id"`
			Chain          string `json:"chain"`
			Address        string `json:"address"`
			CefiInstrument string `json:"cefi_instrument"`
			Name           string `json:"name"`
			Slug           string `json:"slug"`
			Issuer         string `json:"issuer"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("asset catalog: %w", err)
	}
	type contract struct{ chain, address string }
	onChain := map[[2]string][]contract{} // by economic asset and issuer
	for _, a := range doc.Data {
		if a.Venue == "defi" && a.EconomicAsset != "" && a.Address != "" {
			k := [2]string{a.EconomicAsset, strings.ToLower(a.Issuer)}
			onChain[k] = append(onChain[k], contract{a.Chain, a.Address})
		}
	}
	out := map[string]StockListing{}
	for _, a := range doc.Data {
		if a.Venue == "cefi" && a.CefiInstrument != "" {
			l := StockListing{Symbol: a.CefiInstrument, Name: a.Name, Slug: a.Slug, Issuer: strings.ToLower(a.Issuer)}
			if c := onChain[[2]string{a.EconomicAsset, l.Issuer}]; len(c) == 1 {
				l.Chain, l.Address = c[0].chain, c[0].address
			}
			out[a.CefiInstrument] = l
		}
	}
	return out, nil
}

// Ticker is the underlying stock's ticker. The catalog has no ticker field, so it follows the
// issuer's naming rule. The issuer is the catalog's issuer field, or failing that the slug's
// ending (some slugs don't name it: ANTC's is just "anthropic"):
//
//	Coinbase tokenized stocks drop a trailing C: GOOGLC -> GOOGL, ANTC -> ANT
//	Robinhood tokens are the ticker itself:       NVDA   -> NVDA
//
// Any other issuer's rule isn't known; ok is false and the book needs its reference named. The
// ticker is only a guess at what other venues call the stock: the sources suggested from it are
// the ones a venue actually lists.
func (l StockListing) Ticker() (ticker string, ok bool) {
	base, _, _ := strings.Cut(l.Symbol, "-")
	issuer := l.Issuer
	if issuer == "" {
		switch {
		case strings.HasSuffix(l.Slug, "coinbase-tokenized-stock"):
			issuer = "coinbase"
		case strings.HasSuffix(l.Slug, "robinhood-token"):
			issuer = "robinhood"
		}
	}
	switch {
	case issuer == "coinbase" && len(base) > 1 && strings.HasSuffix(base, "C"):
		return strings.TrimSuffix(base, "C"), true
	case issuer == "robinhood" && base != "":
		return base, true
	}
	return "", false
}
