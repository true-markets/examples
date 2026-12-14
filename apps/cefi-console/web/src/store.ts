// The live state the WebSocket keeps current: your orders, your fills, and per-symbol books, top of
// book, instrument stats and the trade tape. Components read it through the hooks at the bottom, and
// redraw at most once per animation frame however fast messages arrive.

import { useMemo, useSyncExternalStore } from "react";
import type { DefiHistory, FillRow, OrderRow } from "../../shared/api.ts";
import { OrderBook } from "../../shared/book.ts";
import { fromDropcopy, isOpen, mergeOrder } from "../../shared/orders.ts";
import { fills, orders, toFillRecord, toOrderRecord } from "./db.ts";
import type { QuoterPending } from "./quoter-pending.ts";
import type { DropcopyOrder, EbboData, InstrumentData, ServerMessage, TradeData } from "../../shared/wire.ts";

export type Slice = "orders" | "fills" | "defi" | "market" | "conn";

export interface ConnState {
  socket: "connecting" | "open" | "closed";
  auth?: string;
  message?: string;
  lastMessageAt: number;
  reconnects: number;
}

export interface TapeTrade {
  id: string;
  symbol: string;
  side: "BUY" | "SELL";
  price: string;
  qty: string;
  timestampNs: string;
  // "last": the book's last trade from before you opened the console (from its top-of-book
  // snapshot), so the tape isn't blank on books that rarely trade.
  source: "live" | "last";
}

const TAPE_LIMIT = 200;
const FILL_LIMIT = 2000;

class Store {
  readonly orders = new Map<string, OrderRow>();
  // When this browser last saw each order change, to flash rows that just moved.
  readonly touchedAt = new Map<string, number>();
  fills: FillRow[] = [];
  // DeFi orders and their fills, read from the gateway every so often (see useDefiHistory). They go
  // into the tables' collections alongside the CeFi rows, but stay out of orders and fills above,
  // which the books, open-order counts and cancels work from.
  defi: DefiHistory = { orders: [], fills: [] };
  // The quoter's in-flight modifies and cancels, by exchange order id (see setQuoterPending).
  quoterPending = new Map<string, QuoterPending>();
  readonly books = new Map<string, OrderBook>();
  readonly ebbo = new Map<string, EbboData>();
  readonly instruments = new Map<string, InstrumentData>();
  readonly tape = new Map<string, TapeTrade[]>();
  conn: ConnState = { socket: "connecting", lastMessageAt: 0, reconnects: 0 };

  private versions: Record<Slice, number> = { orders: 0, fills: 0, defi: 0, market: 0, conn: 0 };
  private dirty = new Set<Slice>();
  private dirtyOrders = new Set<string>();
  // Orders the drop copy has mentioned since it (re)subscribed, until its snapshot completes.
  private dropcopySeen: Set<string> | null = null;
  private listeners = new Set<() => void>();
  private scheduled = false;
  // Symbols whose books we subscribe to; a snapshot for any other (one you just switched away
  // from, still in flight) is ignored. Kept by the feed client.
  depthWanted = new Set<string>();
  // Called when a fill streams in, so its liquidity and fee can be fetched from REST.
  onLiveFill: () => void = () => {};
  // An open order came in on the stream with its exec inst flags unknown (DROPCOPY doesn't carry them).
  onUnknownExecInst: () => void = () => {};
  // Flags for orders this console placed, kept until the order shows up.
  private placedExecInst = new Map<string, string[]>();
  // Set by the feed client: asks for a fresh DEPTH snapshot after a skipped sequence number.
  onBookGap: (symbol: string) => void = () => {};

  version(slice: Slice): number {
    return this.versions[slice];
  }

  subscribe = (fn: () => void): (() => void) => {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  };

  changed(slice: Slice): void {
    this.dirty.add(slice);
    if (this.scheduled) return;
    this.scheduled = true;
    const run = () => {
      this.scheduled = false;
      // Mirror what changed into the DB collections the tables query, one batch per frame.
      if (this.dirtyOrders.size) {
        orders.mirror.upsert([...this.dirtyOrders].flatMap((id) => {
          const o = this.orders.get(id);
          return o ? [toOrderRecord(o, this.quoterPending.get(id)?.status)] : [];
        }));
        this.dirtyOrders.clear();
      }
      if (this.dirty.has("defi")) orders.mirror.upsert(this.defi.orders.map((o) => toOrderRecord(o)));
      if (this.dirty.has("fills") || this.dirty.has("defi")) fills.mirror.replaceAll([...this.fills, ...this.defi.fills].map(toFillRecord));
      for (const s of this.dirty) this.versions[s]++;
      this.dirty.clear();
      for (const l of this.listeners) l();
    };
    if (typeof requestAnimationFrame === "function" && typeof document !== "undefined" && !document.hidden) requestAnimationFrame(run);
    else setTimeout(run, 50);
  }

  // ---------- seeding from REST ----------

  seedOrders(rows: OrderRow[]): void {
    for (const row of rows) {
      this.orders.set(row.orderId, mergeOrder(this.orders.get(row.orderId), row));
      this.dirtyOrders.add(row.orderId);
    }
    this.changed("orders");
  }

  // Re-mirrors only the orders whose quoter status changed, so the Status column's filter and
  // choices follow it; the wait itself ticks every second and is read live by the cell.
  setQuoterPending(next: Map<string, QuoterPending>): void {
    const prev = this.quoterPending;
    this.quoterPending = next;
    let any = false;
    for (const id of new Set([...prev.keys(), ...next.keys()])) {
      if (prev.get(id)?.status === next.get(id)?.status || !this.orders.has(id)) continue;
      this.dirtyOrders.add(id);
      any = true;
    }
    if (any) this.changed("orders");
  }

  setDefi(h: DefiHistory): void {
    this.defi = h;
    this.changed("defi");
  }

  // The full REST history: it replaces what REST said before. Streamed fills it already has are
  // dropped; the rest stay until REST catches up.
  seedFills(rows: FillRow[]): void {
    this.combineFills(rows);
  }

  // The newest page of REST fills: adds to what is known, and replaces streamed fills it covers.
  mergeFills(rows: FillRow[]): void {
    const rest = new Map(this.fills.filter((f) => !isLive(f)).map((f) => [f.id, f]));
    for (const r of rows) rest.set(r.id, r);
    this.combineFills([...rest.values()]);
  }

  // REST fills are the record: they carry the liquidity flag and fee that a streamed (DROPCOPY)
  // fill lacks. A streamed fill is replaced by its REST version, matched on order, price and size
  // within 5 s, since the two timestamps differ slightly. Matching is one to one, so two identical
  // partial fills of one order are each paired with their own REST row.
  private combineFills(rest: FillRow[]): void {
    const unclaimed = [...rest];
    const live = this.fills.filter((f) => {
      if (!isLive(f)) return false;
      const i = unclaimed.findIndex((r) => sameFill(f, r));
      if (i < 0) return true;
      unclaimed.splice(i, 1);
      return false;
    });
    this.fills = [...live, ...rest].sort((a, b) => (a.timestampNs < b.timestampNs ? 1 : -1)).slice(0, FILL_LIMIT);
    this.changed("fills");
  }

  // ---------- WebSocket messages ----------

  handle(msg: ServerMessage): void {
    this.conn.lastMessageAt = Date.now();
    switch (msg.channel) {
      case "DROPCOPY":
        if (msg.update === "SNAPSHOT_COMPLETE") this.endDropcopySnapshot();
        else {
          if (msg.update === "SNAPSHOT") this.dropcopySeen ??= new Set();
          this.dropcopySeen?.add(msg.data.order_id);
          this.applyOrder(msg.data);
        }
        return;
      case "DEPTH": {
        if (msg.update === "SNAPSHOT_COMPLETE") return;
        const symbol = msg.data.symbol;
        let book = this.books.get(symbol);
        // A book starts from a snapshot. Updates without one (still in flight after an unsubscribe)
        // are dropped.
        if (!book) {
          if (msg.update !== "SNAPSHOT" || !this.depthWanted.has(symbol)) return;
          this.books.set(symbol, (book = new OrderBook(symbol)));
        }
        if (!book.apply(msg.update, msg.data, msg.seqnum)) this.onBookGap(symbol);
        this.changed("market");
        return;
      }
      case "EBBO":
        if (msg.update !== "SNAPSHOT_COMPLETE") {
          this.ebbo.set(msg.data.symbol, msg.data);
          // The exchange sends no trade history on subscribe; the snapshot's last trade is the
          // only earlier print there is, so it seeds an empty tape.
          if (msg.update === "SNAPSHOT") this.seedLastTrade(msg.data);
          this.changed("market");
        }
        return;
      case "INSTRUMENT":
        if (msg.update !== "SNAPSHOT_COMPLETE") {
          this.instruments.set(msg.data.info.symbol, msg.data);
          this.changed("market");
        }
        return;
      case "TRADE":
        if (msg.update !== "SNAPSHOT_COMPLETE") this.applyTrade(msg.data);
        return;
      case "WEBSOCKET":
        if (msg.update !== "WELCOME") {
          this.conn.auth = msg.status;
          if (msg.status === "ERROR" || msg.status === "UNAUTHORIZED" || msg.status === "INVALID" || msg.message) this.conn.message = msg.message ?? msg.status;
          else this.conn.message = undefined;
          this.changed("conn");
        }
        return;
      default:
        return;
    }
  }

  // Called when the WebSocket connects: the drop copy is about to send its snapshot again.
  beginDropcopySnapshot(): void {
    this.dropcopySeen = new Set();
  }

  // The drop copy's snapshot lists every open order. One still open here that it left out (and
  // that no update mentioned since) finished while the line was down, usually a quote the quoter
  // pulled; without this it would stay open next to its replacement until a reload. It's marked
  // canceled with its old timestamp, so the REST re-read after a reconnect can still correct it to
  // filled.
  private endDropcopySnapshot(): void {
    const seen = this.dropcopySeen ?? new Set<string>();
    this.dropcopySeen = null;
    let closed = false;
    for (const [id, o] of this.orders) {
      if (seen.has(id) || !isOpen(o.status)) continue;
      this.orders.set(id, { ...o, status: "CANCELED" });
      this.dirtyOrders.add(id);
      closed = true;
    }
    if (closed) this.changed("orders");
  }

  // The flags this console sent with an order, so it shows them before REST is read again.
  noteExecInst(orderId: string, flags: string[]): void {
    const o = this.orders.get(orderId);
    if (!o) {
      this.placedExecInst.set(orderId, flags);
      return;
    }
    if (o.execInst) return;
    this.orders.set(orderId, { ...o, execInst: flags });
    this.dirtyOrders.add(orderId);
    this.changed("orders");
  }

  private applyOrder(o: DropcopyOrder): void {
    let row = mergeOrder(this.orders.get(o.order_id), fromDropcopy(o));
    if (!row.execInst) {
      const placed = this.placedExecInst.get(row.orderId);
      if (placed) {
        row = { ...row, execInst: placed };
        this.placedExecInst.delete(row.orderId);
      } else if (isOpen(row.status)) this.onUnknownExecInst();
    }
    this.orders.set(row.orderId, row);
    this.dirtyOrders.add(row.orderId);
    this.touchedAt.set(row.orderId, Date.now());
    this.changed("orders");
    if (o.event_type === "TRADE" && o.trade_qty && o.trade_price) {
      this.fills.unshift({
        id: `live:${o.order_id}:${o.timestamp}`,
        orderId: o.order_id,
        symbol: o.symbol,
        side: o.side,
        price: o.trade_price,
        qty: o.trade_qty,
        timestampNs: o.timestamp,
      });
      if (this.fills.length > FILL_LIMIT) this.fills.length = FILL_LIMIT;
      this.changed("fills");
      this.onLiveFill();
    }
  }

  private applyTrade(t: TradeData): void {
    const list = this.tape.get(t.symbol) ?? [];
    if (list.some((x) => x.id === t.match_id)) return;
    // Live TRADE messages carry timestamp "0", so stamp them with when they arrived.
    const ts = t.info.timestamp && t.info.timestamp !== "0" ? t.info.timestamp : (BigInt(Date.now()) * 1_000_000n).toString();
    list.unshift({ id: t.match_id, symbol: t.symbol, side: t.taking_side, price: t.info.price, qty: t.info.qty, timestampNs: ts, source: "live" });
    list.sort((a, b) => (a.timestampNs < b.timestampNs ? 1 : -1));
    if (list.length > TAPE_LIMIT) list.length = TAPE_LIMIT;
    this.tape.set(t.symbol, list);
    this.changed("market");
  }

  private seedLastTrade(e: EbboData): void {
    const last = e.info.last_trade;
    if (!last?.timestamp || last.timestamp === "0" || !(Number(last.qty) > 0)) return;
    const list = this.tape.get(e.symbol) ?? [];
    if (list.length > 0) return;
    // The snapshot doesn't say which side took, so it shows as neither.
    list.push({ id: `last:${e.symbol}:${last.timestamp}`, symbol: e.symbol, side: "BUY", price: last.price, qty: last.qty, timestampNs: last.timestamp, source: "last" });
    this.tape.set(e.symbol, list);
    this.changed("market");
  }

  // Every book's tape, newest first.
  allTrades(): TapeTrade[] {
    return [...this.tape.values()].flat().sort((a, b) => (a.timestampNs < b.timestampNs ? 1 : -1));
  }

  // Forget a book we stopped subscribing to, so it can't be shown stale later.
  dropBook(symbol: string): void {
    this.books.delete(symbol);
    this.changed("market");
  }

  setConn(patch: Partial<ConnState>): void {
    Object.assign(this.conn, patch);
    this.changed("conn");
  }
}

export const store = new Store();

export function isLive(f: FillRow): boolean {
  return f.id.startsWith("live:");
}

function sameFill(live: FillRow, rest: FillRow): boolean {
  const ms = (ns: string) => (ns.length > 6 ? Number(ns.slice(0, -6)) : 0);
  return (
    live.orderId === rest.orderId &&
    Number(live.price) === Number(rest.price) &&
    Number(live.qty) === Number(rest.qty) &&
    Math.abs(ms(live.timestampNs) - ms(rest.timestampNs)) < 5_000
  );
}

// ---------- hooks ----------

export function useVersion(slice: Slice): number {
  return useSyncExternalStore(store.subscribe, () => store.version(slice));
}

export function useOrders(): OrderRow[] {
  const v = useVersion("orders");
  return useMemo(() => [...store.orders.values()], [v]);
}

export function useFills(): FillRow[] {
  const v = useVersion("fills");
  return useMemo(() => [...store.fills], [v]);
}

// DeFi orders and fills, as the gateway last listed them.
export function useDefi(): DefiHistory {
  useVersion("defi");
  return store.defi;
}

export function useConn(): ConnState {
  const v = useVersion("conn");
  return useMemo(() => ({ ...store.conn }), [v]);
}

export function useMarket(): number {
  return useVersion("market");
}
