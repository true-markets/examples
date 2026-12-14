import { Play, Plus, Square, Trash2 } from "lucide-react";
import { useEffect, useState } from "react";
import type { QuoterDeskStatus, QuoterPeriod, QuoterPeriodPrice, QuoterStatus } from "../../../shared/api.ts";
import { useAddQuoterChain, useQuoterChainControl, useRemoveQuoterChain } from "../api.ts";
import { price as fmtPrice } from "../format.ts";
import { Help } from "./help.tsx";
import { Button, cx, Empty, inputClass, Panel } from "./ui.tsx";

// The outcome chains the quoter follows. A chain (BTC-UD5M) lists one up/down market per period;
// each is shown from its listing to its verdict, then drops off once it has paid out. Each is
// priced, and once the chain is started each ACTIVE period is quoted by an engine of its own.

// What's next for a period, as of now: its open, then its expiry, then nothing.
export function periodTiming(p: Pick<QuoterPeriod, "openTime" | "expiryTime">, now: number): string {
  const open = Date.parse(p.openTime);
  const expiry = Date.parse(p.expiryTime);
  const left = (ms: number) => {
    const s = Math.max(0, Math.round(ms / 1000));
    return s >= 60 ? `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, "0")}s` : `${s}s`;
  };
  if (open > now) return `opens in ${left(open - now)}`;
  if (expiry > now) return `expires in ${left(expiry - now)}`;
  return "expired";
}

// One period's price as a line: fair value, then the best bid and ask the quoter would show.
export function priceLine(pr: QuoterPeriodPrice): string {
  if (pr.fair == null) return pr.problem ?? "not priced";
  const side = (xs: string[]) => (xs.length ? xs[0] : "—");
  return `fair ${pr.fair.toFixed(4)} · ${side(pr.bids)} / ${side(pr.asks)}`;
}

// What a period's engine is doing, as a line: its resting orders and shares, or why it isn't quoting.
export function quoteLine(q: Pick<QuoterStatus, "state" | "reason" | "orders" | "outcome">): string {
  const shares = q.outcome ? ` · net ${q.outcome.net} (YES ${q.outcome.yes}, NO ${q.outcome.no})` : "";
  if (q.state !== "quoting") return `${q.reason ?? q.state}${shares}`;
  const n = (side: "BUY" | "SELL") => q.orders.filter((o) => o.side === side).length;
  return `quoting ${n("BUY")} bids / ${n("SELL")} asks${shares}`;
}

// The calibration score as shown: Brier over the notes scored, or nothing yet.
export function brierLabel(brier: number | null | undefined, scored: number | undefined): string {
  if (brier == null || !scored) return "Brier —";
  return `Brier ${brier.toFixed(3)} (${scored})`;
}

const stateTone: Record<string, string> = {
  OPENING: "text-accent",
  ACTIVE: "text-buy",
  HALTED: "text-sell",
  VOID: "text-sell",
};

export function ChainsPanel({ d }: { d: QuoterDeskStatus }) {
  const chains = d.chains ?? [];
  const remove = useRemoveQuoterChain();
  const control = useQuoterChainControl();
  // The countdowns tick between status reads.
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  return (
    <Panel title="Outcome chains" className="h-full">
      <div className="flex h-full flex-col">
        <div className="min-h-0 flex-1 overflow-y-auto">
          {chains.map((c) => (
            <div key={c.name} className="border-b border-line/60">
              <div className="flex items-center gap-2 px-3 pt-2 pb-1">
                <span className="text-xs font-semibold">{c.name}</span>
                <span className="num text-[11px] text-muted">{c.periods.length} live</span>
                <span
                  className="num text-[11px] text-muted"
                  title="Mean squared error of fair value at open and each minute after, against the verdict, over every period scored: 0 is perfect, 0.25 is a coin flip"
                >
                  {brierLabel(c.brier, c.scored)}
                </span>
                {d.mode === "live" && (
                  <Button
                    className="ml-auto"
                    tone={c.quoting ? "ghost" : "primary"}
                    size="xs"
                    disabled={control.isPending}
                    onClick={() => control.mutate({ chain: c.name, action: c.quoting ? "stop" : "start" })}
                    title={c.quoting ? `Stop quoting ${c.name} and pull its quotes` : `Quote ${c.name}'s active periods`}
                  >
                    {c.quoting ? <Square size={12} /> : <Play size={12} />} {c.quoting ? "Stop" : "Start"}
                  </Button>
                )}
                <Button
                  className={d.mode === "live" ? undefined : "ml-auto"}
                  tone="ghost"
                  size="xs"
                  disabled={remove.isPending || c.quoting}
                  onClick={() => remove.mutate(c.name)}
                  title={`Stop following ${c.name}`}
                >
                  <Trash2 size={12} />
                </Button>
              </div>
              {c.periods.length === 0 && <div className="px-3 pb-2 text-[11px] text-muted">No period listed (the chain may be paused)</div>}
              {c.periods.map((p) => (
                <div key={p.instrumentId} className="px-3 pb-1.5">
                  <div className="num flex items-center gap-2 text-[11px]">
                    <span className="text-ink" title={`Instrument ${p.instrumentId}`}>
                      {p.symbol.slice(c.name.length + 1)}
                    </span>
                    <span className={cx("font-semibold", stateTone[p.state] ?? "text-muted")}>{p.state}</span>
                    {p.outcome && <span className="font-semibold">{p.outcome}</span>}
                    <span className="text-muted" title="The index level the period is judged against, set when the market opens">
                      {p.strike ? `K ${fmtPrice(p.strike)}` : "K —"}
                    </span>
                    <span className="ml-auto text-muted" title={`Opens ${new Date(p.openTime).toLocaleTimeString()}, expires ${new Date(p.expiryTime).toLocaleTimeString()}`}>
                      {periodTiming(p, now)}
                    </span>
                  </div>
                  {p.price && (
                    <div
                      className={cx("num text-[11px]", p.price.fair == null ? "text-sell" : "text-muted")}
                      title={
                        p.price.s != null
                          ? `S ${fmtPrice(String(p.price.s))} (reference ${c.reference ?? ""} + basis), K ${p.price.k != null ? fmtPrice(String(p.price.k)) : "—"}, σ ${p.price.volPct.toFixed(0)}%/yr` +
                            (p.price.windowMean != null ? `, window so far ${fmtPrice(String(p.price.windowMean))}` : "") +
                            `\nShadow bids ${p.price.bids.join(" ") || "—"}\nShadow asks ${p.price.asks.join(" ") || "—"}`
                          : undefined
                      }
                    >
                      {priceLine(p.price)}
                    </div>
                  )}
                  {p.quote && (
                    <div
                      className={cx("num text-[11px]", p.quote.state === "quoting" ? "text-buy" : "text-muted")}
                      title={[p.quote.outcome?.bidNote && `Bids: ${p.quote.outcome.bidNote}`, p.quote.outcome?.askNote && `Asks: ${p.quote.outcome.askNote}`]
                        .filter(Boolean)
                        .join("\n") || undefined}
                    >
                      {quoteLine(p.quote)}
                    </div>
                  )}
                </div>
              ))}
            </div>
          ))}
          {chains.length === 0 && <Empty>None followed</Empty>}
        </div>
        {d.mode === "live" && <AddChain />}
      </div>
    </Panel>
  );
}

function AddChain() {
  const add = useAddQuoterChain();
  const [name, setName] = useState("");
  return (
    <form
      className="space-y-1.5 border-t border-line px-3 py-2"
      onSubmit={(e) => {
        e.preventDefault();
        if (name.trim()) add.mutate(name.trim(), { onSuccess: () => setName("") });
      }}
    >
      <div className="text-[11px] font-semibold uppercase tracking-wider text-muted">Follow a chain</div>
      <div className="flex gap-1.5">
        <input
          className={cx(inputClass, "min-w-0 flex-1")}
          value={name}
          onChange={(e) => setName(e.target.value.toUpperCase())}
          placeholder="BTC-UD5M"
          maxLength={24}
          aria-label="Chain to follow"
        />
        <Button tone="primary" type="submit" disabled={!name.trim() || add.isPending}>
          <Plus size={12} /> Follow
        </Button>
      </div>
      <Help>
        <p className="text-[11px] text-faint">Each period is picked up as the exchange lists it and priced against the exchange's index. A chain starts stopped: Start quotes its ACTIVE periods.</p>
      </Help>
    </form>
  );
}
