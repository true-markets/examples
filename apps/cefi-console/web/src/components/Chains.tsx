import { Plus, Trash2 } from "lucide-react";
import { useEffect, useState } from "react";
import type { QuoterDeskStatus, QuoterPeriod } from "../../../shared/api.ts";
import { useAddQuoterChain, useRemoveQuoterChain } from "../api.ts";
import { price as fmtPrice } from "../format.ts";
import { Help } from "./help.tsx";
import { Button, cx, Empty, inputClass, Panel } from "./ui.tsx";

// The outcome chains the quoter follows. A chain (BTC-UD5M) lists one up/down market per period;
// each is shown from its listing to its verdict, then drops off once it has paid out. Nothing is
// quoted on them yet: this is what the quoter sees.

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

const stateTone: Record<string, string> = {
  OPENING: "text-accent",
  ACTIVE: "text-buy",
  HALTED: "text-sell",
  VOID: "text-sell",
};

export function ChainsPanel({ d }: { d: QuoterDeskStatus }) {
  const chains = d.chains ?? [];
  const remove = useRemoveQuoterChain();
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
                <Button
                  className="ml-auto"
                  tone="ghost"
                  size="xs"
                  disabled={remove.isPending}
                  onClick={() => remove.mutate(c.name)}
                  title={`Stop following ${c.name}`}
                >
                  <Trash2 size={12} />
                </Button>
              </div>
              {c.periods.length === 0 && <div className="px-3 pb-2 text-[11px] text-muted">No period listed (the chain may be paused)</div>}
              {c.periods.map((p) => (
                <div key={p.instrumentId} className="num flex items-center gap-2 px-3 pb-1.5 text-[11px]">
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
        <p className="text-[11px] text-faint">Each period is picked up as the exchange lists it. Nothing is quoted on them yet.</p>
      </Help>
    </form>
  );
}
