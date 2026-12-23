import { ChevronDown, ChevronRight, Columns3, RotateCcw } from "lucide-react";
import { useState } from "react";
import type { QuoterBookSummary, QuoterDeskStatus, QuoterExchangeFees, QuoterFeeRates, QuoterParams, QuoterParamSpec } from "../../../shared/api.ts";
import { useAllQuoterParams, useBulkUpdateQuoterParams } from "../api.ts";
import { applyOp, oddBooks, opAllowed, paramSections, type BulkOp } from "../bulk-params.ts";
import { quoteUnit } from "../format.ts";
import { useShowHelp } from "./help.tsx";
import { HelpTip } from "./HelpTip.tsx";
import { validate } from "./Quoter.tsx";
import { usePhone } from "./Phone.tsx";
import { Button, cx, Empty, Modal, Panel } from "./ui.tsx";

// Every book's parameters, opened from the All books bar: one table per section of knobs that
// work together (the quoter's schema names the sections). Edit any cell, or use a table's top row
// to set, add to or scale a parameter across the books ticked on the left. Nothing reaches the
// quoter until Apply; each book then takes its own changes (or rejects them) on its next cycle.

// Kept per browser: the parameters hidden with Columns, and the sections folded away.
const HIDDEN_KEY = "cefi-console:bulk-params-hidden";
const FOLDED_KEY = "cefi-console:bulk-params-folded";

function loadList(key: string): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(key) ?? "null");
    return Array.isArray(v) && v.every((x) => typeof x === "string") ? v : [];
  } catch {
    return [];
  }
}
function saveList(key: string, list: string[]) {
  try {
    localStorage.setItem(key, JSON.stringify(list));
  } catch {
    // a private window; the choice lasts until reload
  }
}

// The fee parameters and the exchange's rate each one stands in for.
const FEE_RATE: Record<string, keyof QuoterFeeRates> = { makerFeeBps: "makerBps", takerFeeBps: "takerBps", setterFeeBps: "setterBps" };

// The unit a book reads a parameter in: a size follows the book's sizeUnit.
function unitFor(spec: QuoterParamSpec, b: QuoterBookSummary, params: QuoterParams | undefined): string {
  if (spec.unit === "size") return params?.sizeUnit === "quote" ? quoteUnit(b.market.quoteSymbol) : b.market.baseSymbol;
  if (spec.unit === "quote") return quoteUnit(b.market.quoteSymbol);
  return spec.unit ?? "";
}

export function BulkParams({ d }: { d: QuoterDeskStatus }) {
  const help = useShowHelp();
  const phone = usePhone();
  const books = d.books;
  const results = useAllQuoterParams(
    books.map((b) => b.market.symbol),
    true,
  );
  const update = useBulkUpdateQuoterParams();
  const schema = results.find((r) => r.data)?.data?.schema;
  const current: Record<string, QuoterParams | undefined> = {};
  books.forEach((b, i) => (current[b.market.symbol] = results[i]?.data?.params));

  const [hidden, setHiddenState] = useState(() => loadList(HIDDEN_KEY));
  const setHidden = (h: string[]) => {
    setHiddenState(h);
    saveList(HIDDEN_KEY, h);
  };
  const [folded, setFoldedState] = useState(() => loadList(FOLDED_KEY));
  const setFolded = (f: string[]) => {
    setFoldedState(f);
    saveList(FOLDED_KEY, f);
  };
  const [picking, setPicking] = useState(false);
  // Edits by book, then by parameter; only what differs from the quoter.
  const [draft, setDraft] = useState<Record<string, Record<string, string>>>({});
  const [selected, setSelected] = useState<Record<string, boolean>>({});
  const [confirm, setConfirm] = useState(false);
  const isOn = (s: string) => selected[s] ?? true;

  if (!schema) return <Empty>Loading parameters…</Empty>;
  const editable = schema.filter((s) => s.type !== "choice");
  const sections = paramSections(editable);

  const curStr = (symbol: string, key: string) => {
    const v = current[symbol]?.[key];
    return v === undefined ? "" : String(v);
  };
  const valueOf = (symbol: string, key: string) => draft[symbol]?.[key] ?? curStr(symbol, key);
  const setCell = (symbol: string, key: string, value: string) =>
    setDraft((dr) => {
      const row = { ...dr[symbol] };
      if (value === curStr(symbol, key)) delete row[key];
      else row[key] = value;
      const next = { ...dr, [symbol]: row };
      if (Object.keys(row).length === 0) delete next[symbol];
      return next;
    });

  const changes = Object.entries(draft).flatMap(([symbol, row]) => Object.keys(row).map((key) => ({ symbol, key })));
  const specOf = (key: string) => schema.find((s) => s.key === key)!;
  const errorOf = (symbol: string, key: string) => (draft[symbol]?.[key] !== undefined ? validate(specOf(key), draft[symbol]![key]!) : undefined);
  const invalid = changes.filter((c) => errorOf(c.symbol, c.key));
  const changedBooks = Object.keys(draft);
  const live = d.environment === "production";

  const apply = () => {
    const patches = changedBooks.map((symbol) => {
      const patch: QuoterParams = {};
      for (const [key, raw] of Object.entries(draft[symbol]!)) {
        const spec = specOf(key);
        patch[key] = spec.type === "boolean" ? raw === "true" : spec.type === "decimal" ? raw.trim() : Number(raw);
      }
      return { symbol, patch };
    });
    update.mutate(patches, {
      // Books that took their changes drop out of the draft; the rest keep theirs to fix and retry.
      onSuccess: (out) =>
        setDraft((dr) => {
          const next = { ...dr };
          for (const r of out) if (!r.error) delete next[r.symbol];
          return next;
        }),
    });
  };

  const ticked = books.filter((b) => isOn(b.market.symbol));
  const allTicked = ticked.length === books.length;

  // How a fee cell compares with the exchange's rate, and whether the book prices with it (only
  // with Override fees on; otherwise the exchange's rate prices and the cell is a fallback).
  const x = d.fees;
  const feeCheck = (symbol: string, key: string) => {
    const rate = FEE_RATE[key];
    const raw = valueOf(symbol, key).trim();
    if (!x || !rate || raw === "" || !Number.isFinite(Number(raw))) return undefined;
    return { api: x[rate], match: Number(raw) === x[rate], inUse: valueOf(symbol, "overrideFees") === "true" };
  };
  const feeKeys = Object.keys(FEE_RATE).filter((k) => schema.some((s) => s.key === k));
  const differing = x ? books.filter((b) => current[b.market.symbol] && feeKeys.some((k) => feeCheck(b.market.symbol, k)?.match === false)) : [];
  const copyFees = () => {
    if (!x) return;
    for (const b of ticked) for (const k of feeKeys) setCell(b.market.symbol, k, String(x[FEE_RATE[k]!]));
    // Show what was just filled in.
    if (feeKeys.some((k) => hidden.includes(k))) setHidden(hidden.filter((k) => !feeKeys.includes(k)));
    const feeGroup = sections.find((sec) => sec.specs.some((sp) => feeKeys.includes(sp.key)))?.group;
    if (feeGroup && folded.includes(feeGroup)) setFolded(folded.filter((g) => g !== feeGroup));
  };

  // Which books stand out from the rest in each column, edits included.
  const odd = new Map(
    editable.map((s) => [
      s.key,
      oddBooks(
        books
          .filter((b) => current[b.market.symbol])
          .map((b) => ({ book: b.market.symbol, value: valueOf(b.market.symbol, s.key), unit: unitFor(s, b, current[b.market.symbol]) })),
      ),
    ]),
  );
  const oddTitle = (key: string) => {
    const usual = odd.get(key)?.usual;
    return usual === undefined ? "no value most books share" : `most books: ${usual === "true" ? "on" : usual === "false" ? "off" : usual}`;
  };

  // One section's table: the tick column, the books, and the section's shown parameters.
  const table = (shown: QuoterParamSpec[]) => (
    <table className="num w-max min-w-full border-separate border-spacing-0 text-xs">
      {/* Under the section's sticky name (h-7). */}
      <thead className="sticky top-7 z-10 bg-panel text-[10px] font-semibold tracking-wider text-faint uppercase">
        <tr>
          <th className="w-7 border-b border-line px-2 py-1.5 text-left">
            <input
              type="checkbox"
              aria-label="Tick every book"
              checked={allTicked}
              onChange={() => setSelected(Object.fromEntries(books.map((b) => [b.market.symbol, !allTicked])))}
            />
          </th>
          <th className="w-32 border-b border-line px-2 py-1.5 text-left">Book</th>
          {shown.map((s) => {
            const units = [...new Set(books.map((b) => unitFor(s, b, current[b.market.symbol])))].filter(Boolean);
            const rate = x && FEE_RATE[s.key];
            return (
              <th key={s.key} className="border-b border-line px-2 py-1.5 text-right whitespace-nowrap">
                {s.help && <HelpTip text={s.help} label={s.label} className="mr-1" />}
                {s.label}
                {units.length > 0 && <span className="ml-1 font-normal tracking-normal normal-case">{units.length === 1 ? units[0] : "mixed"}</span>}
                {rate && (
                  <span className="ml-1.5 font-normal tracking-normal text-buy normal-case" title="The exchange's rate for this account">
                    API {x[rate]}
                  </span>
                )}
              </th>
            );
          })}
        </tr>
        <tr className="bg-raised text-[11px] font-normal tracking-normal normal-case">
          <td className="border-b border-line px-2 py-1" />
          <td className="border-b border-line px-2 py-1 whitespace-nowrap text-muted">
            {ticked.length} ticked book{ticked.length === 1 ? "" : "s"}
          </td>
          {shown.map((s) => (
            <td key={s.key} className="border-b border-line px-2 py-1 text-right">
              <AllRowCell
                spec={s}
                units={ticked.map((b) => unitFor(s, b, current[b.market.symbol]))}
                disabled={ticked.length === 0}
                onApply={(op, raw) => {
                  for (const b of ticked) {
                    const sym = b.market.symbol;
                    if (s.type === "boolean") {
                      setCell(sym, s.key, raw);
                      continue;
                    }
                    const r = applyOp(s, op, valueOf(sym, s.key), raw);
                    if ("value" in r) setCell(sym, s.key, r.value);
                  }
                }}
              />
            </td>
          ))}
        </tr>
      </thead>
      <tbody>
        {books.map((b) => {
          const sym = b.market.symbol;
          const loaded = !!current[sym];
          const oddHere = shown.filter((s) => odd.get(s.key)?.books.has(sym));
          return (
            <tr key={sym} className={cx(!isOn(sym) && "opacity-60")}>
              <td className="border-b border-line/60 px-2 py-1">
                <input type="checkbox" aria-label={`Tick ${sym}`} checked={isOn(sym)} onChange={() => setSelected((x) => ({ ...x, [sym]: !isOn(sym) }))} />
              </td>
              <td className="border-b border-line/60 px-2 py-1 font-medium whitespace-nowrap">
                {sym}
                {!b.enabled && <span className="ml-1.5 text-[10px] font-normal text-faint">stopped</span>}
                {oddHere.length > 0 && (
                  <span className="ml-1.5 text-[10px] font-normal text-info" title={`Differs from most books: ${oddHere.map((s) => s.label).join(", ")}`}>
                    {oddHere.length} differ{oddHere.length === 1 ? "s" : ""}
                  </span>
                )}
              </td>
              {shown.map((s) => {
                const changed = draft[sym]?.[s.key] !== undefined;
                const isOdd = !!odd.get(s.key)?.books.has(sym);
                const err = errorOf(sym, s.key);
                const unit = unitFor(s, b, current[sym]);
                const fee = loaded ? feeCheck(sym, s.key) : undefined;
                return (
                  <td key={s.key} title={isOdd ? oddTitle(s.key) : undefined} className={cx("border-b border-line/60 px-2 py-1 text-right", isOdd && "bg-info-soft")}>
                    {!loaded ? (
                      <span className="text-faint">…</span>
                    ) : s.type === "boolean" ? (
                      <input
                        type="checkbox"
                        aria-label={`${s.label} for ${sym}`}
                        checked={valueOf(sym, s.key) === "true"}
                        onChange={(e) => setCell(sym, s.key, String(e.target.checked))}
                        className={cx(changed && "outline-2 outline-accent")}
                      />
                    ) : (
                      <>
                        {fee && (
                          <span
                            aria-hidden
                            className={cx(
                              "mr-1.5 inline-block size-1.5 rounded-full border align-middle",
                              fee.match ? "border-buy" : "border-sell",
                              fee.inUse && (fee.match ? "bg-buy" : "bg-sell"),
                            )}
                          />
                        )}
                        <input
                          value={valueOf(sym, s.key)}
                          onChange={(e) => setCell(sym, s.key, e.target.value)}
                          inputMode="decimal"
                          aria-label={`${s.label} for ${sym}`}
                          title={[changed ? `was ${curStr(sym, s.key)}` : "", unit, isOdd ? oddTitle(s.key) : "", err ?? "", fee ? feeTitle(fee) : ""].filter(Boolean).join(" · ")}
                          className={cx(
                            "num h-6 w-20 rounded border bg-raised px-1.5 text-right text-xs outline-none focus:border-info",
                            err ? "border-sell bg-sell-soft text-sell" : changed ? "border-accent bg-accent-soft text-accent" : isOdd ? "border-info" : "border-line",
                            !err && !changed && fee && (fee.match ? "text-buy" : "text-sell"),
                          )}
                        />
                      </>
                    )}
                  </td>
                );
              })}
            </tr>
          );
        })}
      </tbody>
    </table>
  );

  return (
    <Panel
      title="Parameters · all books"
      className="h-full"
      actions={
        <>
          <Button size="xs" tone="ghost" onClick={() => setPicking(!picking)} aria-pressed={picking} title="Choose which parameters show">
            <Columns3 size={13} /> Columns
          </Button>
          <Button size="xs" tone="ghost" disabled={!changes.length} onClick={() => setDraft({})} title="Drop every change not yet applied">
            <RotateCcw size={12} /> Reset
          </Button>
          <Button
            size="xs"
            tone="primary"
            disabled={!changes.length || invalid.length > 0 || update.isPending}
            onClick={() => (live ? setConfirm(true) : apply())}
            title={invalid.length ? "Fix the cells in red first" : undefined}
          >
            {update.isPending ? "Applying…" : changes.length ? `Apply to ${changedBooks.length} book${changedBooks.length === 1 ? "" : "s"}` : "Apply"}
          </Button>
        </>
      }
    >
      <div className="flex h-full min-h-0 flex-col">
        {picking && (
          <div className="flex max-h-48 shrink-0 flex-col gap-1 overflow-auto border-b border-line px-3 py-2 text-[11px]">
            {sections.map((sec) => (
              <div key={sec.group} className="flex flex-wrap items-center gap-x-3 gap-y-1">
                <span className="w-36 shrink-0 font-semibold tracking-wider text-faint uppercase">{sec.group}</span>
                {sec.specs.map((s) => (
                  <label key={s.key} className="inline-flex items-center gap-1 text-muted">
                    <input
                      type="checkbox"
                      checked={!hidden.includes(s.key)}
                      onChange={(e) => setHidden(e.target.checked ? hidden.filter((k) => k !== s.key) : [...hidden, s.key])}
                    />
                    {s.label}
                  </label>
                ))}
              </div>
            ))}
            <button type="button" className="self-start text-muted hover:text-ink hover:underline" onClick={() => setHidden([])}>
              Show all
            </button>
          </div>
        )}
        <div className="min-h-0 flex-1 overflow-auto">
          {sections.map((sec) => {
            const shown = sec.specs.filter((sp) => !hidden.includes(sp.key));
            const isFolded = folded.includes(sec.group);
            const keys = new Set(sec.specs.map((sp) => sp.key));
            const secChanges = changes.filter((c) => keys.has(c.key));
            const secInvalid = invalid.filter((c) => keys.has(c.key)).length;
            const secOdd = shown.reduce((n, sp) => n + (odd.get(sp.key)?.books.size ?? 0), 0);
            const hasFees = sec.specs.some((sp) => sp.key in FEE_RATE);
            return (
              // As wide as its table, so the sticky name can slide along it when the table scrolls sideways.
              <section key={sec.group} className="w-max min-w-full border-b border-line">
                {/* The section's name stays at the top while its table scrolls under it. On a phone the
                    sections are an accordion: opening one folds the rest. */}
                <button
                  type="button"
                  onClick={() =>
                    setFolded(isFolded ? (phone ? sections.map((x) => x.group).filter((g) => g !== sec.group) : folded.filter((g) => g !== sec.group)) : [...folded, sec.group])
                  }
                  aria-expanded={!isFolded}
                  className="group sticky top-0 z-20 flex h-7 w-full items-center bg-raised text-left text-[11px]"
                >
                  <span className="sticky left-0 flex h-full items-center gap-1.5 bg-raised px-2 whitespace-nowrap group-hover:text-ink">
                  {isFolded ? <ChevronRight size={12} className="text-faint" /> : <ChevronDown size={12} className="text-faint" />}
                  <span className="font-semibold tracking-wider text-ink uppercase">{sec.group}</span>
                  <span className="text-faint">
                    {shown.length === sec.specs.length ? sec.specs.length : `${shown.length} of ${sec.specs.length}`} parameter{sec.specs.length === 1 ? "" : "s"}
                  </span>
                  {secOdd > 0 && (
                    <span className="text-info" title="Values that differ from what most books use">
                      · {secOdd} differ{secOdd === 1 ? "s" : ""}
                    </span>
                  )}
                  {secChanges.length > 0 && <span className="text-accent">· {secChanges.length} changed</span>}
                  {secInvalid > 0 && <span className="text-sell">· {secInvalid} to fix</span>}
                  </span>
                </button>
                {!isFolded && (
                  <>
                    {hasFees && <FeeStrip x={x} err={d.feesError} differing={differing.map((b) => b.market.symbol)} canCopy={ticked.length > 0} onCopy={copyFees} />}
                    {shown.length ? table(shown) : <p className="px-3 py-2 text-[11px] text-faint">Every parameter here is hidden; show them with Columns.</p>}
                  </>
                )}
              </section>
            );
          })}
        </div>
        {/* With nothing changed it's only a hint, which goes with the Help switch. */}
        {(changes.length > 0 || help) && (
          <div className="flex shrink-0 items-center gap-2 border-t border-line px-3 py-1.5 text-[11px] text-muted">
            {changes.length ? (
              <span>
                <span className="text-accent">{changes.length}</span> change{changes.length === 1 ? "" : "s"} across {changedBooks.length} book
                {changedBooks.length === 1 ? "" : "s"}
                {invalid.length > 0 && <span className="text-sell"> · {invalid.length} to fix</span>}
              </span>
            ) : (
              <span>Edit a cell, or use the top row on the ticked books: = sets the value, + adds to each book's own, × scales it. Blue cells differ from most books.</span>
            )}
          </div>
        )}
      </div>
      {confirm && (
        <Modal
          title={`Change ${changes.length} value${changes.length === 1 ? "" : "s"} across ${changedBooks.length} book${changedBooks.length === 1 ? "" : "s"}?`}
          onClose={() => setConfirm(false)}
          footer={
            <>
              <Button onClick={() => setConfirm(false)}>Not now</Button>
              <Button
                tone="primary"
                onClick={() => {
                  apply();
                  setConfirm(false);
                }}
              >
                Apply
              </Button>
            </>
          }
        >
          <p className="text-xs leading-relaxed text-muted">
            These books quote on the production exchange. Each takes its new parameters on its next cycle: {changedBooks.join(", ")}.
          </p>
        </Modal>
      )}
    </Panel>
  );
}

function feeTitle(f: { api: number; match: boolean; inUse: boolean }): string {
  const use = f.inUse
    ? "this book prices with this value (Override fees is on)"
    : "only a fallback: with Override fees off the book prices with the exchange's rate";
  return `${f.match ? "matches" : "differs from"} the exchange's ${f.api} bps; ${use}`;
}

// The account's fee rates as the exchange returns them, above the grid: what the fee cells are
// checked against, and a way to copy them into the ticked books.
function FeeStrip({
  x,
  err,
  differing,
  canCopy,
  onCopy,
}: {
  x: QuoterExchangeFees | undefined;
  err: string | undefined;
  differing: string[];
  canCopy: boolean;
  onCopy: () => void;
}) {
  const dot = (cls: string) => <span aria-hidden className={cx("mr-1 inline-block size-1.5 rounded-full border align-middle", cls)} />;
  return (
    <div className="flex shrink-0 flex-wrap items-center gap-x-3 gap-y-1 border-b border-line bg-raised/40 px-3 py-1.5 text-[11px] text-muted">
      <span className="font-semibold tracking-wider text-faint uppercase">Exchange fees</span>
      {x ? (
        <span className="num" title={`GET /v1/cefi/clients/fees, read ${new Date(x.readAt).toLocaleTimeString()}`}>
          maker <span className="text-ink">{x.makerBps}</span> · taker <span className="text-ink">{x.takerBps}</span> · setter{" "}
          <span className="text-ink">{x.setterBps}</span> bps
          {x.setterFromMaker && <span className="text-faint"> (no setter rate: setters pay maker)</span>}
          <span className="text-faint"> · read {new Date(x.readAt).toLocaleTimeString()}</span>
        </span>
      ) : (
        <span className="text-faint">not read yet{err ? "" : " (this quoter may predate it)"}</span>
      )}
      {err && (
        <span className="text-sell" title={err}>
          last read failed: {err.length > 80 ? err.slice(0, 80) + "…" : err}
        </span>
      )}
      {x && (
        <>
          <span className={differing.length ? "text-sell" : "text-buy"} title={differing.join(", ")}>
            {differing.length ? `${differing.length} book${differing.length === 1 ? " differs" : "s differ"}` : "every book matches"}
          </span>
          <span className="text-faint">
            {dot("border-buy bg-buy")}matches {dot("border-sell bg-sell")}differs · hollow: not in use (Override fees off)
          </span>
          <button
            type="button"
            disabled={!canCopy}
            onClick={onCopy}
            title="Set the ticked books' maker, taker and setter fees to the exchange's rates (Apply to send)"
            className="ml-auto rounded border border-line px-1.5 text-muted hover:border-faint hover:text-ink disabled:opacity-40"
          >
            Copy to ticked books
          </button>
        </>
      )}
    </div>
  );
}

// The top row's cell for one parameter: pick = + or ×, type a value, press Enter (or the arrow) to
// fill the ticked books' cells. Booleans get On and Off instead.
function AllRowCell({
  spec,
  units,
  disabled,
  onApply,
}: {
  spec: QuoterParamSpec;
  units: string[];
  disabled: boolean;
  onApply: (op: BulkOp, raw: string) => void;
}) {
  const [op, setOp] = useState<BulkOp>("set");
  const [raw, setRaw] = useState("");
  if (spec.type === "boolean") {
    return (
      <span className="inline-flex gap-1">
        {(["true", "false"] as const).map((v) => (
          <button
            key={v}
            type="button"
            disabled={disabled}
            onClick={() => onApply("set", v)}
            className="rounded border border-line px-1.5 text-[11px] text-muted hover:border-faint hover:text-ink disabled:opacity-40"
          >
            {v === "true" ? "On" : "Off"}
          </button>
        ))}
      </span>
    );
  }
  // A column whose books read it in different units starts on ×, the one op that works there.
  const eff: BulkOp = opAllowed(op, units) ? op : "scale";
  const allowed = opAllowed(eff, units);
  const ok = allowed && /^-?\d+(\.\d+)?$/.test(raw.trim()) && !(eff === "scale" && !(Number(raw) > 0));
  const fill = () => {
    if (ok && !disabled) onApply(eff, raw);
  };
  const ops: { op: BulkOp; label: string; title: string }[] = [
    { op: "set", label: "=", title: "Set every ticked book to this value" },
    { op: "add", label: "+", title: "Add this to each ticked book's own value (negative to subtract)" },
    { op: "scale", label: "×", title: "Multiply each ticked book's own value by this" },
  ];
  return (
    <span className="inline-flex items-center gap-1">
      <span className="inline-flex rounded border border-line">
        {ops.map((o) => {
          const can = opAllowed(o.op, units);
          return (
            <button
              key={o.op}
              type="button"
              disabled={!can}
              onClick={() => setOp(o.op)}
              title={can ? o.title : "These books read this in different units, so only × applies"}
              className={cx("w-5 text-[11px]", eff === o.op ? "bg-panel text-ink" : "text-faint hover:text-ink", !can && "opacity-30")}
            >
              {o.label}
            </button>
          );
        })}
      </span>
      <input
        value={raw}
        onChange={(e) => setRaw(e.target.value)}
        onKeyDown={(e) => e.key === "Enter" && fill()}
        placeholder={eff === "scale" ? "1.2" : eff === "add" ? "+/-" : "value"}
        inputMode="decimal"
        disabled={disabled}
        aria-label={`${spec.label}: value to ${eff} on the ticked books`}
        className="num h-6 w-14 rounded border border-line bg-panel px-1.5 text-right text-xs outline-none focus:border-info"
      />
      <button
        type="button"
        disabled={!ok || disabled}
        onClick={fill}
        title={!allowed ? "These books read this in different units, so only × applies" : "Fill the ticked books' cells"}
        className="rounded border border-line px-1 text-[11px] text-muted hover:border-faint hover:text-ink disabled:opacity-40"
      >
        ↓
      </button>
    </span>
  );
}
