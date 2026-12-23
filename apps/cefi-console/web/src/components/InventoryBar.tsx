import { qty as fmtQty } from "../format.ts";
import { cx } from "./ui.tsx";

// How far a book is from the inventory it should have, as a bar with that in the middle: green to the
// right while over it, red to the left while under, out to the limit at each end. Measured from the
// quoting inventory (target), the ends are the most the bids may take it over and nothing left; with
// none set, from where the position started, they're the max position change each way. The
// last stretch each way is shaded, since that side's quotes thin out as the position nears it.

// The last fraction of the limit each way that's shaded.
const NEAR = 0.15;

export interface InventoryBarProps {
  // −1 is the limit short (or nothing left to quote with), +1 the limit long.
  lean: number;
  target?: boolean;
  // For the tooltip: the limit, and how much more the book may buy and sell under it, in base.
  max?: number;
  buyRoom?: number;
  sellRoom?: number;
  base?: string;
  // Under the bar, how far it leans ("88% long"); otherwise beside it.
  label?: "beside" | "none";
  className?: string;
}

export function leanText(lean: number, target = false): string {
  const pct = Math.round(Math.min(Math.abs(lean), 1) * 100);
  if (target) return pct === 0 ? "on target" : `${pct}% ${lean > 0 ? "over" : "under"}`;
  return pct === 0 ? "flat" : `${pct}% ${lean > 0 ? "long" : "short"}`;
}

export function InventoryBar({ lean, target, max, buyRoom, sellRoom, base, label = "beside", className }: InventoryBarProps) {
  const l = Math.max(-1, Math.min(1, lean));
  const near = Math.abs(l) >= 1 - NEAR;
  const title =
    max === undefined
      ? leanText(lean, target)
      : target
        ? `${leanText(lean, true)}, measured from the quoting inventory: all the way left is nothing left to quote with, all the way right is ${max > 0 ? `${fmtQty(max, 6)} ${base ?? ""} over it (the max position change), where the bids stop` : "no limit"}. ` +
          `It may still sell ${fmtQty(sellRoom ?? 0, 6)}${max > 0 ? ` and buy ${fmtQty(buyRoom ?? 0, 6)}` : ""}${base ? ` ${base}` : ""}.`
        : `Inventory ${leanText(lean)} of the max position change (${fmtQty(max, 6)} ${base ?? ""} each way). ` +
        `It may still buy ${fmtQty(buyRoom ?? 0, 6)} and sell ${fmtQty(sellRoom ?? 0, 6)}${base ? ` ${base}` : ""}.`;
  return (
    <span className={cx("inline-flex w-full items-center gap-2", className)} title={title}>
      <span
        className="relative h-2 min-w-16 flex-1 overflow-hidden rounded-full bg-raised"
        role="meter"
        aria-label={target ? "Inventory against the quoting inventory" : "Inventory against the max position change"}
        aria-valuemin={-100}
        aria-valuemax={100}
        aria-valuenow={Math.round(l * 100)}
        aria-valuetext={leanText(lean, target)}
      >
        <span className="absolute inset-y-0 left-0 bg-accent-soft" style={{ width: `${NEAR * 50}%` }} />
        <span className="absolute inset-y-0 right-0 bg-accent-soft" style={{ width: `${NEAR * 50}%` }} />
        <span className={cx("absolute inset-y-0", l >= 0 ? "left-1/2 bg-buy" : "right-1/2 bg-sell")} style={{ width: `${Math.abs(l) * 50}%` }} />
        <span className="absolute -inset-y-px left-1/2 w-px bg-faint" />
      </span>
      {label === "beside" && (
        <span className={cx("num w-16 shrink-0 text-right text-[11px]", near ? "text-accent" : l === 0 ? "text-faint" : "text-muted")}>{leanText(lean, target)}</span>
      )}
    </span>
  );
}
