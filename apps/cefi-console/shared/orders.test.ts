import { describe, expect, it } from "vitest";
import { compareNs, fromDropcopy, fromGateway, fromRest, mergeOrder } from "./orders.ts";

const dropcopy = {
  order_id: "1",
  symbol: "TSLA-USDC",
  side: "BUY" as const,
  order_type: "LIMIT" as const,
  time_in_force: "GTC" as const,
  status: "ACTIVE" as const,
  price: "380",
  quantity: "1",
  leaves_qty: "1",
  executed_qty: "0",
  executed_vwap: "0",
  event_type: "NEW" as const,
  timestamp: "1795039483539000000",
};

describe("orders", () => {
  it("maps a REST order, preferring modify_info for the current terms", () => {
    const row = fromRest(
      {
        id: "9",
        status: "ACTIVE",
        order_info: { instrument_id: "77", qty: "1", price: "100", side: "SELL", type: "LIMIT", tif: "GTC" },
        modify_info: { new_qty: "2", new_price: "101" },
        leaves_qty: "2",
        executed_qty: "0",
        executed_vwap: "0",
        timestamp: "1795039483000000000",
        update_timestamp: "1795039484000000000",
      },
      (id) => (id === "77" ? "NVDA-USDC" : undefined),
    );
    expect(row).toMatchObject({ orderId: "9", symbol: "NVDA-USDC", qty: "2", price: "101", vwap: undefined, updatedNs: "1795039484000000000" });
  });

  it("never lets an older view overwrite a newer one, and keeps the earliest created time", () => {
    const newer = fromDropcopy({ ...dropcopy, status: "FILLED", executed_qty: "1", leaves_qty: "0", timestamp: "1795039490000000000" });
    const older = fromDropcopy({ ...dropcopy, timestamp: "1795039483539000000" });
    const merged = mergeOrder(newer, older);
    expect(merged.status).toBe("FILLED");
    expect(merged.createdNs).toBe("1795039483539000000");
    expect(mergeOrder(older, newer).status).toBe("FILLED");
  });

  it("takes exec inst flags from REST, and a later DROPCOPY update (which has none) keeps them", () => {
    const rest = (flags?: string[]) =>
      fromRest(
        { id: "1", status: "ACTIVE", order_info: { instrument_id: "77", qty: "1", price: "380", side: "BUY", exec_inst_flags: flags }, timestamp: "1795039483000000000" },
        () => "TSLA-USDC",
      )!;
    expect(rest(["ALO"]).execInst).toEqual(["ALO"]);
    expect(rest(undefined).execInst).toEqual([]);
    expect(fromDropcopy(dropcopy).execInst).toBeUndefined();
    const merged = mergeOrder(rest(["ALO"]), fromDropcopy({ ...dropcopy, event_type: "TRADE", timestamp: "1795039490000000000" }));
    expect(merged.execInst).toEqual(["ALO"]);
    // REST read after a newer stream update (a modify, say): its flags still land.
    const streamed = fromDropcopy({ ...dropcopy, event_type: "MODIFIED", timestamp: "1795039490000000000" });
    expect(mergeOrder(streamed, rest(["ALO"])).execInst).toEqual(["ALO"]);
    expect(mergeOrder(streamed, rest(["ALO"])).lastEvent).toBe("MODIFIED");
  });

  it("compares nanosecond strings numerically", () => {
    expect(compareNs("999", "1000")).toBeLessThan(0);
    expect(compareNs("1795039490000000001", "1795039490000000000")).toBeGreaterThan(0);
  });
});

describe("fromGateway", () => {
  const bought = {
    order_id: "d1",
    asset_id: "antc-defi",
    base_asset: "ANTC",
    quote_asset: "USDC",
    type: "market" as const,
    side: "buy" as const,
    qty: "216.70",
    qty_unit: "quote" as const,
    executed_qty: "1.7083",
    leaves_qty: "0",
    executed_vwap: "126.85",
    fee: "0.4334",
    explorer_url: "https://basescan.org/tx/0xabc",
    status: "complete" as const,
    created_at: "2026-12-05T21:11:00Z",
    updated_at: "2026-12-05T21:11:04Z",
  };

  it("makes a filled DeFi order, on its CeFi book, and one fill at the average price", () => {
    const rows = fromGateway(bought, (id) => (id === "antc-defi" ? "ANTC-USDC" : undefined))!;
    expect(rows.order).toMatchObject({
      orderId: "d1",
      symbol: "ANTC-USDC",
      side: "BUY",
      type: "MARKET",
      status: "FILLED",
      qty: "1.7083",
      executedQty: "1.7083",
      leavesQty: "0",
      vwap: "126.85",
      venue: "defi",
      text: "spend 216.70 USDC",
      updatedNs: "1796505064000000000",
    });
    expect(rows.fill).toMatchObject({ id: "defi:d1", price: "126.85", qty: "1.7083", venue: "defi", explorerUrl: "https://basescan.org/tx/0xabc" });
    // 0.4334 on 216.70 of notional is 20 bps.
    expect(Number(rows.fill!.feeBps)).toBeCloseTo(20, 1);
  });

  it("rounds the gateway's full-precision amounts for the tables", () => {
    const rows = fromGateway({ ...bought, executed_qty: "1.70826333", executed_vwap: "126.85012345" }, () => undefined)!;
    expect(rows.fill).toMatchObject({ qty: "1.7083", price: "126.85" });
    const small = fromGateway({ ...bought, executed_qty: "22.23695905", executed_vwap: "0.0854432178" }, () => undefined)!;
    expect(small.fill).toMatchObject({ qty: "22.237", price: "0.0854432" });
    expect(fromGateway({ ...bought, executed_qty: "0.000123456" }, () => undefined)!.fill!.qty).toBe("0.0001235");
  });

  it("falls back to the order's own pair, and makes no fill for a failed order", () => {
    const rows = fromGateway({ ...bought, executed_qty: "0", executed_vwap: "0", status: "failed", failure_reason: "slippage" }, () => undefined)!;
    expect(rows.order).toMatchObject({ symbol: "ANTC-USDC", status: "REJECTED", text: "slippage" });
    expect(rows.fill).toBeUndefined();
  });
});
