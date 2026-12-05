import { useMemo, useState, type PointerEvent } from "react";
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
//
// Sizes and bars are cumulative from the best price: what it takes to clear the book to that level. Levels with your orders on them are yellow.
// Press and drag to pick: the level under your finger is highlighted in blue, with the levels it would
// take out, and the ticket fills in when you let go. Sliding off the book cancels.
export function MiniBook({ symbol, unit, depth = 8 }: { symbol: string; unit: SizeUnit; depth?: number }) {
  const { prefillTicket } = useUi();
  useMarket();
  const mine = useMine(symbol);
  const { bids, asks } = store.books.get(symbol)?.levels() ?? { bids: [], asks: [] };
  const b = bids.slice(0, depth);
  const a = asks.slice(0, depth);
  const size = (l: BookLevel) => (unit === "USD" ? l.qty * l.price : l.qty);
  // Sizes add up from the best price: each shows the size down to and including its level.
  const cumulative = (levels: BookLevel[]) => {
    let c = 0;
    return levels.map((l) => (c += size(l)));
  };
  const cum = { BUY: cumulative(b), SELL: cumulative(a) };
  const max = Math.max(1e-12, cum.BUY.at(-1) ?? 0, cum.SELL.at(-1) ?? 0);
  const [active, setActive] = useState<{ side: Side; i: number }>();

  // The level under a point, from the rows' data attributes.
  const levelAt = (x: number, y: number): { side: Side; i: number } | undefined => {
    const el = (document.elementFromPoint(x, y) as HTMLElement | null)?.closest<HTMLElement>("[data-level]");
    if (!el) return undefined;
    const [sd, i] = el.dataset.level!.split(":");
    return { side: sd as Side, i: Number(i) };
  };
  const pick = (at: { side: Side; i: number }) => {
    const levels = at.side === "BUY" ? b : a;
    const l = levels[at.i];
    if (l) prefillTicket({ price: l.priceText, side: at.side === "BUY" ? "SELL" : "BUY", qty: takeoutQty(levels, at.i, mine[at.side]) });
  };
  const handlers = {
    onPointerDown: (e: PointerEvent<HTMLDivElement>) => {
      const at = levelAt(e.clientX, e.clientY);
      if (!at) return;
      e.currentTarget.setPointerCapture(e.pointerId);
      setActive(at);
    },
    onPointerMove: (e: PointerEvent<HTMLDivElement>) => {
      if (!active) return;
      const at = levelAt(e.clientX, e.clientY);
      if (at?.side !== active.side || at?.i !== active.i) setActive(at);
    },
    onPointerUp: (e: PointerEvent<HTMLDivElement>) => {
      const at = active && levelAt(e.clientX, e.clientY);
      setActive(undefined);
      if (at) pick(at);
    },
    onPointerCancel: () => setActive(undefined),
  };

  const side = (levels: BookLevel[], s: Side) => (
    <div className="min-w-0">
      {Array.from({ length: depth }, (_, i) => {
        const l = levels[i];
        if (!l) return <div key={i} className="h-[22px]" />;
        const yours = mine[s].has(canonical(l.priceText));
        // The level being picked, and the better ones it would take out on the way.
        const on = active?.side === s && active.i === i;
        const taken = active?.side === s && i < active.i;
        return (
          <div
            key={l.priceText}
            data-level={`${s}:${i}`}
            className={cx(
              "relative flex h-[22px] w-full cursor-pointer items-center px-1.5 text-[11px] select-none",
              s === "BUY" ? "flex-row" : "flex-row-reverse",
              // Picking is blue; a level with your orders on it is yellow.
              on ? "bg-info-soft outline outline-1 -outline-offset-1 outline-info" : taken ? "bg-info-soft/50" : yours ? "bg-accent-soft" : !active && "hover:bg-raised",
            )}
            title="Press and drag to a level, then let go: the price and the size to take out the book down to it go into the ticket"
          >
            <span
              className={cx("absolute inset-y-0.5", s === "BUY" ? "right-0 bg-buy-soft" : "left-0 bg-sell-soft")}
              style={{ width: `${(cum[s][i]! / max) * 100}%` }}
            />
            <span className={cx("num relative text-muted", yours && "font-semibold text-accent")}>{unit === "USD" ? usd(cum[s][i]!) : fmtQty(cum[s][i]!)}</span>
            <span className={cx("num relative font-medium", s === "BUY" ? "ml-auto text-buy" : "mr-auto text-sell")}>{fmtPrice(l.priceText)}</span>
          </div>
        );
      })}
    </div>
  );

  return (
    <div className="rounded border border-line">
      <div className="grid grid-cols-2 border-b border-line text-[10px] font-semibold tracking-wider text-faint uppercase">
        <span className="flex px-1.5 py-0.5">
          Total<span className="ml-auto">Bid</span>
        </span>
        <span className="flex px-1.5 py-0.5">
          Ask<span className="ml-auto">Total</span>
        </span>
      </div>
      {b.length === 0 && a.length === 0 ? (
        <p className="py-3 text-center text-[11px] text-faint">No book yet.</p>
      ) : (
        // touch-none: a drag picks a level instead of scrolling the ticket.
        <div className="grid touch-none grid-cols-2 divide-x divide-line" {...handlers}>
          {side(b, "BUY")}
          {side(a, "SELL")}
        </div>
      )}
    </div>
  );
}
