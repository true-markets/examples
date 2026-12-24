package reference

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

// How many shares one token is worth, read from the token's own contract. Robinhood's stock tokens
// follow ERC-8056 (https://eips.ethereum.org/EIPS/eip-8056): a dividend is reinvested, and a split
// applied, by raising uiMultiplier() rather than by handing out tokens. So SPY's token drifts above
// the price of a share, and a book that takes it for one share sells it too cheap.

// RobinhoodRPC is Robinhood Chain's public endpoint: shared and rate limited.
const RobinhoodRPC = "https://rpc.mainnet.chain.robinhood.com"

// The first four bytes of each function's hash, which is how a contract call names it.
const (
	selUIMultiplier    = "0xa60bf13d" // uiMultiplier()
	selNewUIMultiplier = "0xdc767007" // newUIMultiplier()
	selEffectiveAt     = "0x97a4064f" // effectiveAt()
)

// TokenMultiplier is a token's shares per token as its contract had it at ReadAt.
type TokenMultiplier struct {
	Current decimal.Decimal
	// Next takes over at EffectiveAt. Once it has, the contract usually still names both, so
	// EffectiveAt is then when the multiplier last changed. EffectiveAt is zero with nothing scheduled.
	Next        decimal.Decimal
	EffectiveAt time.Time
	ReadAt      time.Time
}

// At is the multiplier in force at now: the scheduled one from its time on, without waiting for
// the next read.
func (m TokenMultiplier) At(now time.Time) decimal.Decimal {
	if m.Pending(m.ReadAt) && !m.Pending(now) {
		return m.Next
	}
	return m.Current
}

// Pending says whether a change is scheduled for after now.
func (m TokenMultiplier) Pending(now time.Time) bool {
	return m.Next.IsPositive() && m.EffectiveAt.After(now)
}

// ReadTokenMultipliers reads the multiplier of each contract, by address, in one request. A
// contract that doesn't answer properly is left out, with err saying which; the rest still count.
func ReadTokenMultipliers(ctx context.Context, rpcURL string, addresses []string) (map[string]TokenMultiplier, error) {
	type call struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}
	out := map[string]TokenMultiplier{}
	if len(addresses) == 0 {
		return out, nil
	}
	selectors := []string{selUIMultiplier, selNewUIMultiplier, selEffectiveAt}
	var calls []call
	for _, a := range addresses {
		for _, sel := range selectors {
			calls = append(calls, call{"2.0", len(calls), "eth_call", []any{map[string]string{"to": a, "data": sel}, "latest"}})
		}
	}
	var res []struct {
		ID     int    `json:"id"`
		Result string `json:"result"`
	}
	readAt := time.Now()
	if err := postJSON(ctx, rpcURL, calls, &res); err != nil {
		return out, fmt.Errorf("token multipliers: %w", err)
	}
	words := make([]*big.Int, len(calls))
	for _, r := range res {
		if r.ID >= 0 && r.ID < len(words) {
			words[r.ID] = word(r.Result)
		}
	}
	var bad []string
	for i, a := range addresses {
		cur, next, at := words[3*i], words[3*i+1], words[3*i+2]
		if cur == nil || cur.Sign() <= 0 {
			bad = append(bad, a)
			continue
		}
		m := TokenMultiplier{Current: decimal.NewFromBigInt(cur, -18), ReadAt: readAt}
		// Scheduling is an extension: a token without it just has its current multiplier.
		if next != nil && next.Sign() > 0 && at != nil && at.Sign() > 0 && at.IsInt64() {
			m.Next, m.EffectiveAt = decimal.NewFromBigInt(next, -18), time.Unix(at.Int64(), 0)
		}
		out[a] = m
	}
	if len(bad) > 0 {
		return out, fmt.Errorf("token multipliers: no uiMultiplier from %s", strings.Join(bad, ", "))
	}
	return out, nil
}

// word reads one 32-byte return value; nil for anything else.
func word(hex string) *big.Int {
	h, ok := strings.CutPrefix(hex, "0x")
	if !ok || len(h) != 64 {
		return nil
	}
	n, ok := new(big.Int).SetString(h, 16)
	if !ok {
		return nil
	}
	return n
}
