package quoter

import "testing"

// Seen live: a bid over our asks clamped every level to the tick above it, and with thin asks of one
// size the exchange refused the second as a "Duplicate order".
func TestPlanNeverCreatesTwoOrdersAtOnePrice(t *testing.T) {
	asks := []Target{
		{Side: Sell, Level: 0, Price: d("475.238"), Qty: d("0.01")},
		{Side: Sell, Level: 1, Price: d("475.357"), Qty: d("0.01")},
		{Side: Sell, Level: 2, Price: d("475.535"), Qty: d("0.01")},
	}
	prices := func(steps []Step) map[int]string {
		out := map[int]string{}
		for _, s := range steps {
			out[s.Level] = s.Price.String()
		}
		return out
	}
	in := PlanInput{Asks: asks, BestBid: dp("479.706"), ThresholdBps: 2}
	if got := prices(Plan(in)); len(got) != 3 || got[0] != "479.707" || got[1] != "479.708" || got[2] != "479.709" {
		t.Fatalf("all new: %v", got)
	}
	// Around what already rests, or is moving there; and what rests isn't then moved back.
	in.Orders = []Order{resting("a", Sell, 0, "479.707", "0.01"), resting("c", Sell, 2, "475.535", "0.01")}
	if got := prices(Plan(in)); len(got) != 2 || got[1] != "479.708" || got[2] != "479.707" {
		t.Fatalf("one resting, one moving: %v", got)
	}
	in.Orders = []Order{resting("a", Sell, 0, "479.707", "0.01"), resting("b", Sell, 1, "479.708", "0.01"), resting("c", Sell, 2, "479.709", "0.01")}
	if s := Plan(in); len(s) != 0 {
		t.Fatalf("a tick apart, nothing to do: %+v", s)
	}
	// Bids mirror it, stepping down.
	bids := []Target{{Side: Buy, Level: 0, Price: d("475.2"), Qty: d("0.01")}, {Side: Buy, Level: 1, Price: d("475.1"), Qty: d("0.01")}}
	if got := prices(Plan(PlanInput{Bids: bids, BestAsk: dp("470"), ThresholdBps: 2})); len(got) != 2 || got[0] == got[1] || !d(got[1]).LessThan(d(got[0])) {
		t.Fatalf("bids: %v", got)
	}
}
