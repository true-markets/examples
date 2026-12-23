import { describe, expect, it } from "vitest";
import type { QuoterArbView, QuoterBookSummary, QuoterOrder, QuoterTakeSide } from "../../shared/api.ts";
import { arbGauge, driftTone, gauge, quotingRow, stockTone, topUpGauge } from "./quoting.ts";

const quote = (side: "BUY" | "SELL", level: number, price: string): QuoterOrder => ({
  externalId: `${side}-${level}`,
  side,
  level,
  price,
  qty: "1",
  leaves: "1",
  executed: "0",
  status: "ACTIVE",
});

const take = (side: "BUY" | "SELL", edgeBps: number | null, thresholdBps: number, extra: Partial<QuoterTakeSide> = {}): QuoterTakeSide => ({
  side,
  kind: "takeout",
  enabled: true,
  price: "100",
  qty: "1",
  edgeBps,
  thresholdBps,
  size: "1",
  blocker: "no edge",
  ...extra,
});

const book = (extra: Partial<QuoterBookSummary>) =>
  ({ market: { symbol: "TSLA-USDC", quoteSymbol: "USDC" }, state: "quoting", reference: "100", ...extra }) as QuoterBookSummary;

describe("quotingRow", () => {
  it("lays the book's best quotes against the exchange's, in bps of the EBBO mid", () => {
    const r = quotingRow(
      book({
        bestBid: "99.9",
        bestAsk: "100.1",
        mid: "99.98",
        skewBps: 2,
        skewMaxBps: 8,
        quotes: [quote("BUY", 0, "99.9"), quote("BUY", 1, "99.8"), quote("SELL", 0, "100.15"), quote("SELL", 1, "100.3"), quote("SELL", 2, "100.5")],
      }),
    );
    expect([r.bboBid, r.bboAsk, r.myBid, r.myAsk, r.bids, r.asks]).toEqual([99.9, 100.1, 99.9, 100.15, 2, 3]);
    expect(r.bboMid).toBeCloseTo(100, 9);
    expect(r.bboSpreadBps).toBeCloseTo(20, 6);
    expect(r.quoteSpreadBps).toBeCloseTo(25, 6);
    expect(r.bidBehindBps).toBe(0);
    expect(r.askBehindBps).toBeCloseTo(5, 6);
    expect(r.skewLean).toBeCloseTo(0.25, 9);
    expect(r.known).toBe(true);
  });

  it("leaves what it can't know blank: no EBBO, no quotes, no skew cap, an older quoter", () => {
    const r = quotingRow(book({}));
    expect([r.bboBid, r.bboMid, r.myBid, r.bboSpreadBps, r.quoteSpreadBps, r.skewLean, r.take]).toEqual([null, null, null, null, null, null, null]);
    expect(r.known).toBe(false);
  });
});

describe("the BBO mid against the mark", () => {
  it("is measured in bps of the reference, not the skewed mid", () => {
    const r = quotingRow(book({ reference: "100", mid: "99", bestBid: "100.2", bestAsk: "100.4" }));
    expect(r.mark).toBe(100);
    expect(r.driftBps).toBeCloseTo(30, 6);
    expect(quotingRow(book({ bestBid: "100" })).driftBps).toBeNull();
  });

  it("is tinted by side from 10 bps, and more from 25", () => {
    expect([null, 9.9, -9.9, 10, 25, -10, -68].map(driftTone)).toEqual(["none", "none", "none", "over", "farOver", "under", "farUnder"]);
  });
});

describe("gauge", () => {
  it("measures the edge against what a take needs", () => {
    const g = gauge(take("SELL", 3, 12));
    expect([g.closeness, g.shortBps, g.would]).toEqual([0.25, 9, false]);
  });

  it("is there, and past it, when nothing blocks it", () => {
    const g = gauge(take("BUY", 18, 12, { blocker: undefined }));
    expect(g.closeness).toBeCloseTo(1.5, 9);
    expect(g.would).toBe(true);
  });

  it("counts a negative edge or none as nowhere near", () => {
    expect(gauge(take("BUY", -4, 12)).closeness).toBe(0);
    expect(gauge(take("BUY", null, 12)).shortBps).toBeNull();
  });
});

describe("stockTone", () => {
  it("is green to the refill level, yellow to the trigger, then red", () => {
    const s = { have: "1", target: "2", basis: "maxPosition" as const, lowPct: 20, refillPct: 70 };
    expect([100, 70, 69.6, 69, 20.1, 20, 0].map((leftPct) => stockTone({ ...s, leftPct }))).toEqual(["ok", "ok", "ok", "warn", "warn", "high", "high"]);
  });
});

describe("topUpGauge", () => {
  const now = Date.parse("2026-12-04T12:00:00Z");
  const base = { enabled: true, gonePct: 92, triggerPct: 80, maxPremiumBps: 50, blocker: "" };

  it("is off when the book's top-up is", () => {
    const g = topUpGauge({ ...base, enabled: false }, now);
    expect(g.state).toBe("off");
    expect(g.text).toBe("off");
    expect(g.rank).toBeUndefined();
  });

  it("says when there's enough inventory left", () => {
    const g = topUpGauge({ ...base, gonePct: 47 }, now);
    expect(g).toMatchObject({ state: "below", text: "stocked", gone: 0.47, trigger: 0.8 });
  });

  it("says why when the inventory can't be told", () => {
    expect(topUpGauge({ ...base, gonePct: null, blocker: "set Quoting inventory" }, now)).toMatchObject({ state: "below", text: "set Quoting inventory" });
  });

  it("shows the last quote's ask against the most allowed, and the next check", () => {
    const g = topUpGauge(
      {
        ...base,
        blocker: "next check in 18s",
        nextCheckAt: "2026-12-04T12:00:18Z",
        last: { time: "2026-12-04T11:59:48Z", spend: "10", qty: "0.08", price: "125.5", cefiAsk: "125.1", edgeBps: -31.4, askBps: 71.4, bought: false, decision: "not buying" },
      },
      now,
    );
    expect(g.state).toBe("checking");
    expect(g.text).toBe("ask +71 / 50 bps · 18s");
    expect(g.title).toContain("Last quote 12s ago: not buying");
  });

  it("names the stage of a buy under way, and ranks it first", () => {
    const g = topUpGauge(
      { ...base, current: { orderId: "1", stage: "buying on DeFi", startedAt: "", spend: "43", qty: "0.62", price: "68.9", cefiAsk: "69.9", edgeBps: 142 } },
      now,
    );
    expect(g).toMatchObject({ state: "active", text: "buying 0.62…" });
    expect(g.rank).toBeGreaterThan(topUpGauge(base, now).rank!);
  });
});

describe("arbGauge", () => {
  const now = Date.parse("2026-12-05T12:00:00Z");
  const side = { price: "101", gapBps: 20, stoodSecs: null, qty: "0", usd: "0", blocker: "CeFi bid 20 bps over the reference; needs 35" };
  const quiet = { price: "99.9", gapBps: -10, stoodSecs: null, qty: "0", usd: "0", blocker: "CeFi ask −10 bps under the reference; needs 35" };
  const base: QuoterArbView = {
    enabled: true, available: true, thresholdBps: 35, takerFeeBps: 0, defiFeeBps: 5, lingerSecs: 10,
    sell: side, buy: quiet, near: "SELL", blocker: side.blocker,
  };

  it("is off when the book's arb is", () => {
    expect(arbGauge({ ...base, enabled: false }, now)).toMatchObject({ state: "off", text: "off", rank: undefined });
  });

  it("shows the nearer side past the reference against the threshold while under it", () => {
    const g = arbGauge(base, now);
    expect(g).toMatchObject({ state: "below", side: "bid", text: "bid 20 / 35 bps" });
    expect(g.closeness).toBeCloseTo(20 / 35);
    expect(arbGauge({ ...base, sell: { ...side, gapBps: null, price: null } }, now).text).toBe("no bid");
    const ask = arbGauge({ ...base, near: "BUY", buy: { ...quiet, gapBps: 25 } }, now);
    expect(ask).toMatchObject({ side: "ask", text: "ask 25 / 35 bps" });
    expect(ask.title).toContain("CeFi ask 25.0 bps under the reference");
  });

  it("counts the linger once past, then the next check", () => {
    const over = { ...base, sell: { ...side, gapBps: 80, qty: "0.0022", usd: "96.28" } };
    const l = arbGauge({ ...over, sell: { ...over.sell, stoodSecs: 3.4 }, blocker: "bid has stood 3s of 10s" }, now);
    expect(l).toMatchObject({ state: "lingering", text: "bid 80 / 35 bps · 3/10s", closeness: 1 });
    const c = arbGauge({ ...over, sell: { ...over.sell, stoodSecs: 12 }, blocker: "next DeFi check in 4s", nextCheckAt: "2026-12-05T12:00:04Z" }, now);
    expect(c).toMatchObject({ state: "checking", text: "bid 80 / 35 bps · 4s" });
    expect(c.rank!).toBeGreaterThan(l.rank!);
    expect(arbGauge({ ...over, blocker: "no base free on CeFi" }, now)).toMatchObject({ state: "held", text: "no base free on CeFi" });
    const ask = arbGauge({ ...base, near: "BUY", buy: { ...quiet, gapBps: 90, stoodSecs: 2 }, blocker: "ask has stood 2s of 10s" }, now);
    expect(ask).toMatchObject({ state: "lingering", text: "ask 90 / 35 bps · 2/10s" });
  });

  it("names an arb under way, either way, and ranks it first", () => {
    expect(arbGauge({ ...base, stage: "buying on CeFi" }, now)).toMatchObject({ state: "active", text: "buying on CeFi…" });
    const buy = arbGauge(
      { ...base, current: { kind: "arb defi buy", orderId: "1", stage: "buying on DeFi", startedAt: "", spend: "96", qty: "0.0022", price: "43720", cefiAsk: "44091", edgeBps: 80 } },
      now,
    );
    expect(buy.text).toBe("buying 0.0022 on DeFi…");
    const sell = arbGauge(
      { ...base, current: { kind: "arb defi sell", orderId: "2", stage: "selling on DeFi", startedAt: "", spend: "97.7", qty: "0.0021", price: "46587", cefiAsk: "46216", edgeBps: 75 } },
      now,
    );
    expect(sell.text).toBe("selling 0.0021 on DeFi…");
    expect(buy.rank!).toBeGreaterThan(arbGauge({ ...base, sell: { ...side, gapBps: 80, stoodSecs: 12 }, blocker: "" }, now).rank!);
  });
});
