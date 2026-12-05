import { useQuery } from "@tanstack/react-query";
import { ChevronDown, Plus, RotateCcw } from "lucide-react";
import { useMemo, useState } from "react";
import type { FillRow, QuoterManualFill, QuoterResetPart, QuoterStatus } from "../../../shared/api.ts";
import { checkQuoterFills, useAddQuoterFills, useFillHistory, useResetQuoterPosition } from "../api.ts";
import { nsToMs, price as fmtPrice, qty as fmtQty, smallUsd, time } from "../format.ts";
import { useFills } from "../store.ts";
import { Popover } from "../table/Popover.tsx";
import { useShowHelp } from "./help.tsx";
import { Button, cx, Modal, SideText } from "./ui.tsx";

// The Position card's actions: reset some or all of the book's counts, and add fills you placed by
// hand so the book's position (and its PnL) includes them.

interface ResetChoice {
  key: string;
  parts: QuoterResetPart[];
  label: string;
  hint: string;
}

function resetChoices(s: QuoterStatus): ResetChoice[] {
  const base = s.market.baseSymbol;
  return [
    {
      key: "position",
      parts: ["position"],
      label: "Position only",
      hint: `Forget the ${s.position.qty} ${base} this book counts as bought or sold, and its cost. Realized PnL, fees, volume and counts stay. For when the position no longer matches what the book should trade back; to keep the PnL of a trade you made by hand, add its fills instead.`,
    },
    {
      key: "pnl",
      parts: ["pnl"],
      label: "PnL and volume",
      hint: "Realized PnL, fees and volume start from zero, and \"since\" becomes now. The position keeps its cost, so its open PnL carries on.",
    },
    {
      key: "activity",
      parts: ["activity"],
      label: "Activity counts",
      hint: "Requests, fills, takes and reject counts start from zero. The position and PnL stay.",
    },
    {
      key: "all",
      parts: ["position", "pnl", "activity"],
      label: "Everything",
      hint: "The position, its cost, realized PnL, fees, volume and activity counts all start from zero, as if the book had just started.",
    },
  ];
}

// One menu on the book's header bar: add fills placed by hand, or reset some or all of the counts.
export function PositionMenu({ s }: { s: QuoterStatus }) {
  const reset = useResetQuoterPosition();
  const [anchor, setAnchor] = useState<HTMLElement>();
  const [choice, setChoice] = useState<ResetChoice>();
  const [adding, setAdding] = useState(false);
  const choices = resetChoices(s);
  // The hints show under each choice while Help is on, and as tooltips once it's off.
  const help = useShowHelp();
  const addHint = `Count orders you traded yourself on ${s.market.symbol} in this book's position, so it matches what you hold and their PnL shows here.`;
  return (
    <>
      <Button
        size="xs"
        tone="ghost"
        onClick={(e) => setAnchor(anchor ? undefined : e.currentTarget)}
        title="Add fills you placed by hand to this book's position, or start some or all of its counts from zero"
      >
        Adjust position <ChevronDown size={11} />
      </Button>
      {anchor && (
        <Popover anchor={anchor} onClose={() => setAnchor(undefined)} width={300}>
          <div className="-m-1 flex flex-col">
            <button
              type="button"
              className="rounded px-2 py-1.5 text-left hover:bg-raised"
              title={help ? undefined : addHint}
              onClick={() => {
                setAdding(true);
                setAnchor(undefined);
              }}
            >
              <span className="flex items-center gap-1 font-medium text-ink">
                <Plus size={12} /> Add fills placed by hand…
              </span>
              {help && <span className="block text-[11px] leading-snug text-faint">{addHint}</span>}
            </button>
            <span className="mt-1 flex items-center gap-1 border-t border-line px-2 pt-2 pb-0.5 text-[10px] font-semibold tracking-wider text-faint uppercase">
              <RotateCcw size={10} /> Reset
            </span>
            {choices.map((c) => (
              <button
                key={c.key}
                type="button"
                className="rounded px-2 py-1.5 text-left hover:bg-raised"
                title={help ? undefined : c.hint}
                onClick={() => {
                  setChoice(c);
                  setAnchor(undefined);
                }}
              >
                <span className="block font-medium text-ink">{c.label}</span>
                {help && <span className="block text-[11px] leading-snug text-faint">{c.hint}</span>}
              </button>
            ))}
          </div>
        </Popover>
      )}
      {choice && (
        <Modal
          title={`Reset ${s.market.symbol}: ${choice.label}?`}
          onClose={() => setChoice(undefined)}
          footer={
            <>
              <Button onClick={() => setChoice(undefined)}>Cancel</Button>
              <Button
                tone="danger"
                onClick={() => {
                  reset.mutate({ symbol: s.market.symbol, parts: choice.parts });
                  setChoice(undefined);
                }}
              >
                Reset
              </Button>
            </>
          }
        >
          <p className="text-xs leading-relaxed text-muted">
            {choice.hint} Nothing is traded and your balances don't change; the trade journal keeps its history.
          </p>
        </Modal>
      )}
      {adding && <AddFillsDialog s={s} onClose={() => setAdding(false)} />}
    </>
  );
}

const toManual = (f: FillRow): QuoterManualFill => ({
  id: f.id,
  orderId: f.orderId,
  side: f.side,
  price: f.price,
  qty: f.qty,
  feeBps: f.feeBps,
  liquidity: f.liquidity,
  time: new Date(nsToMs(f.timestampNs)).toISOString(),
});

// Your fills on this book since its position started counting, less those the quoter already
// counts (its own orders, or added before): the quoter says which, in a dry run.
function AddFillsDialog({ s, onClose }: { s: QuoterStatus; onClose: () => void }) {
  useFillHistory();
  const all = useFills();
  const symbol = s.market.symbol;
  const base = s.market.baseSymbol;
  const sinceMs = new Date(s.position.since).getTime();
  const candidates = useMemo(
    () => all.filter((f) => f.symbol === symbol && nsToMs(f.timestampNs) >= sinceMs).sort((a, b) => nsToMs(b.timestampNs) - nsToMs(a.timestampNs)),
    [all, symbol, sinceMs],
  );
  const ids = candidates.map((f) => f.id).join(",");
  const check = useQuery({
    queryKey: ["quoter-fills-check", symbol, ids],
    queryFn: () => checkQuoterFills(symbol, candidates.map(toManual)),
    enabled: candidates.length > 0,
    retry: false,
  });
  const outside = useMemo(() => (check.data ? candidates.filter((f) => !check.data.skipped?.[f.id]) : []), [candidates, check.data]);
  const [unticked, setUnticked] = useState<Set<string>>(new Set());
  const picked = outside.filter((f) => !unticked.has(f.id));
  const add = useAddQuoterFills();

  const mid = Number(s.reference?.mid);
  const net = picked.reduce((a, f) => a + (f.side === "BUY" ? 1 : -1) * Number(f.qty), 0);
  // What the picked fills are worth against the reference now, less their fees: roughly what they
  // add to the book's PnL.
  const worth = mid > 0 ? picked.reduce((a, f) => a + (f.side === "BUY" ? 1 : -1) * (mid - Number(f.price)) * Number(f.qty) - (Number(f.feeBps ?? 0) / 10_000) * Number(f.price) * Number(f.qty), 0) : null;
  const after = Number(s.position.qty) + net;
  const sinceText = new Date(s.position.since).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

  const toggle = (id: string) =>
    setUnticked((u) => {
      const n = new Set(u);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });

  return (
    <Modal
      wide
      title={`Add fills to ${symbol}'s position`}
      onClose={onClose}
      footer={
        <>
          <span className="mr-auto text-xs text-muted">
            {picked.length > 0 && (
              <>
                Position {fmtQty(s.position.qty, 6)} → <span className="num text-ink">{fmtQty(after.toFixed(8), 6)}</span> {base}
                {worth !== null && (
                  <>
                    {" "}
                    · worth{" "}
                    <span className={cx("num", worth >= 0 ? "text-buy" : "text-sell")}>
                      {worth >= 0 ? "+" : "−"}
                      {smallUsd(Math.abs(worth))}
                    </span>{" "}
                    at the reference now, after fees
                  </>
                )}
              </>
            )}
          </span>
          <Button onClick={onClose}>Cancel</Button>
          <Button
            tone="primary"
            disabled={picked.length === 0 || add.isPending}
            onClick={() => add.mutate({ symbol, fills: picked.map(toManual) }, { onSuccess: onClose })}
          >
            Add {picked.length} fill{picked.length === 1 ? "" : "s"}
          </Button>
        </>
      }
    >
      <p className="mb-3 text-xs leading-relaxed text-muted">
        The quoter only counts its own orders. Orders you place by hand trade the same account, so the balance moves but this book's position doesn't. Adding
        them counts them like the quoter's own fills: the position and its cost move, the open PnL shows what they made against the reference, and selling
        them off realizes it. They show in the quoter's trades as <span className="text-ink">manual</span>, outside the edge and mark-out averages.
      </p>
      {candidates.length === 0 ? (
        <p className="py-6 text-center text-xs text-faint">No fills of yours on {symbol} since {sinceText}.</p>
      ) : check.isPending ? (
        <p className="py-6 text-center text-xs text-faint">Asking the quoter which fills it already counts…</p>
      ) : check.isError ? (
        <p className="py-6 text-center text-xs text-sell">Couldn't check the fills with the quoter: {check.error.message}</p>
      ) : outside.length === 0 ? (
        <p className="py-6 text-center text-xs text-faint">
          Every fill of yours on {symbol} since {sinceText} is already counted: the quoter's own, or added before.
        </p>
      ) : (
        <div className="max-h-[50vh] overflow-auto">
          <table className="w-full text-xs">
            <thead className="sticky top-0 bg-panel text-[10px] font-semibold tracking-wider text-faint uppercase">
              <tr className="border-b border-line">
                <th className="w-8 py-1.5" />
                <th className="py-1.5 text-left">Time</th>
                <th className="py-1.5 text-left">Side</th>
                <th className="py-1.5 text-right">Qty</th>
                <th className="py-1.5 text-right">Price</th>
                <th className="py-1.5 text-right">Fee</th>
                <th className="py-1.5 text-left pl-3">Liq</th>
                <th className="py-1.5 text-right" title="Against the reference mid now, before fees">
                  vs ref now
                </th>
              </tr>
            </thead>
            <tbody>
              {outside.map((f) => {
                const q = Number(f.qty);
                const p = Number(f.price);
                const vs = mid > 0 ? (f.side === "BUY" ? 1 : -1) * (mid - p) * q : null;
                const fee = f.feeBps ? (Number(f.feeBps) / 10_000) * p * q : null;
                return (
                  <tr key={f.id} className="cursor-pointer border-b border-line/50 hover:bg-raised" onClick={() => toggle(f.id)}>
                    <td className="py-1.5 text-center">
                      <input type="checkbox" checked={!unticked.has(f.id)} onChange={() => toggle(f.id)} onClick={(e) => e.stopPropagation()} />
                    </td>
                    <td className="num py-1.5 text-muted">{time(f.timestampNs)}</td>
                    <td className="py-1.5">
                      <SideText side={f.side} />
                    </td>
                    <td className="num py-1.5 text-right">{fmtQty(f.qty)}</td>
                    <td className="num py-1.5 text-right">{fmtPrice(f.price)}</td>
                    <td className="num py-1.5 text-right text-muted">{fee === null ? "—" : (fee > 0 ? "−" : "+") + smallUsd(Math.abs(fee))}</td>
                    <td className="py-1.5 pl-3 text-muted">{f.liquidity ?? "—"}</td>
                    <td className={cx("num py-1.5 text-right", vs === null ? "text-faint" : vs >= 0 ? "text-buy" : "text-sell")}>
                      {vs === null ? "—" : (vs >= 0 ? "+" : "−") + smallUsd(Math.abs(vs))}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </Modal>
  );
}
