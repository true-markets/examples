import { describe, expect, it } from "vitest";
import { ordersCollection } from "./db.ts";
import { store } from "./store.ts";

describe("tape", () => {
  it("starts a book with its last trade, then stamps live trades on arrival", () => {
    const last = "1795014441147571791";
    const ebbo = { symbol: "MSTRC-USDC", info: { last_trade: { price: "93.5", qty: "0.01", timestamp: last } } };
    store.handle({ seqnum: "1", channel: "EBBO", update: "SNAPSHOT", data: ebbo });
    // A second snapshot (after a reconnect) doesn't add it again.
    store.handle({ seqnum: "2", channel: "EBBO", update: "SNAPSHOT", data: ebbo });
    expect(store.tape.get("MSTRC-USDC")).toMatchObject([{ source: "last", timestampNs: last }]);

    // Shaped like the live feed: the exchange sends timestamp "0".
    const before = Date.now();
    store.handle({
      seqnum: "684",
      channel: "TRADE",
      update: "UPDATE",
      data: { match_id: "4266", taking_side: "BUY", info: { price: "93.598", qty: "0.017", timestamp: "0" }, symbol: "MSTRC-USDC" },
    });
    const [newest] = store.tape.get("MSTRC-USDC")!;
    expect(newest).toMatchObject({ id: "4266", source: "live", price: "93.598" });
    expect(Number(BigInt(newest!.timestampNs) / 1_000_000n)).toBeGreaterThanOrEqual(before);
    expect(store.allTrades()[0]?.id).toBe("4266");
  });
});

describe("fills", () => {
  const live = (order: string, ts: string) => ({ id: `live:${order}:${ts}`, orderId: order, symbol: "SPCXC-USDC", side: "SELL" as const, price: "144.988", qty: "0.01", timestampNs: ts });
  const rest = (match: string, order: string, ts: string) => ({ ...live(order, ts), id: `${match}:${order}`, liquidity: "MAKER" as const, feeBps: "0" });

  it("replaces a streamed fill with its REST version even when the timestamps differ slightly", () => {
    store.seedFills([]);
    // Shaped like the duplicate seen live: the same fill, timestamps a fraction of a millisecond apart.
    store.fills.unshift(live("O1", "1795095084955900000"));
    store.mergeFills([rest("M1", "O1", "1795095084955200000")]);
    expect(store.fills).toHaveLength(1);
    expect(store.fills[0]).toMatchObject({ id: "M1:O1", liquidity: "MAKER" });
  });

  it("pairs identical partial fills one to one, and keeps the ones REST doesn't have yet", () => {
    store.seedFills([]);
    store.fills.unshift(live("O2", "1795095090000000000"), live("O2", "1795095090500000000"));
    store.mergeFills([rest("M2", "O2", "1795095090000100000")]);
    expect(store.fills.map((f) => f.id).sort()).toEqual(["M2:O2", "live:O2:1795095090500000000"].sort());
    // A full reseed keeps REST's record and the still-unmatched streamed fill.
    store.seedFills([rest("M2", "O2", "1795095090000100000"), rest("M3", "O2", "1795095090500300000")]);
    expect(store.fills.map((f) => f.id).sort()).toEqual(["M2:O2", "M3:O2"]);
  });
});

describe("orders after a reconnect", () => {
  const order = (id: string, ts: string, status: "ACTIVE" | "FILLED" = "ACTIVE") =>
    ({ order_id: id, symbol: "TSLA-USDC", side: "BUY", order_type: "LIMIT", time_in_force: "GTC", status, price: "390", quantity: "0.1", timestamp: ts }) as const;
  const dropcopy = (update: "SNAPSHOT" | "UPDATE", o: ReturnType<typeof order>) => store.handle({ seqnum: "1", channel: "DROPCOPY", update, data: o });
  const complete = () => store.handle({ seqnum: "1", channel: "DROPCOPY", update: "SNAPSHOT_COMPLETE", item: "CLIENT/x" });

  it("closes an order the new snapshot leaves out, so pulled quotes don't stay open beside their replacements", () => {
    store.beginDropcopySnapshot();
    dropcopy("SNAPSHOT", order("old", "1000"));
    complete();
    // The line drops; the quoter pulls "old" and places "new" while we're away.
    store.beginDropcopySnapshot();
    dropcopy("UPDATE", order("placed-during", "3000"));
    dropcopy("SNAPSHOT", order("new", "2000"));
    complete();
    expect(store.orders.get("old")?.status).toBe("CANCELED");
    expect(store.orders.get("new")?.status).toBe("ACTIVE");
    expect(store.orders.get("placed-during")?.status).toBe("ACTIVE");
    // REST can still say it filled instead: its newer timestamp wins.
    store.seedOrders([{ ...store.orders.get("old")!, status: "FILLED", updatedNs: "1500" }]);
    expect(store.orders.get("old")?.status).toBe("FILLED");
  });

  it("closes everything when the snapshot is empty", () => {
    store.beginDropcopySnapshot();
    complete();
    expect([...store.orders.values()].filter((o) => o.status === "ACTIVE")).toEqual([]);
  });
});

describe("quoter pending", () => {
  const order = (id: string, status: "ACTIVE" | "FILLED") => ({
    orderId: id, symbol: "TSLA-USDC", side: "BUY" as const, type: "LIMIT" as const, tif: "GTC" as const, status,
    price: "380", qty: "1", leavesQty: "1", executedQty: "0", createdNs: "1795039483539000000", updatedNs: "1795039483539000000",
  });

  it("puts the quoter's in-flight modify in an open order's status label, and takes it out again", async () => {
    store.seedOrders([order("Q1", "ACTIVE"), order("Q2", "FILLED")]);
    store.setQuoterPending(new Map([["Q1", { status: "MODIFY_PENDING", ms: 1200 }], ["Q2", { status: "CANCEL_PENDING", ms: 1200 }]]));
    await new Promise((r) => setTimeout(r, 60));
    const label = (id: string) => [...ordersCollection.values()].find((o) => o.orderId === id)?.statusLabel;
    expect(label("Q1")).toBe("MODIFY PENDING");
    expect(label("Q2")).toBe("FILLED"); // done at the exchange: its word wins
    store.setQuoterPending(new Map());
    await new Promise((r) => setTimeout(r, 60));
    expect(label("Q1")).toBe("ACTIVE");
  });
});
