import { useMemo } from "react";
import { canonical, type BookLevel } from "../../../shared/book.ts";
import { isOpen } from "../../../shared/orders.ts";
import type { Side } from "../../../shared/wire.ts";
import { price as fmtPrice, qty as fmtQty, usd } from "../format.ts";
import type { SizeUnit } from "../order-size.ts";
import { store, useMarket, useOrders } from "../store.ts";
import { useUi } from "../ui-state.tsx";
import { cx } from "./ui.tsx";

// Your resting quantity at each price on one side of a symbol's book.
export function useMine(symbol: string | undefined) {
  const orders = useOrders();
  return useMemo(() => {
    const m = { BUY: new Map<string, number>(), SELL: new Map<string, number>() };
    for (const o of orders) {
      if (o.symbol !== symbol || !isOpen(o.status) || !o.price) continue;
      const key = canonical(o.price);
      m[o.side].set(key, (m[o.side].get(key) ?? 0) + Number(o.leavesQty));
    }
    return m;
  }, [orders, symbol]);
}

// What it takes to clear one side down to and including level i, less your own orders there (they
// wouldn't trade with you): the size for a takeout at that price.
export function takeoutQty(levels: BookLevel[], i: number, mine: Map<string, number>): string | undefined {
  let q = 0;
  for (const l of levels.slice(0, i + 1)) q += Math.max(0, l.qty - (mine.get(canonical(l.priceText)) ?? 0));
  return q > 0 ? String(Number(q.toFixed(10))) : undefined;
}

// A short book for the phone ticket: bids on the left and asks on the right, best at the top. A tap
// sets up a takeout down to that level, as a click on the full book does. Sizes show in the ticket's
// unit: USD (quantity × the level's price) or the asset.
export function MiniBook({ symbol, unit, depth = 8 }: { symbol: string; unit: SizeUnit; depth?: number }) {
  const { prefillTicket } = useUi();
  useMarket();
  const mine = useMine(symbol);
  const { bids, asks } = store.books.get(symbol)?.levels() ?? { bids: [], asks: [] };
  const b = bids.slice(0, depth);
  const a = asks.slice(0, depth);
  const size = (l: BookLevel) => (unit === "USD" ? l.qty * l.price : l.qty);
  const max = Math.max(1e-12, ...b.map(size), ...a.map(size));

  const side = (levels: BookLevel[], s: Side) => (
    <div className="min-w-0">
      {Array.from({ length: depth }, (_, i) => {
        const l = levels[i];
        if (!l) return <div key={i} className="h-[22px]" />;
        const yours = mine[s].has(canonical(l.priceText));
        return (
          <button
            key={l.priceText}
            type="button"
            className={cx("relative flex h-[22px] w-full items-center px-1.5 text-[11px] hover:bg-raised", s === "BUY" ? "flex-row" : "flex-row-reverse")}
            onClick={() => prefillTicket({ price: l.priceText, side: s === "BUY" ? "SELL" : "BUY", qty: takeoutQty(levels, i, mine[s]) })}
            title="Take out the book to this price: the price and the size down to it go into the ticket"
          >
            <span
              className={cx("absolute inset-y-0.5", s === "BUY" ? "right-0 bg-buy-soft" : "left-0 bg-sell-soft")}
              style={{ width: `${(size(l) / max) * 100}%` }}
            />
            <span className={cx("num relative text-muted", yours && "font-semibold text-accent")}>{unit === "USD" ? usd(size(l)) : fmtQty(l.qty)}</span>
            <span className={cx("num relative font-medium", s === "BUY" ? "ml-auto text-buy" : "mr-auto text-sell")}>{fmtPrice(l.priceText)}</span>
          </button>
        );
      })}
    </div>
  );

  return (
    <div className="rounded border border-line">
      <div className="grid grid-cols-2 border-b border-line text-[10px] font-semibold tracking-wider text-faint uppercase">
        <span className="flex px-1.5 py-0.5">
          Size<span className="ml-auto">Bid</span>
        </span>
        <span className="flex px-1.5 py-0.5">
          Ask<span className="ml-auto">Size</span>
        </span>
      </div>
      {b.length === 0 && a.length === 0 ? (
        <p className="py-3 text-center text-[11px] text-faint">No book yet.</p>
      ) : (
        <div className="grid grid-cols-2 divide-x divide-line">
          {side(b, "BUY")}
          {side(a, "SELL")}
        </div>
      )}
    </div>
  );
}
