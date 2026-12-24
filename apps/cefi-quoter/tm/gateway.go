package tm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Gateway is a client for the parts of the True Markets gateway (https://api.truemarkets.co/v1/gateway)
// the quoter uses to top a book up from DeFi: DeFi market orders, and allocating what they bought to
// CeFi. The same API key that trades CeFi signs for the wallet, so no other credential is needed.
//
// A DeFi order is prepare, sign, execute: POST /orders returns a quote and the unsigned payloads,
// nothing trades until the payloads are stamped and sent to /orders/{id}/execute. An order that is
// never executed costs nothing, which is what lets a top-up look at a price and walk away.
//
// Every order asks for the True Markets router alone (routers). Left out, the gateway also asks
// outside aggregators, whose rate limit every user of True Markets shares. Our router has no such
// limit, but each quote costs RPC credits, and the gateway allows a user about 100 calls a minute.
type Gateway struct {
	rest *REST
	key  *APIKey
}

func NewGateway(base string, tokens *TokenSource, key *APIKey) *Gateway {
	return &Gateway{rest: &REST{base: base, tokens: tokens, http: &http.Client{Timeout: 20 * time.Second}, gateway: true}, key: key}
}

// GatewayAsset is one listing in the gateway's catalog. A CeFi listing and its DeFi listing share
// an economic asset id.
type GatewayAsset struct {
	ID              string   `json:"id"`
	Venue           string   `json:"venue"` // defi or cefi
	Symbol          string   `json:"symbol"`
	Chain           *string  `json:"chain"`
	EconomicAssetID string   `json:"economic_asset_id"`
	CefiInstrument  string   `json:"cefi_instrument"`
	OrderTypes      []string `json:"order_types"`
	Decimals        *int     `json:"decimals"`
	Stable          bool     `json:"stable"` // a stablecoin
}

// Assets lists the spot crypto and stock listings, on both venues.
func (g *Gateway) Assets(ctx context.Context) ([]GatewayAsset, error) {
	var raw json.RawMessage
	q := url.Values{"product_type": {"spot"}, "asset_class": {"crypto,stock"}}
	if err := g.rest.do(ctx, http.MethodGet, "/assets", q, nil, &raw); err != nil {
		return nil, err
	}
	return listOf[GatewayAsset](raw)
}

// DefiQuote is what POST /orders returns for a DeFi market order: a quote and the payloads to sign.
type DefiQuote struct {
	OrderID  string `json:"order_id"`
	Venue    string `json:"venue"`
	Payloads []struct {
		Payload string `json:"payload"`
	} `json:"payloads"`
	Quote struct {
		Qty       string   `json:"qty"`     // what goes in
		QtyOut    string   `json:"qty_out"` // what comes out
		Fee       string   `json:"fee"`
		FeeAsset  string   `json:"fee_asset"`
		BaseAsset string   `json:"base_asset"`
		Issues    []string `json:"issues"`
	} `json:"quote"`
}

// routers is who may price a DeFi order: the True Markets router and nobody else. The gateway
// answers 422 for an asset it doesn't trade, and 400 on a chain it isn't on (it's on Base and
// Robinhood Chain): that book gets no quote, never an outside one.
var routers = []string{"true_markets"}

// QuoteDefiBuy creates a DeFi market buy of the asset, spending qty of the quote currency. Nothing
// trades until ExecuteDefi. Creating it can free funds allocated to CeFi to pay for it.
func (g *Gateway) QuoteDefiBuy(ctx context.Context, assetID, spend string) (*DefiQuote, error) {
	body := map[string]any{"asset_id": assetID, "venue": "defi", "type": "market", "side": "buy", "qty": spend, "qty_unit": "quote", "include_quoters": routers}
	var q DefiQuote
	if err := g.rest.do(ctx, http.MethodPost, "/orders", nil, body, &q); err != nil {
		return nil, err
	}
	if q.Venue != "" && q.Venue != "defi" {
		return nil, fmt.Errorf("the gateway routed this order to %s, not DeFi", q.Venue)
	}
	return &q, nil
}

// QuoteDefiSell creates a DeFi market sell of qty of the asset, for the quote currency. Nothing
// trades until ExecuteDefi. Like a buy, creating it can free the asset from CeFi to pay for it.
func (g *Gateway) QuoteDefiSell(ctx context.Context, assetID, qty string) (*DefiQuote, error) {
	body := map[string]any{"asset_id": assetID, "venue": "defi", "type": "market", "side": "sell", "qty": qty, "qty_unit": "base", "include_quoters": routers}
	var q DefiQuote
	if err := g.rest.do(ctx, http.MethodPost, "/orders", nil, body, &q); err != nil {
		return nil, err
	}
	if q.Venue != "" && q.Venue != "defi" {
		return nil, fmt.Errorf("the gateway routed this order to %s, not DeFi", q.Venue)
	}
	return &q, nil
}

// ExecuteDefi signs each of the quote's payloads with the API key and executes the order.
func (g *Gateway) ExecuteDefi(ctx context.Context, q *DefiQuote) error {
	sigs := make([]string, len(q.Payloads))
	for i, p := range q.Payloads {
		sigs[i] = g.key.Stamp(p.Payload)
	}
	body := map[string]any{"signatures": sigs, "auth_type": "api_key"}
	return g.rest.do(ctx, http.MethodPost, "/orders/"+url.PathEscape(q.OrderID)+"/execute", nil, body, nil)
}

// DefiOrder is a gateway order's state. Status is initialized, pending, active, cancel_pending,
// complete, canceled or failed.
type DefiOrder struct {
	OrderID       string `json:"order_id"`
	Status        string `json:"status"`
	ExecutedQty   string `json:"executed_qty"`
	ExecutedVwap  string `json:"executed_vwap"`
	Fee           string `json:"fee"`
	TxHash        string `json:"tx_hash"`
	ExplorerURL   string `json:"explorer_url"`
	FailureReason string `json:"failure_reason"`
}

func (g *Gateway) DefiOrder(ctx context.Context, orderID string) (*DefiOrder, error) {
	var o DefiOrder
	if err := g.rest.do(ctx, http.MethodGet, "/orders/"+url.PathEscape(orderID), nil, nil, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// CustodyMove is an allocation (wallet to CeFi) or a release (CeFi to wallet). Status is
// funding, allocating, crediting, releasing, debiting, completed, rejected or stranded. An
// allocation that has to bridge first (USDC, a settlement listing, can) is created as funding with
// payloads to sign: ExecuteAllocation signs them, and unsigned it's rejected after 3 minutes.
type CustodyMove struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	AssetID       string `json:"asset_id"`
	Amount        string `json:"amount"`
	FailureReason string `json:"failure_reason"`
	Payloads      []struct {
		Payload string `json:"payload"`
	} `json:"payloads"`
}

// Allocate moves amount of the wallet asset to CeFi, where it can be traded.
func (g *Gateway) Allocate(ctx context.Context, assetID, amount string) (*CustodyMove, error) {
	var m CustodyMove
	if err := g.rest.do(ctx, http.MethodPost, "/custody/allocations", nil, map[string]any{"asset_id": assetID, "amount": amount}, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ExecuteAllocation signs a funding allocation's payloads, each in the order given, and sends them.
// It returns the allocation as it stands after. One past funding comes back as it is, so a retry is
// harmless.
func (g *Gateway) ExecuteAllocation(ctx context.Context, m *CustodyMove) (*CustodyMove, error) {
	sigs := make([]string, len(m.Payloads))
	for i, p := range m.Payloads {
		sigs[i] = g.key.Stamp(p.Payload)
	}
	body := map[string]any{"signatures": sigs, "auth_type": "api_key"}
	var out CustodyMove
	if err := g.rest.do(ctx, http.MethodPost, "/custody/allocations/"+url.PathEscape(m.ID)+"/execute", nil, body, &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		out.ID = m.ID
	}
	return &out, nil
}

func (g *Gateway) Allocation(ctx context.Context, id string) (*CustodyMove, error) {
	var m CustodyMove
	if err := g.rest.do(ctx, http.MethodGet, "/custody/allocations/"+url.PathEscape(id), nil, nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Stamp signs one unsigned payload from the gateway for the wallet: ECDSA P-256 over SHA-256 of
// the payload's exact bytes, DER-encoded and hex, wrapped with the compressed public key (hex) in
// { publicKey, signature, scheme } JSON, base64url without padding. Not the same encoding as Sign:
// wallet stamps use DER, everything else raw r || s.
func (k *APIKey) Stamp(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		panic(fmt.Sprintf("ecdsa sign: %v", err))
	}
	stamp, _ := json.Marshal(struct {
		PublicKey string `json:"publicKey"`
		Signature string `json:"signature"`
		Scheme    string `json:"scheme"`
	}{k.CompressedPublicKey(), hex.EncodeToString(sig), "SIGNATURE_SCHEME_TK_API_P256"})
	return base64.RawURLEncoding.EncodeToString(stamp)
}

// CompressedPublicKey is the key's public half, compressed (33 bytes), as hex: the form the wallet
// registers.
func (k *APIKey) CompressedPublicKey() string {
	//lint:ignore SA1019 MarshalCompressed is the plain way to get SEC1 compressed bytes for P-256.
	return hex.EncodeToString(elliptic.MarshalCompressed(elliptic.P256(), k.priv.X, k.priv.Y))
}

// listOf reads a gateway list, which comes as { data: [...] } or, for some reads, a bare array.
func listOf[T any](raw json.RawMessage) ([]T, error) {
	var arr []T
	if json.Unmarshal(raw, &arr) == nil {
		return arr, nil
	}
	var wrapped struct {
		Data []T `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, err
	}
	return wrapped.Data, nil
}
