import { describe, expect, it } from "vitest";
import { brierLabel, periodTiming, priceLine, quoteLine } from "./Chains.tsx";

describe("periodTiming", () => {
  const open = Date.parse("2026-12-10T21:00:00Z");
  const p = { openTime: "2026-12-10T21:00:00Z", expiryTime: "2026-12-10T21:05:00Z" };
  it("counts down to the open, then to the expiry", () => {
    expect(periodTiming(p, open - 65_000)).toBe("opens in 1m 05s");
    expect(periodTiming(p, open - 9_000)).toBe("opens in 9s");
    expect(periodTiming(p, open)).toBe("expires in 5m 00s");
    expect(periodTiming(p, open + 299_000)).toBe("expires in 1s");
    expect(periodTiming(p, open + 300_000)).toBe("expired");
  });
});

describe("priceLine", () => {
  const base = { s: 100_100, k: 100_000, tauSecs: 120, volPct: 20, bids: ["0.6012", "0.5912"], asks: ["0.6413"] };
  it("shows fair value and the best shadow bid and ask", () => {
    expect(priceLine({ ...base, fair: 0.62123 })).toBe("fair 0.6212 · 0.6012 / 0.6413");
    expect(priceLine({ ...base, fair: 0.99, asks: [] })).toBe("fair 0.9900 · 0.6012 / —");
  });
  it("shows why a period can't be priced", () => {
    expect(priceLine({ ...base, fair: null, problem: "no index bar for 7s", bids: [], asks: [] })).toBe("no index bar for 7s");
  });
});

describe("brierLabel", () => {
  it("shows the score once something is scored", () => {
    expect(brierLabel(null, 0)).toBe("Brier —");
    expect(brierLabel(undefined, undefined)).toBe("Brier —");
    expect(brierLabel(0.1234, 15)).toBe("Brier 0.123 (15)");
  });
});

describe("quoteLine", () => {
  const order = (side: "BUY" | "SELL") => ({ externalId: "x", side, level: 0, price: "0.5", qty: "50", leaves: "50", executed: "0", status: "ACTIVE" as const });
  const outcome = { yes: "0", no: "50", net: "-50", fair: 0.5 };
  it("counts the resting orders and shows the shares", () => {
    expect(quoteLine({ state: "quoting", orders: [order("BUY"), order("SELL"), order("SELL")], outcome })).toBe("quoting 1 bids / 2 asks · net -50 (YES 0, NO 50)");
  });
  it("shows why it isn't quoting", () => {
    expect(quoteLine({ state: "waiting", reason: "within 10s of the settlement window", orders: [], outcome })).toBe("within 10s of the settlement window · net -50 (YES 0, NO 50)");
    expect(quoteLine({ state: "stopped", orders: [] })).toBe("stopped");
  });
});
