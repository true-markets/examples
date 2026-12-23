import { describe, expect, it } from "vitest";
import type { QuoterDeskStatus } from "../../shared/api.ts";
import { openPnl, unwind, vwapDecimals, vwapGap, vwapTitle } from "./open-pnl.ts";

const book = (base: string, position: string, extra: Record<string, unknown> = {}) => ({
  market: { symbol: `${base}-USDC`, baseSymbol: base, quoteSymbol: "USDC", baseAssetId: base.toLowerCase(), quoteAssetId: "usdc" },
  position,
  avgCost: "100",
  positionSince: "2026-11-22T14:05:00Z",
  reference: "101",
  realizedPnl: "0",
  unrealizedPnl: "0",
  ...extra,
});

const desk = (books: ReturnType<typeof book>[], balances: { assetId: string; symbol: string; spendable: string; price: string | null }[] = []) =>
  ({ books, balances, totals: [{ quote: "USDC", unrealizedPnl: "-0.35", realizedPnl: "1.2", fees: "0.1" }] }) as unknown as QuoterDeskStatus;

describe("openPnl", () => {
  it("marks each book's own position to its reference, biggest first", () => {
    const r = openPnl(
      desk([book("TSLA", "-0.025", { unrealizedPnl: "-0.001" }), book("AMZNC", "0.343", { avgCost: "256.904", reference: "255.88", unrealizedPnl: "-0.351" })]),
    );
    expect(r.rows.map((x) => x.symbol)).toEqual(["AMZNC-USDC", "TSLA-USDC"]);
    expect(r.rows[0]!.open).toBe(-0.351);
    expect(r.rows[0]!.moveBps).toBeCloseTo(-39.86, 1);
    expect(r.rows[0]!.move).toBeCloseTo(-1.024, 6);
    expect(r.totals).toEqual([{ quote: "USDC", open: -0.35, realized: 1.2, fees: 0.1, net: 1.2 - 0.35 - 0.1 }]);
  });

  it("gives each book the account's holding beyond the books as its starting position", () => {
    const r = openPnl(desk([book("AMZNC", "0.343")], [{ assetId: "amznc", symbol: "AMZNC", spendable: "0.52", price: "255.88" }]));
    expect(r.rows[0]!.starting).toBeCloseTo(0.177, 9);
    expect(r.rows[0]!.sharedStart).toBe(false);
  });

  it("counts a book that sold out of holdings as negative, starting from what was there", () => {
    const r = openPnl(desk([book("TSLA", "-0.025")], [{ assetId: "tsla", symbol: "TSLA", spendable: "0.975", price: "387" }]));
    expect(r.rows[0]!.starting).toBe(1);
    expect(r.rows[0]!.position).toBe(-0.025);
  });

  it("lists flat and unpriced books after the rest, with nothing to mark", () => {
    const r = openPnl(desk([book("NVDA", "0", { realizedPnl: "0.4" }), book("PLTRC", "0.12", { reference: null }), book("AMZNC", "0.343")]));
    expect(r.rows.map((x) => [x.symbol, x.status])).toEqual([
      ["AMZNC-USDC", "counted"],
      ["PLTRC-USDC", "no-reference"],
      ["NVDA-USDC", "flat"],
    ]);
    const flat = r.rows[2]!;
    expect([flat.avgCost, flat.moveBps, flat.realized]).toEqual([null, null, 0.4]);
    expect(r.rows[1]!.mark).toBeNull();
  });

  it("marks the starting position shared when two books trade the same asset", () => {
    const b2 = { ...book("TSLA", "0.5"), market: { ...book("TSLA", "0").market, symbol: "TSLA-USDT" } };
    const r = openPnl(desk([book("TSLA", "0.25"), b2], [{ assetId: "tsla", symbol: "TSLA", spendable: "1", price: "387" }]));
    expect(r.rows.map((x) => [x.starting, x.sharedStart])).toEqual([
      [0.25, true],
      [0.25, true],
    ]);
  });

  it("leaves the starting position blank when the account's balance isn't known, and the move for an older quoter", () => {
    const r = openPnl(desk([book("TSLA", "1", { avgCost: undefined })]));
    expect(r.rows[0]!.starting).toBeNull();
    expect(r.rows[0]!.moveBps).toBeNull();
  });

  it("nets fees off realized plus open, and passes on the exit and the room left", () => {
    const r = openPnl(
      desk([
        book("AMZNC", "0.3", {
          realizedPnl: "2",
          unrealizedPnl: "-0.5",
          fees: "0.25",
          reference: "250",
          exit: { price: "249", qty: "0.2", value: "49.8", pnl: "-0.6", levels: 2, source: "depth" },
          limit: { max: "0.4", buyRoom: "0.1", sellRoom: "0.7" },
        }),
      ]),
    );
    const row = r.rows[0]!;
    expect(row.net).toBeCloseTo(1.25, 9);
    // Selling 0.2 at 249 against a 250 mark: $0.20 and 40 bps worse.
    expect(row.exit).toMatchObject({ price: 249, value: 49.8, pnl: -0.6, partialQty: 0.2, levels: 2, topOnly: false });
    expect(row.exit?.unwindUsd).toBeCloseTo(-0.2, 9);
    expect(row.exit?.unwindBps).toBeCloseTo(-40, 9);
    expect(row.inventory?.used).toBeCloseTo(0.75, 9);
    expect(row.inventory?.lean).toBeCloseTo(0.75, 9);
    expect([row.inventory?.left, row.inventory?.leftUsd]).toEqual([0.1, 25]);
  });

  it("uses the room to sell for a short, and leaves fees blank for an older quoter", () => {
    const r = openPnl(desk([book("TSLA", "-0.1", { reference: "400", limit: { max: "0.4", buyRoom: "0.5", sellRoom: "0.3" } })]));
    expect(r.rows[0]!.inventory?.left).toBe(0.3);
    expect(r.rows[0]!.inventory?.lean).toBeCloseTo(-0.25, 9); // a quarter of the way to the limit short
    expect(r.rows[0]!.fees).toBeNull();
    expect(r.rows[0]!.exit).toBeNull();
  });

  it("counts a short's unwind as worse when it buys back above the mark, and blank with no mark", () => {
    const u = unwind(-2, 100, 100.5, 2);
    expect(u.unwindUsd).toBeCloseTo(-1, 9);
    expect(u.unwindBps).toBeCloseTo(-50, 9);
    expect(unwind(1, null, 100, 1)).toEqual({ unwindUsd: null, unwindBps: null });
  });
});

describe("openPnl VWAPs", () => {
  it("passes each book's through, with one decimal more than its prices, and null when unknown", () => {
    const v = { buy: { qty: "2", price: "100.5" }, sell: null, since: "2026-12-22T00:00:00Z" };
    const [a, old] = openPnl(desk([book("AMZNC", "1", { vwap: null, vwap24h: v, bestBid: "101.123", bestAsk: "101.2", unrealizedPnl: "1" }), book("TSLA", "1")])).rows;
    expect([a!.vwap, a!.vwap24h, a!.vwapDecimals]).toEqual([null, v, 4]);
    expect([old!.vwap, old!.vwap24h]).toEqual([null, null]);
    expect(vwapTitle(v, "AMZNC", 2)).toContain("bought 2 AMZNC at 100.50, nothing sold");
  });
});

describe("vwapDecimals", () => {
  it("is one past the book's prices, capped where the price is a dollar or more", () => {
    expect([vwapDecimals("391.46"), vwapDecimals("665.97364612"), vwapDecimals("0.04011"), vwapDecimals(null)]).toEqual([3, 4, 6, 2]);
  });
});

describe("vwapGap", () => {
  const side = (price: string) => ({ qty: "1", price });
  it("is the average sale over the average buy", () => {
    const g = vwapGap({ buy: side("150.3"), sell: side("132.63"), since: "" })!;
    expect(g.usd).toBeCloseTo(-17.67);
    expect(g.bps).toBeCloseTo(-1175.6, 1);
  });
  it("needs both sides", () => {
    expect(vwapGap({ buy: side("150"), sell: null, since: "" })).toBeNull();
  });
});
