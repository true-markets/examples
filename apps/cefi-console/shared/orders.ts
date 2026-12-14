import type { FillRow, OrderRow } from "./api.ts";
import type { DropcopyOrder, OrderStatus } from "./wire.ts";

const OPEN: ReadonlySet<OrderStatus> = new Set([
  "INITIALIZED",
  "NEW_PENDING",
  "ACTIVE",
  "CANCEL_PENDING",
  "MODIFY_PENDING",
]);

export function isOpen(status: OrderStatus): boolean {
  return OPEN.has(status);
}

// Orders the quoter keeps resting: its client order id prefix, on a book it's quoting. Canceling one
// only has the quoter put it back on its next cycle, so cancel-all leaves them to the quoter's own
// stop buttons.
export interface QuoterOwned {
  prefix: string;
  symbols: string[]; // the books the quoter is quoting
}

export function isQuoterOwned(o: { symbol: string; externalId?: string }, q: QuoterOwned | undefined): boolean {
  return !!q && !!q.prefix && !!o.externalId?.startsWith(q.prefix) && q.symbols.includes(o.symbol);
}

// Only resting, unpending orders can take a cancel or a modify.
export function isActionable(status: OrderStatus): boolean {
  return status === "ACTIVE" || status === "NEW_PENDING";
}

export function fromDropcopy(o: DropcopyOrder): OrderRow {
  return {
    orderId: o.order_id,
    externalId: o.external_id || undefined,
    instrumentId: o.instrument_id,
    symbol: o.symbol,
    side: o.side,
    type: o.order_type,
    tif: o.time_in_force,
    status: o.status,
    price: nonZero(o.price),
    qty: o.quantity,
    leavesQty: o.leaves_qty ?? "0",
    executedQty: o.executed_qty ?? "0",
    vwap: nonZero(o.executed_vwap),
    createdNs: o.timestamp,
    updatedNs: o.timestamp,
    lastEvent: o.event_type,
    text: o.text || undefined,
  };
}

// The REST order shape (OrderActive plus timestamps) from GET /v1/cefi/orders and /orders/active.
export interface RestOrder {
  id?: string;
  order_id?: string;
  status?: OrderStatus;
  external_id?: string;
  order_info?: {
    instrument_id?: string;
    qty?: string;
    price?: string;
    side?: "BUY" | "SELL";
    type?: OrderRow["type"];
    tif?: OrderRow["tif"];
    exec_inst_flags?: string[];
  };
  modify_info?: { new_qty?: string; new_price?: string };
  leaves_qty?: string;
  executed_qty?: string;
  executed_vwap?: string;
  timestamp?: string;
  update_timestamp?: string;
}

export function fromRest(o: RestOrder, symbolOf: (instrumentId: string) => string | undefined): OrderRow | undefined {
  const orderId = o.id ?? o.order_id;
  const info = o.order_info;
  if (!orderId || !info?.side || !o.status) return undefined;
  const instrumentId = info.instrument_id ?? "";
  // A modified order reports its original terms in order_info and the current ones in modify_info.
  const qty = nonZero(o.modify_info?.new_qty) ?? info.qty ?? "0";
  const price = nonZero(o.modify_info?.new_price) ?? nonZero(info.price);
  const created = o.timestamp ?? o.update_timestamp ?? "0";
  return {
    orderId,
    externalId: o.external_id || undefined,
    instrumentId,
    symbol: symbolOf(instrumentId) ?? instrumentId,
    side: info.side,
    type: info.type ?? "LIMIT",
    tif: info.tif ?? "GTC",
    status: o.status,
    price,
    qty,
    leavesQty: o.leaves_qty ?? "0",
    executedQty: o.executed_qty ?? "0",
    vwap: nonZero(o.executed_vwap),
    execInst: info.exec_inst_flags ?? [],
    createdNs: created,
    updatedNs: o.update_timestamp ?? created,
  };
}

// A DeFi order as the gateway lists it (GET /v1/gateway/orders?venue=defi).
export interface GatewayOrder {
  order_id: string;
  asset_id?: string | null;
  asset_symbol?: string | null;
  base_asset?: string;
  quote_asset?: string;
  type?: "market" | "limit";
  side?: "buy" | "sell";
  price?: string | null;
  qty?: string;
  qty_unit?: "base" | "quote";
  executed_qty?: string;
  leaves_qty?: string;
  executed_vwap?: string;
  fee?: string;
  explorer_url?: string;
  failure_reason?: string;
  status?: "initialized" | "pending" | "cancel_pending" | "complete" | "canceled" | "active" | "failed";
  created_at?: string;
  updated_at?: string;
}

const DEFI_STATUS: Record<NonNullable<GatewayOrder["status"]>, OrderStatus> = {
  initialized: "INITIALIZED",
  pending: "NEW_PENDING",
  active: "ACTIVE",
  cancel_pending: "CANCEL_PENDING",
  complete: "FILLED",
  canceled: "CANCELED",
  failed: "REJECTED",
};

// An RFC 3339 time as a nanosecond string, as the CeFi rows carry it.
function isoToNs(iso: string | undefined): string {
  const ms = iso ? Date.parse(iso) : NaN;
  return Number.isFinite(ms) ? (BigInt(ms) * 1_000_000n).toString() : "0";
}

// The gateway reports DeFi amounts to the token's full precision (1.70826333 at 126.8501234...),
// which crowds the tables. Prices keep six significant figures, quantities four decimals (four
// significant figures under 1, so a small amount doesn't round to nothing). Trailing zeros go.
function defiPrice(v: string | undefined): string | undefined {
  return v === undefined ? undefined : String(Number(Number(v).toPrecision(6)));
}
function defiQty(v: string | undefined): string | undefined {
  if (v === undefined) return undefined;
  const n = Number(v);
  return String(Math.abs(n) < 1 ? Number(n.toPrecision(4)) : Number(n.toFixed(4)));
}

// A DeFi order as a row for the Orders table, and its fill for the Fills table once anything has
// executed: the whole executed amount at its average price, since the gateway reports no single
// fills. A buy sized in USDC shows the base it got, not the USDC it spent; its leaves are zero once
// it's done. symbol is the console's CeFi book for the asset, or the order's own pair.
export function fromGateway(o: GatewayOrder, symbolOf: (assetId: string) => string | undefined): { order: OrderRow; fill?: FillRow } | undefined {
  if (!o.order_id || !o.side || !o.status) return undefined;
  const symbol = (o.asset_id && symbolOf(o.asset_id)) || (o.base_asset ? `${o.base_asset}-${o.quote_asset ?? "USDC"}` : (o.asset_symbol ?? "?"));
  const side = o.side === "buy" ? "BUY" : "SELL";
  const executed = defiQty(nonZero(o.executed_qty));
  const vwap = defiPrice(nonZero(o.executed_vwap));
  const status = DEFI_STATUS[o.status] ?? "NEW_PENDING";
  const qtyInQuote = o.qty_unit === "quote";
  const created = isoToNs(o.created_at ?? o.updated_at);
  const updated = isoToNs(o.updated_at ?? o.created_at);
  const order: OrderRow = {
    orderId: o.order_id,
    symbol,
    side,
    type: o.type === "limit" ? "LIMIT" : "MARKET",
    tif: o.type === "limit" ? "GTC" : "IOC",
    status,
    price: defiPrice(nonZero(o.price ?? undefined)),
    // An order sized in USDC has no base quantity until it executes.
    qty: qtyInQuote ? (executed ?? "0") : (defiQty(o.qty) ?? "0"),
    leavesQty: qtyInQuote ? "0" : (defiQty(o.leaves_qty) ?? "0"),
    executedQty: executed ?? "0",
    vwap,
    createdNs: created,
    updatedNs: updated,
    text: o.failure_reason || (qtyInQuote && o.qty ? `${side === "BUY" ? "spend" : "receive"} ${o.qty} ${o.quote_asset ?? "USDC"}` : undefined),
    venue: "defi",
    explorerUrl: o.explorer_url || undefined,
  };
  if (!executed || !vwap) return { order };
  const notional = Number(executed) * Number(vwap);
  const fee = Number(o.fee ?? 0);
  return {
    order,
    fill: {
      id: `defi:${o.order_id}`,
      orderId: o.order_id,
      symbol,
      side,
      price: vwap,
      qty: executed,
      feeBps: notional > 0 && fee > 0 ? String(Number(((fee / notional) * 10_000).toFixed(4))) : undefined,
      timestampNs: updated,
      venue: "defi",
      explorerUrl: order.explorerUrl,
    },
  };
}

// Folds a newer view of an order into what we already have. An older message (a REST page that
// raced a DROPCOPY update) never overwrites a newer one, and the earliest time seen is kept as created.
// The exec inst flags are the exception: only REST carries them, and its view is usually older than
// the stream's (always after a modify), so they're taken from whichever view has them.
export function mergeOrder(prev: OrderRow | undefined, next: OrderRow): OrderRow {
  if (!prev) return next;
  const created = minNs(prev.createdNs, next.createdNs);
  if (compareNs(next.updatedNs, prev.updatedNs) < 0) return { ...prev, createdNs: created, execInst: prev.execInst ?? next.execInst };
  return {
    ...prev,
    ...stripUndefined(next),
    createdNs: created,
  };
}

export function compareNs(a: string, b: string): number {
  if (a.length !== b.length) return a.length - b.length;
  return a < b ? -1 : a > b ? 1 : 0;
}

function minNs(a: string, b: string): string {
  if (a === "0") return b;
  if (b === "0") return a;
  return compareNs(a, b) <= 0 ? a : b;
}

function nonZero(v: string | undefined): string | undefined {
  return v && Number(v) !== 0 ? v : undefined;
}

function stripUndefined<T extends object>(o: T): Partial<T> {
  return Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined)) as Partial<T>;
}
