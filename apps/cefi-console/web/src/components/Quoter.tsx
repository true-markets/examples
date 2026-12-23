import {
  ChartColumn,
  ChevronDown,
  ChevronUp,
  CircleAlert,
  CircleHelp,
  Gauge,
  History,
  Layers,
  LayoutDashboard,
  List,
  Play,
  Plus,
  Radar,
  Receipt,
  RotateCcw,
  Scale,
  SlidersHorizontal,
  Square,
  Trash2,
  Wallet,
} from "lucide-react";
import { createContext, Fragment, type ReactNode, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";
import { Panel as Pane } from "react-resizable-panels";
import { Divider, pane, Split } from "./Layout.tsx";
import { Help, ShowHelp } from "./help.tsx";
import { OpenPnlView } from "./OpenPnl.tsx";
import { QuotingView } from "./Quoting.tsx";
import { InventoryBar } from "./InventoryBar.tsx";
import { unwind, vwapDecimals, vwapGap, vwapTitle, VWAP_UNKNOWN } from "../open-pnl.ts";
import { DrawerSetting, PhoneScreen, usePhone, usePhonePane } from "./Phone.tsx";
import type {
  QuoterBookSummary,
  QuoterExit,
  QuoterReject,
  QuoterDeskStatus,
  QuoterTakeSide,
  QuoterEvent,
  QuoterFees,
  QuoterFeeRates,
  QuoterArbView,
  QuoterCefiOffer,
  QuoterStock,
  QuoterTopUp,
  QuoterTopUpView,
  QuoterTrade,
  QuoterTradeSummary,
  QuoterOrder,
  QuoterParamSpec,
  QuoterParams,
  QuoterStatus,
  QuoterTarget,
  QuoterVwap,
} from "../../../shared/api.ts";
import {
  useAddQuoterBook,
  useInstruments,
  useQuoterRejects,
  useQuoterTrades,
  useQuoterBook,
  useQuoterControl,
  useQuoterParams,
  useQuoterStatus,
  useRemoveQuoterBook,
  useSession,
  useCheckDefiNow,
  useResetQuoterRejects,
  useSetQuoterReference,
  useUpdateQuoterParams,
} from "../api.ts";
import { describeBlend, describeSource, describeToken, ReferenceEditor } from "./ReferenceEditor.tsx";
import { createColumnHelper, type ColumnDef, type ColumnFiltersState } from "@tanstack/react-table";
import { DataTable, type ColMeta } from "../table/DataTable.tsx";
import { useUi } from "../ui-state.tsx";
import { BulkParams } from "./BulkParams.tsx";
import { QuoterSettings } from "./QuoterSettings.tsx";
import { Stack } from "./Balances.tsx";
import { ago, compact, price as fmtPrice, qty as fmtQty, quoteUnit, smallUsd, usd as fmtUsd } from "../format.ts";
import { stockTone } from "../quoting.ts";
import { kindFacets, kindName, matchesKind } from "../trade-kinds.ts";
import { PositionMenu } from "./PositionActions.tsx";
import { Button, cx, Empty, inputClass, Modal, Panel, selectClass, StatusBadge, SymbolLink } from "./ui.tsx";

// The management screen for a running cefi-quoter (apps/cefi-quoter). One quoter runs every book,
// all drawing on one shared view of the account's balances. Everything here comes from the
// quoter's own management API, read once a second through this app's server: which books it
// quotes, the balances they share, and for the selected book what it is quoting and why, its
// position, and every parameter, which you can change while it runs.

export function QuoterScreen() {
  const { data: session } = useSession();
  const status = useQuoterStatus(!!session?.quoter);
  const desk = status.data;
  // The instrument is shared with the trading view: picking a book here selects it there, and an
  // instrument picked there shows here when the quoter runs a book for it.
  const { symbol: shared, setSymbol } = useUi();
  const [picked, setPicked] = useState<string>();
  const [help, setHelp] = useHelpSetting();
  const [units, setUnits] = useStoredChoice<Units>("cefi-console:quoter-units", "bps", ["bps", "usd"]);
  // At most one breakdown open at a time; it takes the screen below the bars in place of the books.
  const [open, setOpen] = useStoredChoice<"none" | "edge" | "params" | "pnl">("cefi-console:quoter-breakdown", "none", ["none", "edge", "params", "pnl"]);
  // On a phone, one pane at a time in place of the breakdowns.
  const phone = usePhone();
  const [phonePane, setPhonePane] = usePhonePane<QuoterPane>("quoter", "ladder", QUOTER_PANES);
  const books = desk?.books ?? [];
  const has = (s: string | undefined) => !!s && books.some((b) => b.market.symbol === s);
  // The shared instrument if it's a book; else the last book picked here, or the first one.
  const selected = has(shared) ? shared : has(picked) ? picked : books[0]?.market.symbol;
  // Picking a book shows it, closing any breakdown.
  // Stable, so tables that open a book from a cell don't rebuild their columns every render.
  const select = useCallback(
    (s: string) => {
      setPicked(s);
      setSymbol(s);
      setOpen("none");
      setPhonePane("ladder");
    },
    [setSymbol, setOpen, setPhonePane],
  );
  // On this screen the header's buttons follow the book shown, so an instrument without a book
  // gives way to the one that is.
  useEffect(() => {
    if (selected && selected !== shared) setSymbol(selected);
  }, [shared, selected, setSymbol]);

  if (status.error && !desk) {
    return (
      <Panel title="Quoter">
        <Empty>
          <div className="space-y-1">
            <div className="text-sell">{status.error.message}</div>
            <div>
              Start it with <code className="num">go run .</code> in <code className="num">apps/cefi-quoter</code>, or check QUOTER_URL ({session?.quoter?.url}
              ).
            </div>
          </div>
        </Empty>
      </Panel>
    );
  }
  if (!desk) return <Empty>Connecting to the quoter…</Empty>;
  // With no books there's nothing to break down.
  const shownOpen = desk.books.length ? open : "none";

  if (phone) {
    const live = desk.environment === "production";
    const paper = desk.mode === "paper";
    const bookPane = (part: BookPart) =>
      selected ? (
        <PhoneBook key={selected} symbol={selected} live={live} paper={paper} part={part} />
      ) : (
        <Panel title="No books yet" className="h-full">
          <Empty>Add a book from Books. It starts stopped, with a preview of what it would quote, until you start it.</Empty>
        </Panel>
      );
    const desk_ = "Desk";
    const book = selected ?? "Book";
    return (
      <ShowHelp.Provider value={help}>
        <ShowUnits.Provider value={units}>
          <PhoneScreen<QuoterPane>
            pane={phonePane}
            onPane={setPhonePane}
            settings={
              <>
                <DrawerSetting label="Edge and distances in">
                  <UnitsSwitch units={units} onUnits={setUnits} />
                </DrawerSetting>
                <DrawerSetting label="Explanations">
                  <Button size="xs" tone="ghost" aria-pressed={help} onClick={() => setHelp(!help)}>
                    <CircleHelp size={12} className={help ? "text-info" : undefined} /> Help {help ? "on" : "off"}
                  </Button>
                </DrawerSetting>
              </>
            }
            panes={[
              {
                key: "overview",
                label: "Overview",
                icon: LayoutDashboard,
                group: desk_,
                node: (
                  <div className="flex h-full min-h-0 flex-col gap-3 overflow-y-auto *:shrink-0">
                    <DeskBar d={desk} stale={!!status.error} help={help} onHelp={setHelp} params={false} onParams={() => setPhonePane("all-params")} />
                    <Warnings list={desk.warnings} />
                    <AllBooksBar d={desk} open={false} onToggle={() => setPhonePane("open-pnl")} onUnits={setUnits} />
                    <ActivityBar d={desk} open={false} onToggle={() => setPhonePane("trades")} />
                  </div>
                ),
              },
              {
                key: "books",
                label: "Books",
                icon: List,
                group: desk_,
                note: desk.books.length,
                node: <BooksPanel d={desk} selected={selected} onSelect={select} />,
              },
              { key: "balances", label: "Balances", icon: Wallet, group: desk_, node: <SharedBalancesPanel d={desk} onOpen={select} /> },
              { key: "trades", label: "Trades", icon: Receipt, group: desk_, note: desk.trades.trades || undefined, node: <TradesView onOpen={select} /> },
              { key: "open-pnl", label: "PnL", icon: Scale, group: desk_, node: <OpenPnlView d={desk} onOpen={select} /> },
              { key: "quoting", label: "Quoting", icon: Radar, group: desk_, node: <QuotingView d={desk} onOpen={select} /> },
              {
                key: "all-params",
                label: "All-books parameters",
                icon: SlidersHorizontal,
                group: desk_,
                node: (
                  <div className="flex h-full min-h-0 flex-col gap-2 overflow-y-auto">
                    <div className="shrink-0">
                      <QuoterSettings />
                    </div>
                    <div className="min-h-[60vh] flex-1">
                      <BulkParams d={desk} />
                    </div>
                  </div>
                ),
              },
              { key: "cards", label: "Prices and position", icon: Gauge, group: book, node: bookPane("cards") },
              { key: "ladder", label: "Ladder", icon: Layers, group: book, node: bookPane("ladder") },
              { key: "params", label: "Parameters", icon: SlidersHorizontal, group: book, node: bookPane("params") },
              { key: "events", label: "Events", icon: History, group: book, node: bookPane("events") },
            ]}
          />
        </ShowUnits.Provider>
      </ShowHelp.Provider>
    );
  }

  // Books and balances run the full height on the left and always show. On the right: the two
  // summary bars, then the selected book, or the breakdown one of the bars opened in its place.
  return (
    <ShowHelp.Provider value={help}>
      <ShowUnits.Provider value={units}>
        <div className="flex h-full min-h-0 flex-col gap-2">
          <DeskBar
            d={desk}
            stale={!!status.error}
            help={help}
            onHelp={setHelp}
            params={shownOpen === "params"}
            onParams={(o) => setOpen(o ? "params" : "none")}
          />
          <Warnings list={desk.warnings} />
          <div className="min-h-0 flex-1">
            <Split id="quoter" orientation="horizontal">
              <Pane id="quoter-left" defaultSize="28" minSize={300}>
                <Split id="quoter-left" orientation="vertical">
                  <Pane id="quoter-books" defaultSize="55" minSize={120}>
                    <div className={pane}>
                      <BooksPanel d={desk} selected={shownOpen === "none" ? selected : undefined} onSelect={select} />
                    </div>
                  </Pane>
                  <Divider vertical />
                  <Pane id="quoter-balances" defaultSize="45" minSize={100}>
                    <div className={pane}>
                      <SharedBalancesPanel d={desk} onOpen={select} />
                    </div>
                  </Pane>
                </Split>
              </Pane>
              <Divider />
              <Pane id="quoter-book" defaultSize="72" minSize="40">
                <div className={cx(pane, "flex flex-col gap-2")}>
                  <AllBooksBar d={desk} open={shownOpen === "pnl"} onToggle={(o) => setOpen(o ? "pnl" : "none")} onUnits={setUnits} />
                  <ActivityBar d={desk} open={shownOpen === "edge"} onToggle={(o) => setOpen(o ? "edge" : "none")} />
                  {shownOpen === "edge" && (
                    <div className="min-h-0 flex-1">
                      <TradesView onOpen={select} />
                    </div>
                  )}
                  {shownOpen === "pnl" && (
                    <div className="min-h-0 flex-1">
                      <Split id="quoter-monitor" orientation="vertical">
                        <Pane id="quoter-monitor-pnl" defaultSize="50" minSize={120}>
                          <div className={pane}>
                            <OpenPnlView d={desk} onOpen={select} />
                          </div>
                        </Pane>
                        <Divider vertical />
                        <Pane id="quoter-monitor-quoting" defaultSize="50" minSize={120}>
                          <div className={pane}>
                            <QuotingView d={desk} onOpen={select} />
                          </div>
                        </Pane>
                      </Split>
                    </div>
                  )}
                  {shownOpen === "params" && (
                    <div className="flex min-h-0 flex-1 flex-col gap-2">
                      <QuoterSettings />
                      <div className="min-h-0 flex-1">
                        <BulkParams d={desk} />
                      </div>
                    </div>
                  )}
                  {/* Hidden, not unmounted, under a breakdown: closing it brings the book back as it was. */}
                  <div className={cx("min-h-0 flex-1", shownOpen !== "none" && "hidden")}>
                    {selected ? (
                      <BookView key={selected} symbol={selected} live={desk.environment === "production"} paper={desk.mode === "paper"} />
                    ) : (
                      <Panel title="No books yet" className="h-full">
                        <Empty>Add a book on the left. It starts stopped, with a preview of what it would quote, until you start it.</Empty>
                      </Panel>
                    )}
                  </div>
                </div>
              </Pane>
            </Split>
          </div>
        </div>
      </ShowUnits.Provider>
    </ShowHelp.Provider>
  );
}

function Warnings({ list }: { list: string[] }) {
  if (!list.length) return null;
  return (
    <div className="rounded-md border border-accent/40 bg-accent-soft px-3 py-2 text-xs text-accent">
      {list.map((w) => (
        <div key={w} className="flex items-start gap-1.5">
          <CircleAlert size={13} className="mt-0.5 shrink-0" />
          {w}
        </div>
      ))}
    </div>
  );
}

// ---------- help text ----------

// The Help switch (see help.tsx), kept per browser.
const helpKey = "cefi-console:quoter-help";

function useHelpSetting(): [boolean, (on: boolean) => void] {
  const [on, setOn] = useState(() => {
    try {
      return localStorage.getItem(helpKey) !== "off";
    } catch {
      return true;
    }
  });
  const set = (v: boolean) => {
    setOn(v);
    try {
      localStorage.setItem(helpKey, v ? "on" : "off");
    } catch {
      // not remembered
    }
  };
  return [on, set];
}

// A choice kept per browser, like the Help switch.
function useStoredChoice<T extends string>(key: string, fallback: T, allowed: readonly T[]): [T, (v: T) => void] {
  const [v, setV] = useState<T>(() => {
    try {
      const got = localStorage.getItem(key) as T | null;
      return got && allowed.includes(got) ? got : fallback;
    } catch {
      return fallback;
    }
  });
  const set = useCallback(
    (next: T) => {
      setV(next);
      try {
        localStorage.setItem(key, next);
      } catch {
        // not remembered
      }
    },
    [key],
  );
  return [v, set];
}

// ---------- bps or dollars ----------

// Distances from fair value (edge, mark-outs, how far a quote sits from the mid, the spread) read
// in bps or in dollars, by the switch in the All books bar. Kept per browser. Parameters stay in bps.
type Units = "bps" | "usd";
const ShowUnits = createContext<Units>("bps");
const useUnits = () => useContext(ShowUnits);

// A fee as what it cost: −$0.004 in red, a rebate +$0.004 in green, or — while it isn't known.
function feeUsd(v: string | number | null | undefined, title?: string) {
  if (v === null || v === undefined) return <span className="text-faint">—</span>;
  const n = Number(v);
  return (
    <span className={n > 0 ? "text-sell" : n < 0 ? "text-buy" : ""} title={title}>
      {n > 0 ? "−" : n < 0 ? "+" : ""}
      {smallUsd(n)}
    </span>
  );
}

// PnL after fees: realized plus open, less what the fills cost. Older quoters send no fees.
const netPnl = (x: { realizedPnl: string; unrealizedPnl: string; fees?: string }) => Number(x.realizedPnl) + Number(x.unrealizedPnl) - Number(x.fees ?? 0);

// A signed bps or dollar figure, green in our favor, red against.
function money(v: number | null | undefined, units: Units) {
  if (units === "bps") return bps(v);
  if (v === null || v === undefined || !Number.isFinite(v)) return <span className="text-faint">—</span>;
  return <span className={v > 0 ? "text-buy" : v < 0 ? "text-sell" : ""}>{(v > 0 ? "+" : v < 0 ? "−" : "") + smallUsd(v)}</span>;
}

function UnitsSwitch({ units, onUnits }: { units: Units; onUnits: (u: Units) => void }) {
  return (
    <span
      role="radiogroup"
      title="Show edge, mark-outs and distances from the mid in bps or dollars"
      className="inline-flex shrink-0 rounded border border-line text-[11px]"
    >
      {(
        [
          ["bps", "bps"],
          ["usd", "$"],
        ] as const
      ).map(([u, label]) => (
        <button
          key={u}
          type="button"
          role="radio"
          aria-checked={units === u}
          onClick={() => onUnits(u)}
          className={cx("px-1.5 py-0.5", units === u ? "bg-raised font-semibold text-ink" : "text-faint hover:text-ink")}
        >
          {label}
        </button>
      ))}
    </span>
  );
}

// "BTC-USD" is a Coinbase product, "hyperliquid:xyz:GOOGL" a Hyperliquid perp, "kraken:GOOGLx/USD" a
// Kraken pair.
export const describeReference = describeSource;

function stateTone(state: QuoterStatus["state"]) {
  return state === "quoting" ? "bg-buy-soft text-buy" : state === "waiting" ? "bg-accent-soft text-accent" : "bg-raised text-muted";
}

function StateBadge({ state }: { state: QuoterStatus["state"] }) {
  return (
    <span className={cx("inline-flex h-5 items-center gap-1.5 rounded px-1.5 text-[10px] font-bold tracking-wider", stateTone(state))}>
      {state === "quoting" && <span className="pulse inline-block size-1.5 rounded-full bg-current" />}
      {state.toUpperCase()}
    </span>
  );
}

// ---------- the whole quoter ----------

function DeskBar({
  d,
  stale,
  help,
  onHelp,
  params,
  onParams,
}: {
  d: QuoterDeskStatus;
  stale: boolean;
  help: boolean;
  onHelp: (on: boolean) => void;
  // The all-books parameter editor, opened from the far right.
  params: boolean;
  onParams: (open: boolean) => void;
}) {
  const control = useQuoterControl();
  const [confirm, setConfirm] = useState(false);
  const live = d.environment === "production";
  const names: Record<string, string> = {
    orders: `Orders (${d.transport.toUpperCase()})`,
    dropcopy: "Drop copy",
    market: "Market data",
    reference: "Reference",
  };

  return (
    <section className="flex flex-wrap items-center gap-3 rounded-md border border-line bg-panel px-3 py-2 max-md:py-3">
      <span className="text-sm font-semibold">Quoter</span>
      <span
        className={cx(
          "rounded px-1.5 py-0.5 text-[10px] font-bold tracking-wider",
          live ? "bg-sell-soft text-sell" : d.mode === "paper" ? "bg-info-soft text-info" : "bg-accent-soft text-accent",
        )}
        title={d.mode === "paper" ? "A simulated exchange priced off live reference prices; no orders reach True Markets" : undefined}
      >
        {live ? "LIVE" : d.environment.toUpperCase()}
      </span>
      <span className="text-[11px] text-muted">
        {d.books.length} book{d.books.length === 1 ? "" : "s"} · up since {new Date(d.startedAt).toLocaleTimeString()}
      </span>
      <span className="flex flex-wrap items-center gap-3 text-[11px] text-muted">
        {(["orders", "dropcopy", "market", "reference"] as const).map((k) => {
          const c = d.connections[k];
          if (!c && k === "orders") return null;
          // Order entry and the reference only connect once there's a book to use them.
          const idle = d.books.length === 0 && (k === "reference" || k === "orders");
          return (
            <span key={k} title={idle ? "connects when the first book is added" : c?.reason} className="inline-flex items-center gap-1">
              <span className={cx("inline-block size-2 rounded-full", idle ? "bg-faint" : c?.up ? "bg-buy" : "bg-sell")} />
              {names[k]}
            </span>
          );
        })}
      </span>
      {/* Next to the connections, well away from Stop all. */}
      <Button
        size="xs"
        tone="ghost"
        aria-pressed={help}
        onClick={() => onHelp(!help)}
        title={help ? "Hide the explanations under parameters and panels" : "Show the explanations under parameters and panels"}
      >
        <CircleHelp size={12} className={help ? "text-info" : undefined} /> Help {help ? "on" : "off"}
      </Button>
      {stale && <span className="text-[11px] text-sell">· lost contact with the quoter, showing the last status</span>}
      <div className="ml-auto flex items-center gap-3 max-md:ml-0 max-md:basis-full max-md:flex-wrap max-md:border-t max-md:border-line max-md:pt-2">
        {/* On a phone the label shares the first line with the buttons, and the figures wrap below. */}
        {showsRateLimit(d) ? <span className={cx(barLabel, "mr-auto md:hidden")}>Rate limit</span> : <span className="mr-auto md:hidden" />}
        {/* Side by side on one line, before the buttons; stacked on a phone. */}
        <span className="num flex items-baseline gap-x-4 text-xs max-md:order-last max-md:basis-full max-md:flex-col max-md:gap-y-1">
          <RateLimitItem d={d} />
          <DefiQuotesItem d={d} />
        </span>
        {d.books.some((b) => !b.enabled) && (
          <Button disabled={control.isPending} onClick={() => (live ? setConfirm(true) : control.mutate({ action: "start" }))}>
            <Play size={12} /> Start all
          </Button>
        )}
        {d.books.length > 0 && (
          <OpenButton
            open={params}
            onToggle={onParams}
            icon={<SlidersHorizontal size={12} />}
            label="Parameters"
            title={params ? "Close the all-books parameter editor" : "Edit parameters across every book"}
          />
        )}
      </div>
      {confirm && (
        <ConfirmStart
          title={`Start all ${d.books.length} books?`}
          body="Every book will place and keep moving real post-only orders on the production exchange, drawing on the shared balances. Stop all pulls every order."
          onClose={() => setConfirm(false)}
          onConfirm={() => control.mutate({ action: "start" })}
        />
      )}
    </section>
  );
}

function ConfirmStart({ title, body, onClose, onConfirm }: { title: string; body: string; onClose: () => void; onConfirm: () => void }) {
  return (
    <Modal
      title={title}
      onClose={onClose}
      footer={
        <>
          <Button onClick={onClose}>Not now</Button>
          <Button
            tone="primary"
            onClick={() => {
              onConfirm();
              onClose();
            }}
          >
            Start quoting
          </Button>
        </>
      }
    >
      <p className="text-xs leading-relaxed text-muted">{body}</p>
    </Modal>
  );
}

// How the Books list can be ordered.
export const BOOK_SORTS = {
  symbol: "Symbol",
  "pnl-desc": "PnL, best first",
  "pnl-asc": "PnL, worst first",
  exposure: "Largest position",
  state: "Not quoting first",
} as const;
export type BookSort = keyof typeof BOOK_SORTS;

const stateOrder: Record<QuoterBookSummary["state"], number> = { stopped: 0, waiting: 1, quoting: 2 };
// The position's value at the reference, either way.
const exposure = (b: QuoterBookSummary) => Math.abs(Number(b.position) * Number(b.reference ?? 0));

export function sortBooks(books: QuoterBookSummary[], by: BookSort): QuoterBookSummary[] {
  const sym = (a: QuoterBookSummary, b: QuoterBookSummary) => a.market.symbol.localeCompare(b.market.symbol);
  const cmp: Record<BookSort, (a: QuoterBookSummary, b: QuoterBookSummary) => number> = {
    symbol: sym,
    "pnl-desc": (a, b) => netPnl(b) - netPnl(a) || sym(a, b),
    "pnl-asc": (a, b) => netPnl(a) - netPnl(b) || sym(a, b),
    exposure: (a, b) => exposure(b) - exposure(a) || sym(a, b),
    state: (a, b) => stateOrder[a.state] - stateOrder[b.state] || sym(a, b),
  };
  return [...books].sort(cmp[by]);
}

function BooksPanel({ d, selected, onSelect }: { d: QuoterDeskStatus; selected?: string; onSelect: (s: string) => void }) {
  const quoting = d.books.filter((b) => b.state === "quoting").length;
  const orders = d.books.reduce((n, b) => n + b.orders, 0);
  const [sort, setSort] = useStoredChoice<BookSort>("cefi-console:books-sort", "symbol", Object.keys(BOOK_SORTS) as BookSort[]);
  const books = sortBooks(d.books, sort);
  return (
    <Panel
      title="Books"
      className="h-full"
      actions={
        d.books.length > 0 && (
          <span className="flex items-center gap-2">
            <select
              className={cx(selectClass, "h-6 text-[11px]")}
              value={sort}
              onChange={(e) => setSort(e.target.value as BookSort)}
              aria-label="Sort the books"
              title="Sort the books"
            >
              {Object.entries(BOOK_SORTS).map(([k, label]) => (
                <option key={k} value={k}>
                  {label}
                </option>
              ))}
            </select>
            <span className="num text-[11px] whitespace-nowrap text-muted" title="Books quoting now, and the orders they have resting">
              <span className={quoting === d.books.length ? "text-ink" : "text-accent"}>
                {quoting}/{d.books.length}
              </span>{" "}
              quoting · <span className="text-ink">{orders}</span> orders
            </span>
          </span>
        )
      }
    >
      <div className="flex h-full flex-col">
        <div className="min-h-0 flex-1 divide-y divide-line/60 overflow-y-auto">
          {books.map((b) => (
            <BookRow key={b.market.symbol} b={b} active={b.market.symbol === selected} onSelect={() => onSelect(b.market.symbol)} />
          ))}
          {d.books.length === 0 && <Empty>None yet</Empty>}
        </div>
        <AddBook d={d} onAdded={onSelect} />
      </div>
    </Panel>
  );
}

function stockTitle(base: string, s: QuoterStock, topUpOn: boolean): string {
  const against = s.basis === "topUpInventory" ? "the quoting inventory" : "the max position change (Quoting inventory isn't set)";
  const kept = Number(s.kept ?? 0) > 0 ? ` over the ${fmtQty(s.kept!, 4)} it always keeps` : "";
  const topUp = topUpOn ? `A top-up is due at ${s.lowPct}% and refills to ${s.refillPct}%.` : "Top-up is off, so only the bids refill it.";
  return `${fmtQty(s.have, 4)} ${base} on CeFi${kept}, of ${fmtQty(s.target, 4)}: ${against}. ${topUp}`;
}

function cashTitle(quote: string, s: QuoterStock): string {
  const against = s.basis === "maxQuoteAlloc" ? "Max quote to use" : `the value of ${s.basis === "topUpInventory" ? "the quoting inventory" : "the max position change"} (Max quote to use isn't set)`;
  return `${fmtQty(s.have, 2)} ${quote} the book can bid with, of ${fmtQty(s.target, 2)}: ${against}. What its bids hold plus the free balance, which every book shares and counts in full`;
}

function BookRow({ b, active, onSelect }: { b: QuoterBookSummary; active: boolean; onSelect: () => void }) {
  const pnl = netPnl(b);
  return (
    <button type="button" onClick={onSelect} className={cx("block w-full px-3 py-2 text-left hover:bg-raised", active && "bg-raised")}>
      <div className="flex items-center gap-2">
        <span className="text-xs font-semibold">{b.market.symbol}</span>
        <span className="ml-auto">
          <StateBadge state={b.state} />
        </span>
      </div>
      <div className="num mt-0.5 flex gap-2 text-[11px] text-muted">
        <span>{b.orders} orders</span>
        <span title={b.reference ? `at the reference, ${fmtPrice(b.reference)}` : "no reference price yet"}>
          pos {signed(b.position, 6)} {b.market.baseSymbol}
          {b.reference && Number(b.position) !== 0 && <span className="text-faint"> · {signedUsd(Number(b.position) * Number(b.reference))}</span>}
        </span>
        <span className="ml-auto" title={b.fees === undefined ? "Realized plus open" : "Realized plus open, less fees"}>
          PnL {signedUsd(pnl)}
        </span>
      </div>
      <div className="num mt-1 flex items-center gap-3 text-[11px] text-muted">
        {b.cash ? (
          <span className="whitespace-nowrap" title={`Cash: ${cashTitle(b.market.quoteSymbol, b.cash)}`}>
            {b.market.quoteSymbol}
            <StockPill s={b.cash} />
          </span>
        ) : (
          <span title="Cash the book can bid with: shows once balances are in, against Max quote to use or the value of its target inventory. Set one of them">
            {b.market.quoteSymbol} <span className="text-faint">—</span>
          </span>
        )}
        {b.stock ? (
          <span className="whitespace-nowrap" title={`Stock: ${stockTitle(b.market.baseSymbol, b.stock, !!b.topUp?.enabled)}`}>
            {b.market.baseSymbol}
            <StockPill s={b.stock} />
          </span>
        ) : (
          <span title="Stock left on CeFi: shows once balances and the reference are in, against Quoting inventory or the max position change. Set one of them">
            {b.market.baseSymbol} <span className="text-faint">—</span>
          </span>
        )}
        {b.stats.rejects > 0 && (
          <span className="text-sell" title="Rejects since the book started or its counts were last reset. Trades › Rejects shows each one">
            {b.stats.rejects} rejects
          </span>
        )}
        <span
          className="ml-auto whitespace-nowrap"
          title={`Realized: on what's been bought and sold back, before fees. Open: the rest marked to the reference.${b.fees === undefined ? "" : ` Fees: ${signedUsd(-Number(b.fees))}.`}`}
        >
          <span className="text-faint">real</span> {signedUsd(Number(b.realizedPnl))} <span className="text-faint">· open</span>{" "}
          {signedUsd(Number(b.unrealizedPnl))}
        </span>
      </div>
      {b.reason && b.state === "waiting" && <div className="mt-0.5 truncate text-[11px] text-accent">{b.reason}</div>}
    </button>
  );
}

function AddBook({ d, onAdded }: { d: QuoterDeskStatus; onAdded: (s: string) => void }) {
  const add = useAddQuoterBook();
  const [symbol, setSymbol] = useState("");
  const [editing, setEditing] = useState(false);
  const listing = d.available.find((l) => l.symbol === symbol);
  if (d.available.length === 0) return null;
  // The reference editor has a form of its own (Add source), so it sits beside this form, not in
  // it: a form inside a form makes its submit button submit the outer one and reload the page.
  return (
    <>
      <form
        className="space-y-1.5 border-t border-line px-3 py-2"
        onSubmit={(e) => {
          e.preventDefault();
          if (symbol) setEditing(true);
        }}
      >
        <div className="text-[11px] font-semibold uppercase tracking-wider text-muted">Add a book</div>
        <div className="flex gap-1.5">
          <select className={cx(inputClass, "min-w-0 flex-1")} value={symbol} onChange={(e) => setSymbol(e.target.value)} aria-label="Book to add">
            <option value="">Choose…</option>
            {d.available.map((l) => (
              <option key={l.symbol} value={l.symbol}>
                {l.symbol}
              </option>
            ))}
          </select>
          <Button tone="primary" type="submit" disabled={!symbol || add.isPending}>
            <Plus size={12} /> Add…
          </Button>
        </div>
        <Help>{listing && <p className="text-[11px] text-faint">Next: choose its reference price sources, with a live preview.</p>}</Help>
      </form>
      {editing && listing && (
        <ReferenceEditor
          symbol={listing.symbol}
          fallbackRef={listing.reference}
          title={`Add ${listing.symbol}: reference price`}
          saveLabel="Add book"
          saving={add.isPending}
          onClose={() => setEditing(false)}
          onSave={(blend) =>
            add.mutate(
              { symbol: listing.symbol, blend },
              {
                onSuccess: () => {
                  setEditing(false);
                  onAdded(listing.symbol);
                  setSymbol("");
                },
              },
            )
          }
        />
      )}
    </>
  );
}

// One row of the shared ledger, with each amount's USD value worked out for sorting and filtering.
interface LedgerRow {
  assetId: string;
  symbol: string;
  book?: string; // the book with this asset as its base
  price: number | null;
  qty: Record<LedgerCol, number>;
  usd: Record<LedgerCol, number | null>;
}
type LedgerCol = "balance" | "trading" | "other" | "unused";

const ledgerCols: { id: LedgerCol; field: "spendable" | "ourHold" | "foreignHold" | "free"; label: string; title: string }[] = [
  {
    id: "balance",
    field: "spendable",
    label: "Balance",
    title: "Your CeFi balance the quoter can use: less transfer holds and anything leaving at settlement, less fills since the last read",
  },
  { id: "trading", field: "ourHold", label: "Trading", title: "Held right now by the quoter's own orders, across every book" },
  {
    id: "other",
    field: "foreignHold",
    label: "Other orders",
    title: "Held by orders the quoter didn't place: ones you placed in the console or the app, or another program on the same account",
  },
  { id: "unused", field: "free", label: "Unused", title: "Balance less everything held: what any book can still put into a new order" },
];

const ledgerHelper = createColumnHelper<LedgerRow>();

// onOpen shows a book: an asset that's some book's base opens it.
function SharedBalancesPanel({ d, onOpen }: { d: QuoterDeskStatus; onOpen: (symbol: string) => void }) {
  const [filters, setFilters] = useState<ColumnFiltersState>([]);
  const rows = useMemo<LedgerRow[]>(
    () =>
      d.balances.map((a) => {
        const price = a.price ? Number(a.price) : null;
        const qty = {} as Record<LedgerCol, number>;
        const usd = {} as Record<LedgerCol, number | null>;
        for (const c of ledgerCols) {
          qty[c.id] = Number(a[c.field]);
          usd[c.id] = price === null ? null : qty[c.id] * price;
        }
        const book = d.books.find((b) => b.market.baseAssetId === a.assetId)?.market.symbol;
        return { assetId: a.assetId, symbol: a.symbol || a.assetId, book, price, qty, usd };
      }),
    [d.balances, d.books],
  );
  // Other orders only shows when something else on the account is holding funds.
  const showOther = rows.some((r) => r.qty.other !== 0);
  const columns = useMemo(
    () => [
      ledgerHelper.accessor("symbol", {
        id: "symbol",
        header: "Asset",
        size: 72,
        meta: { label: "Asset", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => {
          const book = c.row.original.book;
          return (
            <div className="leading-tight">
              {book ? (
                <SymbolLink className="font-semibold text-ink" onOpen={() => onOpen(book)} title={`Open ${book}`}>
                  {c.getValue()}
                </SymbolLink>
              ) : (
                <div className="font-semibold text-ink">{c.getValue()}</div>
              )}
              <div className="num text-[10px] text-faint">{c.row.original.price !== null ? `$${fmtPrice(c.row.original.price)}` : "no book prices it"}</div>
            </div>
          );
        },
      }),
      ...ledgerCols
        .filter((col) => col.id !== "other" || showOther)
        .map((col) =>
          ledgerHelper.accessor((r) => r.usd[col.id], {
            id: col.id,
            header: col.label,
            size: 104, // room for the sort arrow and filter button
            sortingFn: (a, b) => (a.getValue<number | null>(col.id) ?? -Infinity) - (b.getValue<number | null>(col.id) ?? -Infinity),
            meta: {
              label: col.label,
              align: "right",
              title: `${col.title}. USD on top, quantity below`,
              filter: { kind: "range", unit: "$" },
            } satisfies ColMeta,
            cell: (c) => {
              const r = c.row.original;
              const q = r.qty[col.id];
              const v = c.getValue();
              return (
                <Stack
                  top={v === null ? "—" : fmtUsd(v)}
                  topClass={q === 0 ? "text-muted" : undefined}
                  bottom={`${fmtQty(q)} ${r.symbol}`}
                  strong={col.id === "unused"}
                />
              );
            },
          }),
        ),
    ],
    [showOther, onOpen],
  );
  const facets = useMemo(() => ({ symbol: rows.map((r) => ({ value: r.symbol, count: 1 })) }), [rows]);
  const total = (k: LedgerCol) => rows.reduce((s, r) => s + (r.usd[k] ?? 0), 0);
  return (
    <Panel
      title={
        <span className="flex items-center gap-2">
          Balances
          {rows.some((r) => r.price !== null) && (
            <span className="num rounded bg-raised px-1.5 py-0.5 text-[11px] font-medium tracking-normal text-ink normal-case" title="Balance, in USD">
              {fmtUsd(total("balance"))}
            </span>
          )}
        </span>
      }
      className="h-full"
    >
      <div className="flex h-full flex-col">
        <div className="min-h-0 flex-1">
          <DataTable<LedgerRow>
            id="quoter-ledger"
            data={rows}
            columns={columns as ColumnDef<LedgerRow, unknown>[]}
            getRowId={(r) => r.assetId}
            defaultSorting={[{ id: "balance", desc: true }]}
            filters={filters}
            onFiltersChange={setFilters}
            facets={facets}
            toolbar={
              <span className="num flex flex-wrap gap-x-3 text-[11px] text-muted">
                <span>
                  Trading <span className="text-ink">{fmtUsd(total("trading"))}</span>
                </span>
                {showOther && (
                  <span>
                    Other orders <span className="text-ink">{fmtUsd(total("other"))}</span>
                  </span>
                )}
                <span>
                  Unused <span className="text-ink">{fmtUsd(total("unused"))}</span>
                </span>
              </span>
            }
            empty="Balances not read yet."
          />
        </div>
        <Help>
          <p className="shrink-0 border-t border-line px-3 py-2 text-[11px] leading-relaxed text-faint">
            One ledger for every book. <b>Balance</b> is your CeFi balance; <b>Trading</b> is what the quoter's orders hold; <b>Unused</b> is what's left for
            new orders
            {showOther ? "; Other orders is held by orders the quoter didn't place" : ""}. A book takes funds from it before each new order or modify, so two
            books never spend the same balance. What&apos;s always kept is in Balance only. Read {d.balancesReadAt ? new Date(d.balancesReadAt).toLocaleTimeString() : "not yet"}; between reads it follows
            the books' own orders and fills live.
          </p>
        </Help>
      </div>
    </Panel>
  );
}

// ---------- one book ----------

function BookView({ symbol, live, paper }: { symbol: string; live: boolean; paper: boolean }) {
  const book = useQuoterBook(symbol);
  const s = book.data;
  if (!s) return book.error ? <Empty>{book.error.message}</Empty> : <Empty>Loading {symbol}…</Empty>;
  return (
    <div className="flex h-full min-h-0 flex-col gap-2">
      <ControlBar s={s} live={live} />
      <Warnings list={s.warnings} />
      <div className="min-h-0 flex-1">
        <Split id="quoter-detail" orientation="vertical">
          <Pane id="quoter-cards" defaultSize="26" minSize={80}>
            <div className={cx(pane, "overflow-y-auto")}>
              {/* The cards fill the pane and scroll inside, so they tile with the panes below and keep
                  their height whichever tab shows. Drag the divider to give them more room. */}
              <div
                className="grid h-full gap-2"
                style={{ gridTemplateColumns: `repeat(auto-fit, minmax(${CARD_MIN}px, 1fr))`, gridAutoRows: "minmax(120px, 1fr)" }}
              >
                <BookCards s={s} paper={paper} />
              </div>
            </div>
          </Pane>
          <Divider vertical />
          <Pane id="quoter-work" defaultSize="52" minSize={150}>
            <Split id="quoter-work" orientation="horizontal">
              <Pane id="quoter-ladder" defaultSize="60" minSize={320}>
                <div className={pane}>
                  <LadderPanel s={s} />
                </div>
              </Pane>
              <Divider />
              <Pane id="quoter-params" defaultSize="40" minSize={260}>
                <div className={pane}>
                  <ParamsPanel symbol={symbol} s={s} />
                </div>
              </Pane>
            </Split>
          </Pane>
          <Divider vertical />
          <Pane id="quoter-events" defaultSize="22" minSize={80}>
            <div className={pane}>
              <EventsPanel s={s} />
            </div>
          </Pane>
        </Split>
      </div>
    </div>
  );
}

function BookCards({ s, paper }: { s: QuoterStatus; paper: boolean }) {
  return (
    <>
      <CardPair
        id="prices"
        cards={[
          { key: "prices", label: "Prices", node: <PricesCard s={s} paper={paper} /> },
          { key: "reference", label: "Reference", node: <ReferenceCard s={s} /> },
        ]}
      />
      <CardPair
        id="position"
        cards={[
          { key: "position", label: "Position", node: <PositionCard s={s} /> },
          { key: "taking", label: "Taking", node: <TakingCard s={s} /> },
        ]}
      />
      <CardPair
        id="budget"
        cards={[
          { key: "budget", label: "Budget", node: <BalancesCard s={s} /> },
          { key: "activity", label: "Activity", node: <ActivityCard s={s} /> },
        ]}
      />
      {(s.topUp || s.arb) && (
        <CardPair
          id="defi"
          cards={[
            ...(s.topUp ? [{ key: "topup", label: "Top-up", node: <TopUpCard s={s} v={s.topUp} /> }] : []),
            ...(s.arb ? [{ key: "arb", label: "DeFi arb", node: <ArbCard s={s} v={s.arb} /> }] : []),
          ]}
        />
      )}
    </>
  );
}

// The quoter screen's panes on a phone.
const QUOTER_PANES = ["overview", "books", "balances", "trades", "open-pnl", "quoting", "all-params", "cards", "ladder", "params", "events"] as const;
type QuoterPane = (typeof QUOTER_PANES)[number];
type BookPart = "cards" | "ladder" | "params" | "events";

// One part of a book, under its control bar.
function PhoneBook({ symbol, live, paper, part }: { symbol: string; live: boolean; paper: boolean; part: BookPart }) {
  const book = useQuoterBook(symbol);
  const s = book.data;
  if (!s) return book.error ? <Empty>{book.error.message}</Empty> : <Empty>Loading {symbol}…</Empty>;
  return (
    <div className="flex h-full min-h-0 flex-col gap-2">
      <ControlBar s={s} live={live} />
      <Warnings list={s.warnings} />
      <div className={cx("min-h-0 flex-1", part === "cards" && "overflow-y-auto")}>
        {part === "cards" ? (
          <div className="grid gap-2" style={{ gridAutoRows: "auto" }}>
            <BookCards s={s} paper={paper} />
          </div>
        ) : part === "ladder" ? (
          <LadderPanel s={s} stacked />
        ) : part === "params" ? (
          <ParamsPanel symbol={symbol} s={s} />
        ) : (
          <EventsPanel s={s} />
        )}
      </div>
    </div>
  );
}

function ControlBar({ s, live }: { s: QuoterStatus; live: boolean }) {
  const control = useQuoterControl();
  const remove = useRemoveQuoterBook();
  const [confirm, setConfirm] = useState(false);
  const symbol = s.market.symbol;

  return (
    <section className="flex flex-wrap items-center gap-3 rounded-md border border-line bg-panel px-3 py-2">
      <span className={cx("inline-flex h-6 items-center gap-1.5 rounded px-2 text-[11px] font-bold tracking-wider", stateTone(s.state))}>
        {s.state === "quoting" && <span className="pulse inline-block size-1.5 rounded-full bg-current" />}
        {s.state.toUpperCase()}
      </span>
      {s.reason && s.state !== "stopped" && <span className="text-xs text-accent">{s.reason}</span>}
      <span className="text-sm font-semibold">{symbol}</span>
      <span className="text-[11px] text-muted">reference {describeBlend(s.market.blend, s.market.reference)}</span>
      <div className="ml-auto flex items-center gap-2">
        <PositionMenu s={s} />
        {!s.enabled && s.orders.length === 0 && (
          <Button tone="ghost" size="xs" disabled={remove.isPending} onClick={() => remove.mutate(symbol)} title="Stop managing this book">
            <Trash2 size={12} /> Remove
          </Button>
        )}
        {/* Stopping is up in the header, next to the cancel buttons. */}
        {!s.enabled && (
          <Button tone="primary" disabled={control.isPending} onClick={() => (live ? setConfirm(true) : control.mutate({ action: "start", symbol }))}>
            <Play size={12} /> Start quoting
          </Button>
        )}
      </div>
      {confirm && (
        <ConfirmStart
          title={`Start quoting ${symbol}?`}
          body={`The quoter will place and keep moving real post-only orders on the production exchange, using up to $${fmtQty(s.balances.budgetQuote, 2)} of ${s.market.quoteSymbol} and ${fmtQty(s.balances.budgetBase)} ${s.market.baseSymbol}. The ladder below shows what it will quote first. Stop pulls every order.`}
          onClose={() => setConfirm(false)}
          onConfirm={() => control.mutate({ action: "start", symbol })}
        />
      )}
    </section>
  );
}

// ---------- cards ----------

// The narrowest a card reads well. A pair of cards needs two of these side by side, or it shows one
// at a time behind tabs.
const CARD_MIN = 280;

// Set by a pair of cards showing one at a time: the card's header shows the pair's tabs in place
// of its title.
const CardTabs = createContext<{ tabs: { key: string; label: string }[]; active: string; onSelect: (key: string) => void } | null>(null);

function Card({ title, children, action, plain }: { title: ReactNode; children: React.ReactNode; action?: ReactNode; plain?: boolean }) {
  const tabs = useContext(CardTabs);
  return (
    <section className="flex h-full min-h-0 flex-col rounded-md border border-line bg-panel">
      <h2 className="flex min-h-5 shrink-0 items-center px-3 pt-2 pb-1.5 gap-2 text-[11px] font-semibold uppercase tracking-wider text-muted">
        {tabs ? (
          <span role="tablist" className="-ml-1.5 flex gap-0.5">
            {tabs.tabs.map((t) => (
              <button
                key={t.key}
                type="button"
                role="tab"
                aria-selected={t.key === tabs.active}
                onClick={() => tabs.onSelect(t.key)}
                className={cx("rounded px-1.5 py-0.5 uppercase tracking-wider", t.key === tabs.active ? "bg-raised text-ink" : "text-faint hover:text-ink")}
              >
                {t.label}
              </button>
            ))}
          </span>
        ) : (
          title
        )}
        {/* Pulled into the header's line, so a button doesn't make this card's header taller than its neighbours'. */}
        {action && <span className="-my-1.5 ml-auto normal-case tracking-normal">{action}</span>}
      </h2>
      <div className="min-h-0 flex-1 overflow-y-auto px-3 pb-1.5">
        {plain ? <div className="text-xs">{children}</div> : <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-[3px] text-xs">{children}</dl>}
      </div>
    </section>
  );
}

// Two related cards: side by side when there's room for both, otherwise one at a time with tabs in
// its header. Each pair measures its own width, so the panel can be any size; the tab you pick is
// remembered.
function CardPair({ id, cards }: { id: string; cards: { key: string; label: string; node: ReactNode }[] }) {
  const ref = useRef<HTMLDivElement>(null);
  const [wide, setWide] = useState(true);
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(([e]) => setWide(e!.contentRect.width >= 2 * CARD_MIN + 8));
    ro.observe(el);
    return () => ro.disconnect();
  }, []);
  const keys = cards.map((c) => c.key);
  const [active, setActive] = useStoredChoice(`cefi-console:quoter-cards-${id}`, keys[0]!, keys);
  // One element measured in both modes, so switching never loses the observer.
  return (
    <div ref={ref} className={cx("h-full min-h-0", wide && "grid grid-cols-2 gap-2")}>
      {wide ? (
        cards.map((c) => <Fragment key={c.key}>{c.node}</Fragment>)
      ) : (
        <CardTabs.Provider value={{ tabs: cards.map(({ key, label }) => ({ key, label })), active, onSelect: setActive }}>
          {cards.find((c) => c.key === active)?.node}
        </CardTabs.Provider>
      )}
    </div>
  );
}

function Row({ label, children, title }: { label: string; children: React.ReactNode; title?: string }) {
  return (
    <>
      <dt className="whitespace-nowrap text-muted" title={title}>
        {label}
      </dt>
      <dd className="num whitespace-nowrap text-right">{children}</dd>
    </>
  );
}

function signedUsd(v: number) {
  if (Math.abs(v) < 0.005) v = 0; // no "−$0.00"
  return <span className={v > 0 ? "text-buy" : v < 0 ? "text-sell" : ""}>{(v > 0 ? "+" : v < 0 ? "−" : "") + fmtUsd(Math.abs(v))}</span>;
}

function signed(v: string | number, decimals = 2) {
  const n = Number(v);
  return <span className={n > 0 ? "text-buy" : n < 0 ? "text-sell" : ""}>{(n > 0 ? "+" : "") + fmtQty(n, decimals)}</span>;
}

function PricesCard({ s, paper }: { s: QuoterStatus; paper: boolean }) {
  const ref = s.reference;
  return (
    <Card title="Prices">
      <Row label="Reference" title={`${describeBlend(s.market.blend, s.market.reference)}; the age is since its price last changed`}>
        {ref ? fmtPrice(ref.mid) : "—"} <span className="text-faint">{ref ? `${(ref.ageMs / 1000).toFixed(1)}s` : ""}</span>
      </Row>
      <Row
        label="Book bid / mid / ask"
        title={`${paper ? "The exchange's best bid and ask; in paper mode, the reference's" : "The exchange's best bid and ask"}, and the BBO mid between them`}
      >
        <span className="text-buy">{s.bestBid ? fmtPrice(s.bestBid) : "—"}</span> / <span className="text-muted">{bboMid(s.bestBid, s.bestAsk)}</span> /{" "}
        <span className="text-sell">{s.bestAsk ? fmtPrice(s.bestAsk) : "—"}</span>
      </Row>
      <Row label="Quoting mid" title="The reference after inventory skew">
        {s.mid ? fmtPrice(s.mid) : "—"}
      </Row>
      <Row label="Skew" title="How far inventory skew moves the mid toward getting flat">
        {s.skewBps && ref && s.mid ? <FromMid price={s.mid} mid={ref.mid} digits={2} /> : "none"}
      </Row>
      <Row label="Bid from mid" title="The book's best bid against the reference mid">
        <FromMid price={s.bestBid} mid={ref?.mid} />
      </Row>
      <Row label="Ask from mid" title="The book's best ask against the reference mid">
        <FromMid price={s.bestAsk} mid={ref?.mid} />
      </Row>
    </Card>
  );
}

// The BBO mid, to one decimal past the book's prices, so a half tick shows: 448.976 between
// 448.601 and 449.351.
function bboMid(bid: string | null | undefined, ask: string | null | undefined) {
  const b = Number(bid);
  const a = Number(ask);
  if (!(b > 0) || !(a > 0)) return "—";
  const decimals = Math.max(...[bid!, ask!].map((p) => (p.includes(".") ? p.length - p.indexOf(".") - 1 : 0)));
  return fmtPrice(((a + b) / 2).toFixed(decimals + 1).replace(/\.?0+$/, ""));
}

// How far a price sits from the mid, negative below it and positive above, both ways.
function fromMid(price: string | null | undefined, mid: string | null | undefined, digits = 1) {
  const p = Number(price);
  const m = Number(mid);
  if (!(p > 0) || !(m > 0)) return null;
  const diff = p - m;
  const sign = diff > 0 ? "+" : diff < 0 ? "−" : "";
  return { bps: `${sign}${Math.abs((diff / m) * 10_000).toFixed(digits)} bps`, usd: sign + smallUsd(diff) };
}

// That distance in the chosen unit, with the other one faint after it.
function FromMid({ price, mid, digits = 1 }: { price: string | null | undefined; mid: string | null | undefined; digits?: number }) {
  const units = useUnits();
  const d = fromMid(price, mid, digits);
  if (!d) return <span className="text-faint">—</span>;
  return (
    <>
      {units === "bps" ? d.bps : d.usd} <span className="text-faint">· {units === "bps" ? d.usd : d.bps}</span>
    </>
  );
}

// The same distance stacked small under a ladder price, in the chosen unit only.
function MidOffset({ price, mid }: { price: string | undefined; mid: string | undefined }) {
  const units = useUnits();
  const d = fromMid(price, mid);
  if (!d) return null;
  return (
    <span className="block text-[10px] leading-tight text-faint" title="From the reference mid">
      {units === "bps" ? d.bps : d.usd}
    </span>
  );
}

function PositionCard({ s }: { s: QuoterStatus }) {
  const p = s.position;
  const base = s.market.baseSymbol;
  const quote = quoteUnit(s.market.quoteSymbol);
  const sinceText = new Date(p.since).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const sinceDay = new Date(p.since).toLocaleDateString([], { month: "short", day: "numeric" });
  return (
    <Card
      title="Position"
      action={
        <span className="flex items-center gap-1">
          <span className="num text-[11px] whitespace-nowrap text-faint" title={`Volume: ${fmtUsd(Number(p.volumeQuote))}, ${fmtQty(p.volumeBase)} ${base}`}>
            ${compact(p.volumeQuote)} ·
          </span>
          <span
            className="num text-[11px] whitespace-nowrap text-faint"
            title={`When this book's position started counting (${sinceText}): its first start, or the last reset. Carried across quoter restarts`}
          >
            since {sinceDay}
          </span>
        </span>
      }
    >
      {/* Six rows at most, like the cards beside it, so it fits their height without scrolling. */}
      <Row label="Change" title={`Bought minus sold since ${sinceText}, at its average cost, ${fmtPrice(p.avgCost)}`}>
        {signed(p.qty, 6)} {base}
        {Number(p.qty) !== 0 && <span className="text-faint"> @ {shortPrice(p.avgCost)}</span>}
      </Row>
      <Row
        label="PnL"
        title={`Realized / open${p.fees === undefined ? "" : " / fees"}. Realized: on what's been bought and sold back. Open: the rest marked to the reference mid.${
          p.fees === undefined ? "" : " Fees: what the exchange charged, turning up a few seconds after each fill."
        }`}
      >
        {signedUsd(Number(p.realizedPnl))} <span className="text-faint">/</span> {signedUsd(Number(p.unrealizedPnl))}
        {p.fees !== undefined && (
          <>
            {" "}
            <span className="text-faint">/</span> {feeUsd(p.fees)}
          </>
        )}
      </Row>
      <Row
        label="Net / exit"
        title={`Net: realized plus open, less fees.${p.exit ? " " + exitTitle(p.exit, Number(p.qty), s.reference ? Number(s.reference.mid) : null) : ""}`}
      >
        {signedUsd(netPnl(p))} <span className="text-faint">/</span>{" "}
        {p.exit ? (
          <>
            {signedUsd(Number(p.exit.pnl))}
            {(Number(p.exit.qty) < Math.abs(Number(p.qty)) || p.exit.source === "top") && <span className="text-accent">*</span>}
          </>
        ) : (
          <span className="text-faint">—</span>
        )}
      </Row>
      {p.vwap !== undefined && <VwapRow label="VWAP total" v={p.vwap} s={s} late={!!p.vwap && Date.parse(p.vwap.since) - Date.parse(p.since) > 60_000} />}
      {p.vwap24h && <VwapRow label="VWAP 24h" v={p.vwap24h} s={s} />}
      {p.limit && (p.limit.target || Number(p.limit.max) > 0) && (
        <Row label="Inventory" title={p.limit.target ? "What it has to quote with against the quoting inventory" : "Inventory against the max position change"}>
          <InventoryBar
            lean={p.limit.ratio ?? Number(p.qty) / Number(p.limit.max)}
            target={p.limit.target}
            max={Number(p.limit.max)}
            buyRoom={Number(p.limit.buyRoom)}
            sellRoom={Number(p.limit.sellRoom)}
            base={base}
          />
        </Row>
      )}
    </Card>
  );
}

// A price in little room: cents from a dollar up, since its tooltip has the rest.
function shortPrice(v: string): string {
  return Number(v) >= 1 ? fmtPrice(v, 2) : fmtPrice(v, 6);
}

// What the book bought and sold at on average, after fees, and the gap between: green when it sold
// above what it paid.
// late: it counts from after the position does, so it gets a * and its tooltip says so.
function VwapRow({ label, v, s, late }: { label: string; v: QuoterVwap | null; s: QuoterStatus; late?: boolean }) {
  const units = useUnits();
  const decimals = vwapDecimals(s.bestBid, s.bestAsk);
  if (!v)
    return (
      <Row label={label} title={VWAP_UNKNOWN}>
        <span className="text-faint">—</span>
      </Row>
    );
  const gap = vwapGap(v);
  return (
    <Row label={label} title={vwapTitle(v, s.market.baseSymbol, decimals) + (late ? ". * Earlier fills weren't kept, so what was held then counts at its average cost" : "")}>
      {v.buy ? shortPrice(v.buy.price) : "—"} <span className="text-faint">/</span> {v.sell ? shortPrice(v.sell.price) : "—"}
      {gap && (
        <span className={cx("ml-1.5", gap.usd > 0 ? "text-buy" : gap.usd < 0 ? "text-sell" : "text-faint")}>
          {gap.usd > 0 ? "+" : gap.usd < 0 ? "−" : ""}
          {units === "bps" ? `${Math.abs(gap.bps).toFixed(Math.abs(gap.bps) >= 100 ? 0 : 1)} bps` : smallUsd(gap.usd)}
        </span>
      )}
      {late && <span className="text-accent">*</span>}
    </Row>
  );
}

// Exit PnL's tooltip: how far down the book closing goes, and the unwind cost against the mid mark.
function exitTitle(x: QuoterExit, position: number, mark: number | null): string {
  const qty = Number(x.qty);
  const u = unwind(position, mark, Number(x.price), qty);
  return [
    `Exit PnL: closing the position against the exchange's book, around this book's own orders, at an average ${fmtPrice(x.price)} over ${x.levels} level${x.levels === 1 ? "" : "s"}`,
    qty < Math.abs(position) && `only ${fmtQty(x.qty)} of it: the book is too thin for the rest`,
    x.source === "top" && "priced off the best bid or ask alone",
    "against the average cost, before fees",
    u.unwindUsd !== null &&
      u.unwindBps !== null &&
      `unwind cost ${u.unwindUsd < 0 ? "−" : "+"}${smallUsd(u.unwindUsd)}, ${Math.abs(u.unwindBps).toFixed(1)} bps ${u.unwindBps < 0 ? "worse" : "better"} than the mid`,
  ]
    .filter(Boolean)
    .join("; ");
}

const PILL = "ml-1 inline-block min-w-11 rounded px-1 text-center text-[11px] font-medium";
const TONE = { ok: "bg-buy-soft text-buy", warn: "bg-accent-soft text-accent", high: "bg-sell-soft text-sell" };

function StockPill({ s }: { s: QuoterStock }) {
  return <span className={cx(PILL, TONE[stockTone(s)])}>{s.leftPct.toFixed(0)}%</span>;
}

function BalancesCard({ s }: { s: QuoterStatus }) {
  const b = s.balances;
  const base = s.market.baseSymbol;
  const quote = s.market.quoteSymbol;
  return (
    <Card title="Budget">
      <Row label={`${quote} cash`} title={s.cash ? cashTitle(quote, s.cash) : "What the book can bid with, against Max quote to use or the value of its target inventory: shows once balances are in"}>
        {s.cash ? (
          <>
            {fmtQty(s.cash.have, 2)} / {fmtQty(s.cash.target, 2)} <StockPill s={s.cash} />
          </>
        ) : (
          <span className="text-faint">—</span>
        )}
      </Row>
      <Row label={`${quote} in bids`} title={`${quote} the bids hold now, out of what they may hold: the cash above less 0.5% kept back for fees`}>
        {fmtQty(b.heldQuote, 2)} / {fmtQty(b.budgetQuote, 2)}
      </Row>
      <Row
        label={`${base} stock`}
        title={s.stock ? stockTitle(base, s.stock, !!s.topUp?.enabled) : "On CeFi, against Quoting inventory or the max position change: shows once balances and the reference are in"}
      >
        {s.stock ? (
          <>
            {fmtQty(s.stock.have, 4)} / {fmtQty(s.stock.target, 4)} <StockPill s={s.stock} />
          </>
        ) : (
          <span className="text-faint">—</span>
        )}
      </Row>
      <Row label={`${base} in asks`} title={`${base} the asks hold now, out of what they may hold. Near all of it is normal when stock is low`}>
        {fmtQty(b.heldBase, 4)} / {fmtQty(b.budgetBase, 4)}
      </Row>
      <Row label="Free" title={`Unused in the ledger every book draws on, less what's always kept${b.readAt ? `. Balances read ${new Date(b.readAt).toLocaleTimeString()}` : ""}`}>
        {fmtUsd(Number(b.freeQuote))} <span className="text-faint">/</span> {fmtQty(b.freeBase, 4)} {base}
      </Row>
      {Number(b.keptBase ?? 0) > 0 || Number(b.keptQuote ?? 0) > 0 ? (
        <Row label="Always kept" title="No order may use it: Always keep in USDC (quoter settings), and this book's Always keep">
          {fmtUsd(Number(b.keptQuote ?? 0))} <span className="text-faint">/</span> {fmtQty(b.keptBase ?? "0", 4)} {base}
        </Row>
      ) : (
        <Row label="Read">{b.readAt ? new Date(b.readAt).toLocaleTimeString() : "not yet"}</Row>
      )}
    </Card>
  );
}

function ActivityCard({ s }: { s: QuoterStatus }) {
  const st = s.stats;
  const reset = useResetQuoterRejects();
  const any = st.rejects + st.errors + (st.rateLimited ?? 0) + (st.rateLimitPauses ?? 0) > 0;
  return (
    <Card
      title="Activity"
      action={
        any && (
          <Button
            size="xs"
            tone="ghost"
            disabled={reset.isPending}
            onClick={() => reset.mutate(s.market.symbol)}
            title={`Start ${s.market.symbol}'s reject, error and rate-limit counts from zero. Requests, fills and the position keep counting`}
          >
            <RotateCcw size={12} /> Reset rejects
          </Button>
        )
      }
    >
      <Row label="New / modify / cancel" title="Requests sent">
        {st.creates} / {st.modifies} / {st.cancels}
      </Row>
      <Row label="Fills / rejects">
        <span className="text-buy">{st.fills}</span> / <span className={st.rejects ? "text-sell" : ""}>{st.rejects}</span>
        {st.errors > 0 && <span className="text-sell"> · {st.errors} errors</span>}
      </Row>
      <Row label="Takes / filled" title="IOC orders sent to cross the spread (profit taker and takeout), and how many traded">
        {st.takes} / <span className={st.takeFills ? "text-buy" : ""}>{st.takeFills}</span>
      </Row>
      <Row label="Maker share" title="Of the fills, how many were the ladder's resting orders being hit, rather than takes crossing the spread">
        {st.fills ? (
          <>
            {Math.round((100 * (st.fills - st.takeFills)) / st.fills)}%{" "}
            <span className="text-faint">
              · {st.fills - st.takeFills} of {st.fills}
            </span>
          </>
        ) : (
          "—"
        )}
      </Row>
      <Row label="Modify share" title="Of the requests that changed a resting order, how many were modifies rather than cancels">
        {st.modifies + st.cancels ? `${Math.round((100 * st.modifies) / (st.modifies + st.cancels))}%` : "—"}
      </Row>
      <Row
        label="Rate limit hits"
        title="Times this book's request hit the exchange's rate limit and paused every book, and how many of its requests were refused for it"
      >
        <span className={st.rateLimitPauses ? "text-sell" : ""}>{st.rateLimitPauses ?? 0}</span>
        <span className="text-faint"> · {st.rateLimited ?? 0} refused</span>
      </Row>
    </Card>
  );
}

// ---------- ladder ----------

function LadderPanel({ s, stacked }: { s: QuoterStatus; stacked?: boolean }) {
  const levels = Math.max(Number(s.params.levels ?? 0), ...s.orders.map((o) => o.level + 1), ...s.targets.map((t) => t.level + 1));
  const find = <T extends { level: number }>(list: T[], side: string, level: number, sideOf: (x: T) => string) =>
    list.find((x) => x.level === level && sideOf(x) === side);
  const rows = Array.from({ length: levels }, (_, level) => ({
    level,
    bid: find(s.orders, "BUY", level, (o) => o.side),
    ask: find(s.orders, "SELL", level, (o) => o.side),
    bidTarget: find(s.targets, "BUY", level, (t: QuoterTarget) => t.side),
    askTarget: find(s.targets, "SELL", level, (t: QuoterTarget) => t.side),
  }));
  const th = "px-2 py-1.5 font-medium";
  const mid = s.reference?.mid;
  return (
    <Panel
      className="h-full"
      title={s.enabled ? "Ladder" : <span title="Stopped: what it would quote once started">Ladder · preview</span>}
      center={<LadderSpread s={s} />}
    >
      <div className="h-full overflow-auto">
        {stacked ? (
          <StackedLadder rows={rows} mid={mid} />
        ) : (
          <div className="overflow-x-auto">
            <table className="num w-full text-xs">
              <thead className="text-[11px] text-muted">
                <tr className="border-b border-line">
                  <th className={cx(th, "text-left")}>Status</th>
                  <th className={cx(th, "text-right")}>Size</th>
                  <th className={cx(th, "text-right text-buy")}>Bid</th>
                  <th className={cx(th, "text-right")}>Target</th>
                  <th className={cx(th, "text-center")}>Lvl</th>
                  <th className={cx(th, "text-left")}>Target</th>
                  <th className={cx(th, "text-left text-sell")}>Ask</th>
                  <th className={cx(th, "text-left")}>Size</th>
                  <th className={cx(th, "text-right")}>Status</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r) => (
                  <tr key={r.level} className="border-b border-line/60">
                    <td className="px-2 py-1.5">{r.bid && <OrderBadge o={r.bid} />}</td>
                    <td className="px-2 py-1.5 text-right">{r.bid ? <Size o={r.bid} /> : r.bidTarget ? <TargetSize t={r.bidTarget} /> : null}</td>
                    <td className="px-2 py-1.5 text-right text-buy">
                      {r.bid ? <OrderPrice o={r.bid} /> : "—"}
                      {r.bid && <MidOffset price={r.bid.pendingPrice ?? r.bid.price} mid={mid} />}
                    </td>
                    <td className="px-2 py-1.5 text-right text-faint">
                      {r.bidTarget && fmtPrice(r.bidTarget.price)}
                      {r.bidTarget && <MidOffset price={r.bidTarget.price} mid={mid} />}
                      {r.bidTarget?.setter && <SetterMark />}
                    </td>
                    <td className="px-2 py-1.5 text-center text-muted">{r.level}</td>
                    <td className="px-2 py-1.5 text-faint">
                      {r.askTarget && fmtPrice(r.askTarget.price)}
                      {r.askTarget && <MidOffset price={r.askTarget.price} mid={mid} />}
                      {r.askTarget?.setter && <SetterMark />}
                    </td>
                    <td className="px-2 py-1.5 text-sell">
                      {r.ask ? <OrderPrice o={r.ask} /> : "—"}
                      {r.ask && <MidOffset price={r.ask.pendingPrice ?? r.ask.price} mid={mid} />}
                    </td>
                    <td className="px-2 py-1.5">{r.ask ? <Size o={r.ask} /> : r.askTarget ? <TargetSize t={r.askTarget} /> : null}</td>
                    <td className="px-2 py-1.5 text-right">{r.ask && <OrderBadge o={r.ask} />}</td>
                  </tr>
                ))}
                {levels === 0 && (
                  <tr>
                    <td colSpan={9}>
                      <Empty>Nothing to show yet</Empty>
                    </td>
                  </tr>
                )}
              </tbody>
            </table>
          </div>
        )}
        <Help>
          <p className="border-t border-line px-3 py-2 text-[11px] leading-relaxed text-faint">
            Target is where the strategy wants each order this cycle; Bid and Ask are where the orders rest, with an arrow while a modify is in flight. An order
            only moves once its target is at least the modify threshold away ({s.params.modifyThresholdBps} bps). Size is what is still resting, in{" "}
            {s.market.baseSymbol}, with its value in USD under it. Under each price is its distance from the reference mid, in bps or dollars by the switch in
            the All books bar.
          </p>
        </Help>
      </div>
    </Panel>
  );
}

interface LadderRow {
  level: number;
  bid?: QuoterOrder;
  ask?: QuoterOrder;
  bidTarget?: QuoterTarget;
  askTarget?: QuoterTarget;
}

// The ladder for a narrow screen, like an order book: asks above, the farthest level first, then the
// reference mid, then bids from level 0 down.
function StackedLadder({ rows, mid }: { rows: LadderRow[]; mid: string | undefined }) {
  const th = "px-2 py-1.5 font-medium";
  const row = (r: LadderRow, side: "BUY" | "SELL") => {
    const o = side === "BUY" ? r.bid : r.ask;
    const t = side === "BUY" ? r.bidTarget : r.askTarget;
    return (
      <tr key={`${side}${r.level}`} className="border-b border-line/60">
        <td className="px-2 py-1.5 text-center text-muted">{r.level}</td>
        <td className={cx("px-2 py-1.5 text-right", side === "BUY" ? "text-buy" : "text-sell")}>
          {o ? <OrderPrice o={o} /> : "—"}
          {o && <MidOffset price={o.pendingPrice ?? o.price} mid={mid} />}
        </td>
        <td className="px-2 py-1.5 text-right text-faint">
          {t && fmtPrice(t.price)}
          {t && <MidOffset price={t.price} mid={mid} />}
        </td>
        <td className="px-2 py-1.5 text-right">{o ? <Size o={o} /> : t ? <TargetSize t={t} /> : null}</td>
        <td className="px-2 py-1.5 text-right">{o && <OrderBadge o={o} />}</td>
      </tr>
    );
  };
  return (
    <table className="num w-full text-xs">
      <thead className="text-[11px] text-muted">
        <tr className="border-b border-line">
          <th className={cx(th, "text-center")}>Lvl</th>
          <th className={cx(th, "text-right")}>Price</th>
          <th className={cx(th, "text-right")}>Target</th>
          <th className={cx(th, "text-right")}>Size</th>
          <th className={cx(th, "text-right")}>Status</th>
        </tr>
      </thead>
      <tbody>
        {[...rows].reverse().map((r) => row(r, "SELL"))}
        <tr className="border-b border-line bg-raised/50">
          <td className="px-2 py-1.5 text-center text-[10px] text-faint uppercase">Mid</td>
          <td className="px-2 py-1.5 text-right">{mid ? fmtPrice(mid) : "—"}</td>
          <td colSpan={3} />
        </tr>
        {rows.map((r) => row(r, "BUY"))}
        {rows.length === 0 && (
          <tr>
            <td colSpan={5}>
              <Empty>Nothing to show yet</Empty>
            </td>
          </tr>
        )}
      </tbody>
    </table>
  );
}

// The spread between the ladder's own best bid and best ask: what's resting, or what it would quote
// when nothing rests yet (a stopped book's preview).
function LadderSpread({ s }: { s: QuoterStatus }) {
  const units = useUnits();
  const resting = s.orders.filter((o) => !o.take && o.level >= 0);
  const bids = resting.filter((o) => o.side === "BUY").map((o) => Number(o.price));
  const asks = resting.filter((o) => o.side === "SELL").map((o) => Number(o.price));
  const fromTargets = bids.length === 0 && asks.length === 0;
  if (fromTargets) {
    for (const t of s.targets) (t.side === "BUY" ? bids : asks).push(Number(t.price));
  }
  if (bids.length === 0 || asks.length === 0) return null;
  const bid = Math.max(...bids);
  const ask = Math.min(...asks);
  const spread = ask - bid;
  const inBps = `${((spread / ((ask + bid) / 2)) * 10_000).toFixed(1)} bps`;
  const [first, second] = units === "bps" ? [inBps, fmtUsd(spread)] : [fmtUsd(spread), inBps];
  return (
    <span
      className="num text-[11px] text-muted"
      title={`${fromTargets ? "What the ladder would quote" : "The ladder's resting best bid and ask"}: ${fmtPrice(bid)} / ${fmtPrice(ask)}. Bid to ask, so it includes the maker fee on each side; the Spread parameter is each side's edge after it`}
    >
      Spread <span className="text-ink">{first}</span> · <span className="text-faint">{second}</span>
      {fromTargets && <span className="text-faint"> (target)</span>}
    </span>
  );
}

function OrderBadge({ o }: { o: QuoterOrder }) {
  return (
    <span title={`${o.externalId}${o.orderId ? ` · exchange id ${o.orderId}` : ""}${o.pendingMs ? ` · waiting ${o.pendingMs}ms` : ""}`}>
      <StatusBadge status={o.status} partial={Number(o.executed) > 0} />
    </span>
  );
}

function OrderPrice({ o }: { o: QuoterOrder }) {
  if (o.pendingPrice && o.pendingPrice !== o.price) {
    return (
      <span>
        <span className="text-faint">{fmtPrice(o.price)} → </span>
        {fmtPrice(o.pendingPrice)}
      </span>
    );
  }
  return <>{fmtPrice(o.price)}</>;
}

function Size({ o }: { o: QuoterOrder }) {
  return (
    <span title={`total ${o.qty}, filled ${o.executed}`}>
      {fmtQty(o.leaves)}
      {Number(o.executed) > 0 && <span className="text-faint"> ({fmtQty(o.executed)} filled)</span>}
      <Dollars qty={o.leaves} price={o.pendingPrice ?? o.price} />
    </span>
  );
}

function TargetSize({ t }: { t: QuoterTarget }) {
  return (
    <span className="text-faint">
      {fmtQty(t.qty)}
      <Dollars qty={t.qty} price={t.price} />
    </span>
  );
}

// The size's value at its price, stacked under it: the exchange sizes orders in the base asset,
// but a dollar figure is what most people reason in.
function Dollars({ qty, price }: { qty: string; price: string }) {
  const v = Number(qty) * Number(price);
  if (!Number.isFinite(v) || v <= 0) return null;
  return <span className="block text-[10px] leading-tight text-faint">{fmtUsd(v)}</span>;
}

// ---------- parameters ----------

function ParamsPanel({ symbol, s }: { symbol: string; s: QuoterStatus }) {
  const { data } = useQuoterParams(symbol);
  const update = useUpdateQuoterParams();
  const [draft, setDraft] = useState<Record<string, string>>({});

  // The form starts from (and resets to) what the quoter is running with.
  const current = useMemo(() => Object.fromEntries(Object.entries(data?.params ?? {}).map(([k, v]) => [k, String(v)])), [data]);
  useEffect(() => setDraft(current), [current]);

  if (!data)
    return (
      <Panel title="Parameters" className="h-full">
        <Empty>Loading…</Empty>
      </Panel>
    );

  const base = s.market.baseSymbol;
  const quote = quoteUnit(s.market.quoteSymbol);
  const unitSpec = data.schema.find((spec) => spec.key === "sizeUnit");
  const sizeUnit = draft.sizeUnit === "quote" ? "quote" : "base";
  const mid = Number(s.reference?.mid ?? 0);
  // A size field's unit follows the switch; "quote" is the quote currency; the rest are fixed.
  const unitLabel = (spec: QuoterParamSpec) => (spec.unit === "size" ? (sizeUnit === "quote" ? quote : base) : spec.unit === "quote" ? quote : spec.unit);
  const fields = data.schema.filter((spec) => spec.type !== "choice");

  const errors: Record<string, string> = {};
  for (const spec of fields) {
    const err = validate(spec, draft[spec.key] ?? "");
    if (err) errors[spec.key] = err;
  }
  const changed = data.schema.filter((spec) => (draft[spec.key] ?? "") !== current[spec.key]);
  const canApply = changed.length > 0 && changed.every((spec) => !errors[spec.key]) && !update.isPending;

  const apply = () => {
    const patch: QuoterParams = {};
    for (const spec of changed)
      patch[spec.key] =
        spec.type === "boolean"
          ? draft[spec.key] === "true"
          : spec.type === "decimal" || spec.type === "choice"
            ? draft[spec.key]!.trim()
            : Number(draft[spec.key]);
    update.mutate({ symbol, patch });
  };

  // Switching units converts every size at the reference price, so the book means the same thing
  // in the new unit. Nothing changes on the quoter until Apply.
  const switchUnit = (to: "base" | "quote") => {
    if (to === sizeUnit || !(mid > 0)) return;
    setDraft((d) => {
      const next: Record<string, string> = { ...d, sizeUnit: to };
      for (const spec of fields) if (spec.unit === "size") next[spec.key] = convertSize(d[spec.key] ?? "", mid, to);
      return next;
    });
  };

  return (
    <Panel
      className="h-full"
      title="Parameters"
      actions={
        <>
          <Button size="xs" tone="ghost" disabled={!changed.length} onClick={() => setDraft(current)} title="Back to what the quoter is running with">
            <RotateCcw size={12} /> Reset
          </Button>
          <Button size="xs" tone="primary" disabled={!canApply} onClick={apply}>
            Apply
            {changed.length ? ` ${changed.length} change${changed.length === 1 ? "" : "s"}` : ""}
          </Button>
        </>
      }
    >
      <div className="h-full overflow-y-auto">
        {unitSpec && (
          <div className="flex items-center gap-3 border-b border-line px-3 py-2">
            <span className="min-w-0 flex-1">
              <span className={cx("block text-xs font-medium", draft.sizeUnit !== current.sizeUnit && "text-info")}>Sizes in</span>
              <Help>
                <span className="block text-[11px] leading-snug text-faint">
                  {sizeUnit === "quote"
                    ? `Quote size, max position change and max base to use are in ${quote}, converted to ${base} at the reference price every cycle.`
                    : `Quote size, max position change and max base to use are in ${base}.`}{" "}
                  Switching converts them at the current price.
                </span>
              </Help>
            </span>
            <div className="flex shrink-0 rounded border border-line p-0.5" role="radiogroup" aria-label="Sizes in">
              {(["base", "quote"] as const).map((u) => (
                <button
                  key={u}
                  type="button"
                  role="radio"
                  aria-checked={sizeUnit === u}
                  disabled={!(mid > 0)}
                  title={mid > 0 ? undefined : "waiting for the reference price to convert"}
                  onClick={() => switchUnit(u)}
                  className={cx("rounded px-2 py-0.5 text-[11px] font-semibold", sizeUnit === u ? "bg-raised text-ink" : "text-muted hover:text-ink")}
                >
                  {u === "base" ? base : quote}
                </button>
              ))}
            </div>
          </div>
        )}
        <div className="divide-y divide-line/60">
          {fields.map((spec) => {
            const dirty = (draft[spec.key] ?? "") !== current[spec.key];
            const unit = unitLabel(spec);
            return (
              <Fragment key={spec.key}>
                {spec.key === "overrideFees" && <FeesHeader fees={s.fees} override={draft.overrideFees === "true"} />}
                {spec.key === "profitTaker" && (
                  <div className="bg-raised/40 px-3 py-1.5 text-[11px] font-semibold uppercase tracking-wider text-muted">Taking</div>
                )}
                <label className="grid grid-cols-[minmax(0,1fr)_9rem] items-center gap-3 px-3 py-2">
                  <span className="min-w-0">
                    <span className={cx("block text-xs font-medium", dirty && "text-info")}>
                      {spec.label}
                      {unit && <span className="ml-1 font-normal text-faint">{unit}</span>}
                    </span>
                    <Help>
                      <span className="block text-[11px] leading-snug text-faint">{spec.help}</span>
                    </Help>
                    {errors[spec.key] && <span className="block text-[11px] text-sell">{errors[spec.key]}</span>}
                  </span>
                  {spec.type === "boolean" ? (
                    <div
                      className={cx("flex justify-self-end rounded border p-0.5", dirty ? "border-info" : "border-line")}
                      role="radiogroup"
                      aria-label={spec.label}
                    >
                      {(["true", "false"] as const).map((v) => (
                        <button
                          key={v}
                          type="button"
                          role="radio"
                          aria-checked={draft[spec.key] === v}
                          onClick={() => setDraft((d) => ({ ...d, [spec.key]: v }))}
                          className={cx(
                            "rounded px-2 py-0.5 text-[11px] font-semibold",
                            draft[spec.key] === v ? "bg-raised text-ink" : "text-muted hover:text-ink",
                          )}
                        >
                          {v === "true" ? "On" : "Off"}
                        </button>
                      ))}
                    </div>
                  ) : (
                    <input
                      className={cx(inputClass, "text-right", dirty && "border-info", errors[spec.key] && "border-sell")}
                      inputMode="decimal"
                      value={draft[spec.key] ?? ""}
                      onChange={(e) => setDraft((d) => ({ ...d, [spec.key]: e.target.value }))}
                      onKeyDown={(e) => e.key === "Enter" && canApply && apply()}
                    />
                  )}
                </label>
              </Fragment>
            );
          })}
        </div>
        <Help>
          <p className="border-t border-line px-3 py-2 text-[11px] leading-relaxed text-faint">
            Changes apply to this book on its next cycle. The quoter saves them to its books file, so they're still there after a restart.
          </p>
        </Help>
      </div>
    </Panel>
  );
}

// Marks a target that would set the best bid or ask, so a fill pays the setter fee.
function SetterMark() {
  return (
    <span className="ml-1 text-[10px] text-accent" title="Sets the best price here: a fill pays the setter fee">
      set
    </span>
  );
}

// The Fees section's heading: the rates the book prices with now and where they come from, and the
// account's rates as the exchange last reported them, so an override can be checked against them.
function FeesHeader({ fees, override }: { fees: QuoterFees | undefined; override: boolean }) {
  const rates = (r: QuoterFeeRates) => `maker ${r.makerBps} · taker ${r.takerBps} · setter ${r.setterBps} bps`;
  const x = fees?.exchange;
  return (
    <div className="bg-raised/40 px-3 py-1.5">
      <div className="text-[11px] font-semibold uppercase tracking-wider text-muted">Fees</div>
      {fees && (
        <div className="num text-[11px] text-faint">
          Pricing with {rates(fees)},{" "}
          {fees.source === "exchange"
            ? "the account's rates"
            : fees.source === "override"
              ? "this book's override"
              : "these parameters until the exchange's rates are read"}
        </div>
      )}
      {x && (
        <div className="num text-[11px] text-faint" title={`read ${new Date(x.readAt).toLocaleTimeString()}`}>
          Exchange: {rates(x)}
          {x.setterFromMaker && " (no setter rate yet: setters pay the maker rate)"}
        </div>
      )}
      <Help>
        <div className="text-[11px] leading-snug text-faint">
          {override
            ? "The maker, taker and setter fees below price this book instead of the exchange's."
            : "The fees below only price this book while the exchange's rates are unknown. Turn on the override to use them instead."}{" "}
          Negative is a rebate. Spread and Take edge are both your edge after fees.
        </div>
      </Help>
    </div>
  );
}

// convertSize turns a size between the base asset and the quote currency at price. Quote amounts
// round to cents; base amounts keep four significant figures, which is finer than any lot.
export function convertSize(raw: string, price: number, to: "base" | "quote"): string {
  const v = Number(raw);
  if (raw.trim() === "" || !Number.isFinite(v) || !(price > 0)) return raw;
  if (v === 0) return "0";
  if (to === "quote") return String(Math.round(v * price * 100) / 100);
  return String(Number((v / price).toPrecision(4)));
}

// The quoter checks again and has the last word; this just catches typos before a round trip.
export function validate(spec: QuoterParamSpec, raw: string): string | undefined {
  if (spec.type === "boolean") return raw === "true" || raw === "false" ? undefined : "on or off";
  if (spec.type === "choice") return spec.options?.includes(raw) ? undefined : `one of ${spec.options?.join(", ")}`;
  const v = raw.trim();
  if (!/^-?\d+(\.\d+)?$/.test(v)) return "enter a number";
  const n = Number(v);
  if (spec.type === "integer" && !Number.isInteger(n)) return "enter a whole number";
  if (spec.min !== undefined && n < spec.min) return `at least ${spec.min}`;
  if (spec.max !== undefined && n > spec.max) return `at most ${spec.max}`;
  return undefined;
}

// ---------- events ----------

function EventsPanel({ s }: { s: QuoterStatus }) {
  const { data: session } = useSession();
  const [tab, setTab] = useStoredChoice<"events" | "trades">("cefi-console:quoter-book-pane", "events", ["events", "trades"]);
  const trades = useQuoterTrades(!!session?.quoter);
  const mine = useMemo(() => (trades.data?.trades ?? []).filter((t) => t.symbol === s.market.symbol), [trades.data, s.market.symbol]);
  const count = mine.length;
  const tabs = (
    <span role="tablist" className="-ml-1.5 flex gap-0.5">
      {(["events", "trades"] as const).map((t) => (
        <button
          key={t}
          type="button"
          role="tab"
          aria-selected={tab === t}
          onClick={() => setTab(t)}
          className={cx("rounded px-1.5 py-0.5 uppercase tracking-wider", tab === t ? "bg-raised text-ink" : "text-faint hover:text-ink")}
        >
          {t === "events" ? "Events" : `${s.market.baseSymbol} trades${count ? ` (${count})` : ""}`}
        </button>
      ))}
    </span>
  );
  if (tab === "trades")
    return (
      <Panel title={tabs} className="h-full">
        {trades.data ? (
          <TradesTable id="quoter-book-trades" trades={mine} hz={trades.data.horizonsSecs} />
        ) : (
          <Empty>{trades.error ? trades.error.message : "Loading trades…"}</Empty>
        )}
      </Panel>
    );
  return (
    <Panel title={tabs} className="h-full">
      <EventsTable events={s.events} />
    </Panel>
  );
}

const EVENT_TONE: Record<string, string> = {
  fill: "text-buy",
  take: "text-accent",
  reject: "text-sell",
  warn: "text-accent",
  param: "text-info",
  info: "text-muted",
};

interface EventRow {
  id: string;
  timeMs: number;
  kind: string;
  message: string;
}

const eventHelper = createColumnHelper<EventRow>();

// One book's recent events (what the quoter keeps per book), newest first, filterable by kind,
// time and text.
function EventsTable({ events }: { events: QuoterEvent[] }) {
  const [filters, setFilters] = useState<ColumnFiltersState>([]);
  const rows = useMemo<EventRow[]>(
    () => events.map((e, i) => ({ id: `${e.time}:${i}`, timeMs: Date.parse(e.time), kind: e.kind, message: e.message })),
    [events],
  );
  const columns = useMemo(
    () => [
      eventHelper.accessor("timeMs", {
        id: "time",
        header: "Time",
        size: 96,
        meta: { label: "Time", filter: { kind: "since" } } satisfies ColMeta,
        cell: (c) => (
          <span className="text-faint" title={new Date(c.getValue()).toLocaleString()}>
            {new Date(c.getValue()).toLocaleTimeString()}
          </span>
        ),
      }),
      eventHelper.accessor("kind", {
        id: "kind",
        header: "Kind",
        size: 72,
        meta: { label: "Kind", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => <span className={cx("text-[10px] font-semibold uppercase tracking-wide", EVENT_TONE[c.getValue()])}>{c.getValue()}</span>,
      }),
      eventHelper.accessor("message", {
        id: "message",
        header: "Message",
        size: 520,
        meta: { label: "Message", filter: { kind: "text" }, grow: true } satisfies ColMeta,
        cell: (c) => <span title={c.getValue()}>{c.getValue()}</span>,
      }),
    ],
    [],
  );
  const facets = useMemo(() => {
    const m = new Map<string, number>();
    for (const r of rows) m.set(r.kind, (m.get(r.kind) ?? 0) + 1);
    return { kind: [...m].map(([value, count]) => ({ value, count })).sort((a, b) => b.count - a.count) };
  }, [rows]);
  return (
    <DataTable<EventRow>
      id="quoter-book-events"
      data={rows}
      columns={columns as ColumnDef<EventRow, unknown>[]}
      getRowId={(r) => r.id}
      defaultSorting={[{ id: "time", desc: true }]}
      filters={filters}
      onFiltersChange={setFilters}
      facets={facets}
      empty="No events yet"
    />
  );
}

// ---------- totals across books ----------

function bps(v: number | null | undefined, digits = 1) {
  if (v === null || v === undefined || !Number.isFinite(v)) return <span className="text-faint">—</span>;
  return <span className={v > 0 ? "text-buy" : v < 0 ? "text-sell" : ""}>{(v > 0 ? "+" : "") + v.toFixed(digits)}</span>;
}

function pct(v: number | null | undefined) {
  if (v === null || v === undefined || !Number.isFinite(v)) return <span className="text-faint">—</span>;
  return <span className={v >= 0.5 ? "text-buy" : v < 0 ? "text-sell" : "text-accent"}>{Math.round(v * 100)}%</span>;
}

const barLabel = "text-[10px] font-semibold uppercase tracking-wider text-muted";
// On a phone the pieces of an item wrap whole, rather than squeezing into a narrow column.
const barItem = "flex items-baseline gap-1.5 max-md:flex-wrap max-md:gap-y-0.5";

// A summary bar: a name, its figures on one baseline, and a button on the right that opens what
// sits under it. The button never makes the bar taller.
function SummaryBar({ name, children, button }: { name: string; children: ReactNode; button: ReactNode }) {
  return (
    // On a phone the name and buttons share the first line and the figures wrap below them.
    <section className="num flex items-center gap-3 rounded-md border border-line bg-panel px-3 py-1.5 text-xs max-md:flex-wrap max-md:py-3">
      <span className={cx(barLabel, "w-[4.5rem] shrink-0 max-md:mr-auto max-md:w-auto")}>{name}</span>
      <div className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-6 gap-y-1 max-md:order-last max-md:basis-full max-md:gap-y-2.5">{children}</div>
      {button}
    </section>
  );
}

function OpenButton({
  open,
  onToggle,
  icon,
  label,
  title,
}: {
  open: boolean;
  onToggle: (open: boolean) => void;
  icon: ReactNode;
  label: string;
  title: string;
}) {
  return (
    <Button size="xs" tone="ghost" className="-my-1 shrink-0" aria-expanded={open} onClick={() => onToggle(!open)} title={title}>
      {icon} {label} {open ? <ChevronUp size={12} /> : <ChevronDown size={12} />}
    </Button>
  );
}

// Results across every book; opens the monitor: the open PnL and the quoting, book by book.
function AllBooksBar({ d, open, onToggle, onUnits }: { d: QuoterDeskStatus; open: boolean; onToggle: (open: boolean) => void; onUnits: (u: Units) => void }) {
  const units = useUnits();
  if (!d.books.length) return null;
  const t = d.trades;
  return (
    <SummaryBar
      name="All books"
      button={
        <>
          <UnitsSwitch units={units} onUnits={onUnits} />
          <OpenButton
            open={open}
            onToggle={onToggle}
            icon={<Radar size={12} />}
            label="Monitor"
            title={open ? "Close the monitor" : "Every book at once: its PnL, and what it's quoting against the exchange"}
          />
        </>
      }
    >
      {d.totals.map((x) => {
        const pnl = netPnl(x);
        return (
          <Fragment key={x.quote}>
            <span className={barItem} title="Realized plus unrealized, less fees, since each book's position started counting">
              <span className={barLabel}>PnL</span>
              {signed(pnl)} {quoteUnit(x.quote)}
              <span className="text-faint">
                ({signed(x.realizedPnl)} realized · {signed(x.unrealizedPnl)} open{x.fees !== undefined && <> · {feeUsd(x.fees)} fees</>})
              </span>
            </span>
            <span className={barItem}>
              <span className={barLabel}>Volume</span>
              {fmtUsd(Number(x.volumeQuote))}
            </span>
          </Fragment>
        );
      })}
      {t.trades > 0 && (
        <span
          className={barItem}
          title={
            units === "bps"
              ? "Notional-weighted edge at fill, and what was left of it at each mark-out"
              : "Edge at fill in dollars, summed, and what was left of it at each mark-out"
          }
        >
          <span className={barLabel}>Edge</span>
          {money(units === "bps" ? t.edgeBps : t.edgePnl, units)} at fill
          {t.horizonsSecs.map((h, i) => (
            <span key={h}>
              · {money(units === "bps" ? t.markouts[i] : t.markedPnl[i], units)} at +{h}s
            </span>
          ))}
          {units === "bps" && <span className="text-faint">bps</span>}
        </span>
      )}
    </SummaryBar>
  );
}

// What every book has been doing; opens every trade this run.
function ActivityBar({ d, open, onToggle }: { d: QuoterDeskStatus; open: boolean; onToggle: (open: boolean) => void }) {
  const reset = useResetQuoterRejects();
  if (!d.books.length) return null;
  const any = d.totals.some((x) => x.stats.rejects + x.stats.errors + (x.stats.rateLimited ?? 0) + (x.stats.rateLimitPauses ?? 0) > 0);
  return (
    <SummaryBar
      name="Activity"
      button={
        <>
          {any && (
            <Button
              size="xs"
              tone="ghost"
              className="-my-1 shrink-0"
              disabled={reset.isPending}
              onClick={() => reset.mutate(undefined)}
              title="Start every book's reject, error and rate-limit counts from zero. Requests, fills and positions keep counting"
            >
              <RotateCcw size={12} /> Reset rejects
            </Button>
          )}
          <OpenButton
            open={open}
            onToggle={onToggle}
            icon={<ChartColumn size={12} />}
            label={`Trades${d.trades.trades ? ` (${d.trades.trades})` : ""}`}
            title={open ? "Close trades" : "Edge retention by book, and every trade across the books"}
          />
        </>
      }
    >
      {d.totals.map((x) => {
        const st = x.stats;
        const maker = st.fills - st.takeFills;
        return (
          <Fragment key={x.quote}>
            <span className={barItem} title="New, modify and cancel requests sent">
              <span className={barLabel}>Requests</span>
              {st.creates} new · {st.modifies} modify · {st.cancels} cancel
            </span>
            <span className={barItem}>
              <span className={barLabel}>Fills</span>
              <span className="text-buy">{st.fills}</span>
              <span className="text-faint">· {st.takeFills} from takes</span>
              {st.rejects > 0 && <span className="text-sell">· {st.rejects} rejects</span>}
            </span>
            <span className={barItem} title="Of the fills, how many were the ladders' resting orders being hit, rather than takes crossing the spread">
              <span className={barLabel}>Maker</span>
              {st.fills ? (
                <>
                  {Math.round((100 * maker) / st.fills)}%
                  <span className="text-faint">
                    · {maker} of {st.fills} fills
                  </span>
                </>
              ) : (
                <span className="text-faint">—</span>
              )}
            </span>
          </Fragment>
        );
      })}
    </SummaryBar>
  );
}

// Live use of the exchange's order budget: new orders and modifies in the last second and the last
// minute, against ORDER_RATE_LIMIT and ORDER_RATE_LIMIT_PER_MIN, and the busiest second in the last
// minute. Then the times the quoter hit the exchange's rate limit anyway (each one paused every
// book) and the requests refused.
const rateLimitHits = (d: QuoterDeskStatus) => d.totals.reduce((n, x) => n + (x.stats.rateLimitPauses ?? 0), 0);
const showsRateLimit = (d: QuoterDeskStatus) => !!d.rateLimit || rateLimitHits(d) > 0;

function RateLimitItem({ d }: { d: QuoterDeskStatus }) {
  const hits = rateLimitHits(d);
  const refused = d.totals.reduce((n, x) => n + (x.stats.rateLimited ?? 0), 0);
  const rl = d.rateLimit;
  if (!showsRateLimit(d)) return null;
  const paused = rl?.pausedForMs ?? 0;
  const perSec = rl?.perSec ?? 0;
  const perMin = rl?.perMin ?? 0;
  return (
    <span
      className={barItem}
      title={
        "New orders and modifies sent in the last second and the last minute, against the quoter's own limits (ORDER_RATE_LIMIT, ORDER_RATE_LIMIT_PER_MIN), and the busiest second in the last minute. " +
        "The exchange limits each account per second and per minute; cancels don't count. " +
        "Hits are times the exchange rejected requests for its rate limit anyway; each one pauses every book's new orders and modifies for 1s, doubling up to 30s while it keeps happening."
      }
    >
      <span className={cx(barLabel, "max-md:hidden")}>Rate limit</span>
      {rl?.used !== undefined && (
        <>
          <Usage used={rl.used} limit={perSec} unit="s" />
          <span className="text-faint">·</span>
          {rl.usedMin !== undefined && (
            <>
              <Usage used={rl.usedMin} limit={perMin} unit="min" />
              <span className="text-faint">·</span>
            </>
          )}
          <span className="text-faint">
            peak <span className={load(rl.peak ?? 0, perSec)}>{rl.peak ?? 0}</span>/s ·
          </span>
        </>
      )}
      {paused > 0 && <span className="text-accent">paused {(paused / 1000).toFixed(1)}s ·</span>}
      {hits ? (
        <>
          <span className="text-sell">
            hit {hits} {hits === 1 ? "time" : "times"}
          </span>
          <span className="text-faint">
            · {refused} refused{rl?.lastAt ? ` · last ${ago(Date.parse(rl.lastAt))}` : ""}
          </span>
        </>
      ) : (
        <span className="text-faint">not hit</span>
      )}
      {rl?.used === undefined && perSec ? <span className="text-faint">· {perSec}/s</span> : null}
    </span>
  );
}

// DeFi quotes the top-ups asked for in the last minute, against their own limit (DeFi quotes share
// one rate limit with every user of the gateway), and the 429s the gateway sent back anyway.
function DefiQuotesItem({ d }: { d: QuoterDeskStatus }) {
  const q = d.defiQuotes;
  const asked = d.totals.reduce((n, x) => n + (x.stats.topUpQuotes ?? 0), 0);
  const bought = d.totals.reduce((n, x) => n + (x.stats.topUps ?? 0), 0);
  // Nothing to say until a book has asked for a DeFi quote.
  if (!q?.available || (!asked && !q.usedMin && !q.limited)) return null;
  return (
    <span
      className={barItem}
      title="DeFi quotes the books' top-ups asked the gateway for in the last minute, against the quoter's own limit (DeFi quotes per minute, in Quoter settings). The gateway's DeFi quotes share one rate limit with every True Markets user. Then how many quotes were asked for in all, and how many were bought."
    >
      <span className={cx(barLabel, "max-md:basis-full")}>DeFi quotes</span>
      <Usage used={q.usedMin} limit={q.perMin} unit="min" />
      {q.pausedMs ? <span className="text-accent">· paused {Math.ceil(q.pausedMs / 1000)}s</span> : null}
      <span className="text-faint">
        · {asked} asked · {bought} bought
      </span>
      {q.limited ? <span className="text-sell">· {q.limited} rate limited</span> : null}
    </span>
  );
}

// Amber from 70% of a limit, red from 90%.
const load = (n: number, limit: number) => (!limit ? "" : n >= 0.9 * limit ? "text-sell" : n >= 0.7 * limit ? "text-accent" : "");

function Usage({ used, limit, unit }: { used: number; limit: number; unit: string }) {
  return (
    <>
      <span className={load(used, limit)}>
        {used.toLocaleString()}
        {limit ? `/${limit.toLocaleString()}` : ""}
      </span>
      <span className="text-faint">/{unit}</span>
      {limit > 0 && (
        <span className="relative h-1.5 w-12 self-center overflow-hidden rounded-full bg-raised">
          <span
            className={cx("absolute inset-y-0 left-0 rounded-full", used >= 0.9 * limit ? "bg-sell" : used >= 0.7 * limit ? "bg-accent" : "bg-buy")}
            style={{ width: `${Math.min(100, (100 * used) / limit)}%` }}
          />
        </span>
      )}
    </>
  );
}

// ---------- reference sources ----------

// The book's reference: each source's adjusted price and part in the blend, and anything that
// looks like a corporate action. Edit opens the same editor as adding a book, on this book's blend.
function ReferenceCard({ s }: { s: QuoterStatus }) {
  const [editing, setEditing] = useState(false);
  const save = useSetQuoterReference();
  const v = s.blend;
  const flagged = v?.sources.filter((x) => x.action && x.action.kind !== "drift") ?? [];
  return (
    <Card
      title="Reference sources"
      plain
      action={
        <Button size="xs" tone="ghost" onClick={() => setEditing(true)}>
          Edit…
        </Button>
      }
    >
      <div className="num space-y-0.5">
        {v?.sources.map((x) => (
          <div key={x.ref} title={x.note}>
            <div className="flex items-baseline gap-2">
              <span className={cx("truncate", x.state === "in" ? "" : x.state === "out" ? "text-danger" : "text-faint")}>{describeSource(x.ref)}</span>
              <span className="ml-auto">{x.adjusted ? cardPrice(x.adjusted) : "—"}</span>
              <span className="w-12 text-right text-faint">{x.state === "in" ? `${(x.share * 100).toFixed(0)}%` : x.state}</span>
            </div>
            {Number(x.multiplier) !== 1 && (
              <div className="text-[11px] text-faint" title={x.autoMultiplier ? "Multiplier auto-adjusting: it follows the other sources, slowly" : undefined}>
                × {Number(x.multiplier).toPrecision(4)}
                {x.autoMultiplier && " auto"}
              </div>
            )}
          </div>
        ))}
        {v && (s.token || Number(v.tokenMultiplier) !== 1) && (
          <div className="text-[11px] text-faint" title={s.token && describeToken(s.token)}>
            × token multiplier {Number(Number(v.tokenMultiplier).toFixed(6))}
            {s.token?.auto && " auto"}
          </div>
        )}
        {v?.problem && <div className="text-[11px] text-danger">{v.problem}</div>}
        {flagged.map((x) => (
          <div key={x.ref} className="text-[11px] text-accent">
            {describeSource(x.ref)}: {x.action!.kind === "split" ? "likely split" : "out of line"} (try multiplier {x.action!.multiplier})
          </div>
        ))}
        <ExchangeReference symbol={s.market.symbol} mid={v?.mid ?? s.reference?.mid ?? null} />
      </div>
      {editing && (
        <ReferenceEditor
          symbol={s.market.symbol}
          initial={s.market.blend}
          fallbackRef={s.market.reference}
          title={`${s.market.symbol}: reference price`}
          saveLabel="Save"
          saving={save.isPending}
          onClose={() => setEditing(false)}
          onSave={(blend) => save.mutate({ symbol: s.market.symbol, blend }, { onSuccess: () => setEditing(false) })}
        />
      )}
    </Card>
  );
}

// A price on the Reference sources card: cents from a dollar up, enough places below one that a
// small price still shows. The blend's own figures carry far more places than anyone reads.
const cardPrice = (v: string | number) => fmtPrice(v, Math.abs(Number(v)) >= 1 ? 2 : 6);

// The exchange's own reference price for the book and its price band around it, from /instruments.
// Orders outside the band are rejected ("Order outside book price bands"), so a reference of ours
// far from the exchange's means one side of the ladder can't be placed.
function ExchangeReference({ symbol, mid }: { symbol: string; mid: string | null }) {
  const { data } = useInstruments();
  const inst = data?.find((i) => i.symbol === symbol);
  const ref = Number(inst?.referencePrice);
  if (!inst || !(ref > 0)) return null;
  const band = Number(inst.priceBandsPercent); // a fraction: 0.05 is 5%
  const ours = Number(mid);
  const gap = ours > 0 ? ours / ref - 1 : null;
  // Within 3/5 of the band is fine, past it the outer levels get close, outside it orders are refused.
  const tone = gap === null || !(band > 0) ? "" : Math.abs(gap) > band ? "text-danger" : Math.abs(gap) > band * 0.6 ? "text-accent" : "text-faint";
  return (
    <div className="mt-1 border-t border-line/60 pt-1">
      <div
        className="flex items-baseline gap-2"
        title="The exchange's reference price for this book, from its instrument list (refreshed about once a minute). It rejects orders outside its price band around this price"
      >
        <span className="text-muted">Exchange reference</span>
        <span className="ml-auto">{cardPrice(ref)}</span>
        <span className={cx("w-12 text-right", tone)} title="Our reference against the exchange's">
          {gap === null ? "—" : `${gap >= 0 ? "+" : ""}${(gap * 100).toFixed(1)}%`}
        </span>
      </div>
      {band > 0 && (
        <div className="flex items-baseline gap-2 text-[11px] text-faint" title="Orders priced outside this range are rejected">
          <span>Band ±{(band * 100).toFixed(band * 100 < 1 ? 2 : 0)}%</span>
          <span className="ml-auto">
            {cardPrice(ref * (1 - band))} – {cardPrice(ref * (1 + band))}
          </span>
          <span className="w-12" />
        </div>
      )}
      {gap !== null && band > 0 && Math.abs(gap) > band && (
        <div className="text-[11px] text-danger">Our reference is outside the exchange's band, so orders priced near it are rejected</div>
      )}
    </div>
  );
}

// ---------- take proximity ----------

function TakingCard({ s }: { s: QuoterStatus }) {
  const v = s.taking;
  return (
    <Card title="Taking" plain>
      {!v ? (
        <div className="text-faint">waiting for a price</div>
      ) : (
        <div className="space-y-1.5">
          <TakeSideRow t={v.sell} base={s.market.baseSymbol} />
          <TakeSideRow t={v.buy} base={s.market.baseSymbol} />
        </div>
      )}
    </Card>
  );
}

// One side: where a take would cross, how much of the edge it needs is on offer now (the bar), and
// what's in the way.
function TakeSideRow({ t, base }: { t: QuoterTakeSide; base: string }) {
  const edge = t.edgeBps;
  const need = t.thresholdBps;
  const away = edge === null ? null : need - edge;
  const fill = edge === null ? 0 : need <= 0 ? (edge >= need ? 1 : 0) : Math.max(0, Math.min(1, edge / need));
  const ready = !t.blocker;
  const valueUsd = t.price ? Number(t.qty) * Number(t.price) : 0;
  return (
    <div className="num text-xs">
      <div className="flex items-baseline gap-2 whitespace-nowrap">
        <span className="text-muted">{t.side === "SELL" ? "Hit bid" : "Lift ask"}</span>
        <span className={cx("text-[10px]", t.enabled ? "text-faint" : "text-faint line-through")} title={t.enabled ? undefined : "off"}>
          {t.kind}
        </span>
        <span className="ml-auto" title={t.price ? `${t.qty} ${base} shown by others` : undefined}>
          {t.price ? (
            <>
              {fmtPrice(t.price)} <span className="text-faint">{fmtUsd(valueUsd)}</span>
            </>
          ) : (
            <span className="text-faint">empty</span>
          )}
        </span>
      </div>
      <div className="mt-1 flex items-center gap-2">
        <span
          className="h-1.5 flex-1 overflow-hidden rounded-full bg-raised"
          title={`edge ${edge?.toFixed(1) ?? "—"}${t.feeBps ? ` after the ${t.feeBps} bps taker fee` : ""} of ${need.toFixed(1)} bps needed`}
        >
          <span className={cx("block h-full rounded-full", ready ? "bg-buy" : fill >= 1 ? "bg-accent" : "bg-info")} style={{ width: `${fill * 100}%` }} />
        </span>
        <span className="whitespace-nowrap text-[11px]">
          {bps(edge)} <span className="text-faint">/ {need.toFixed(1)} bps</span>
        </span>
      </div>
      {/* One line: where it stands, then how the edge breaks down (its fee). */}
      <div className="mt-0.5 flex items-baseline gap-2 text-[11px] whitespace-nowrap">
        <span className={ready ? "text-buy" : "text-faint"}>
          {ready ? `would take ${fmtQty(t.size)} ${base}` : t.blocker === "no edge" && away !== null ? `${away.toFixed(1)} bps away` : t.blocker}
        </span>
        {!!t.feeBps && edge !== null && (
          <span className="ml-auto min-w-0 truncate text-[10px] text-faint" title={`${(edge + t.feeBps).toFixed(1)} bps past fair, less the ${t.feeBps} bps taker fee`}>
            {(edge + t.feeBps).toFixed(1)} past fair − {t.feeBps} fee
          </span>
        )}
      </div>
    </div>
  );
}

// ---------- top-up ----------

// Decimals for a computed DeFi price: the book's own tick, read off its best ask (or the reference),
// so 663.766955989 shows as 663.767 next to an ask of 671.983.
function priceDigits(s: QuoterStatus): number {
  const p = s.bestAsk ?? s.bestBid ?? s.reference?.mid;
  const dot = p?.indexOf(".") ?? -1;
  return p && dot >= 0 ? Math.min(6, Math.max(2, p.length - dot - 1)) : 2;
}

function cefiOfferText(o: QuoterCefiOffer, base: string, digits: number): string {
  if (o.blocker) return `On CeFi: ${o.blocker}`;
  return `CeFi has ${o.full ? "all of it" : `${fmtQty(o.qty, 6)} ${base} of it`} at ${fmtPrice(Number(o.price), digits)}, taker fee included`;
}

// Where the book stands against the top-up, laid out like a Taking side: how much of its full
// inventory is gone against the trigger (the bar), what's left, the price its asks are held to, what
// a quote now would ask for, the last DeFi quote and the ask that would pay for it, and one status line.
function TopUpCard({ s, v }: { s: QuoterStatus; v: QuoterTopUpView }) {
  const base = s.market.baseSymbol;
  const gone = v.gonePct;
  const fill = gone === null || v.triggerPct <= 0 ? 0 : Math.max(0, Math.min(1, gone / v.triggerPct));
  const ready = v.enabled && !v.blocker;
  const maxPremium = Number(s.params.topUpMaxPremiumBps ?? 0);
  const digits = priceDigits(s);
  const current = v.current?.kind?.startsWith("arb") ? undefined : v.current; // an arb's buy-back shows on the arb's card
  return (
    <Card
      title={<span title="Buys more of the base asset on DeFi when CeFi is low on it or out of it, then allocates it to CeFi. With Also top up on CeFi on, it buys from the CeFi asks instead when they are cheaper. The asks are priced to pay for it">Top-up</span>}
      plain
      action={
        <span className="flex items-center gap-2">
          {v.available && <CheckNow symbol={s.market.symbol} what="topup" enabled={v.enabled} />}
          <Counts done={s.stats.topUps} asked={s.stats.topUpQuotes} what="Top-ups" />
        </span>
      }
    >
      {!v.available ? (
        <div className="text-faint">needs an API key (or paper mode): top-ups go through the gateway</div>
      ) : (
        <div className="num text-xs">
          <div className="flex items-baseline gap-2 whitespace-nowrap">
            <span className="text-muted">Gone</span>
            <span
              className={cx("min-w-0 truncate text-[10px] text-faint", !v.enabled && "line-through")}
              title={v.enabled ? undefined : "off: turn on Top-up in the parameters"}
            >
              {v.listing ? `${v.listing.symbol} on ${v.listing.chain || "DeFi"}` : "DeFi"}
            </span>
            <span className="ml-auto">
              {gone === null ? "—" : `${gone.toFixed(0)}%`}{" "}
              <span className="text-faint">
                / {v.triggerPct}% → {v.targetPct}%
              </span>
            </span>
          </div>
          <span
            className="mt-1 mb-1.5 block h-1.5 overflow-hidden rounded-full bg-raised"
            title={`top-up starts once ${v.triggerPct}% of the quoting inventory is gone and buys until only ${v.targetPct}% is`}
          >
            <span className={cx("block h-full rounded-full", fill >= 1 ? (ready ? "bg-buy" : "bg-accent") : "bg-info")} style={{ width: `${fill * 100}%` }} />
          </span>
          <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-[3px] [&_dd]:truncate">
            <Row label="To quote with" title="How much of the base asset the account has on CeFi, over what it always keeps, against the quoting inventory">
              {fmtQty(v.inventory, 6)} <span className="text-faint">/ {Number(v.full) > 0 ? fmtQty(v.full, 6) : "not set"}</span>
            </Row>
            <Row label="Asks from" title="What it costs to replace what an ask sells, plus the maker fee and the refill profit. The first ask is held to at least this once inventory is down to the top-up target">
              {v.askFloor ? fmtPrice(Number(v.askFloor), digits) : <span className="text-faint">the usual spread</span>}
            </Row>
            <Row
              label="Would buy"
              title={`What a check now would ask for: enough to refill to the target, at the reference price${v.cefi ? `. ${cefiOfferText(v.cefi, base, digits)}` : ""}`}
            >
              {v.plan ? (
                <>
                  {fmtQty(v.plan.qty, 6)} <span className="text-faint">{fmtUsd(Number(v.plan.spend))}</span>
                </>
              ) : (
                <span className="text-faint">—</span>
              )}
            </Row>
            <Row
              label="Last quote"
              title={v.last ? `${ago(Date.parse(v.last.time))}, at ${new Date(v.last.time).toLocaleTimeString()}: ${v.last.decision}` : "No DeFi quote asked for yet"}
            >
              {v.last ? (
                <>
                  {v.last.source === "cefi" && v.last.cefi ? (
                    <>
                      <span className="text-faint">CeFi</span> {fmtPrice(Number(v.last.cefi.price), digits)}
                    </>
                  ) : Number(v.last.price) > 0 ? (
                    fmtPrice(Number(v.last.price), digits)
                  ) : (
                    <span className="text-faint">failed</span>
                  )}{" "}
                  {v.last.askBps != null && (
                    <span title="How far over the reference the ask that pays for it would sit, against the max ask premium">
                      ask {bps(v.last.askBps, 0)} <span className="text-faint">/ {maxPremium} bps</span>
                    </span>
                  )}
                </>
              ) : (
                <span className="text-faint">—</span>
              )}
            </Row>
          </dl>
          {current ? (
            <div className="mt-0.5">
              <TopUpLine t={current} base={base} digits={digits} compact />
            </div>
          ) : (
            <div className={cx("mt-0.5 truncate text-[11px]", ready ? "text-buy" : "text-faint")} title={v.last?.decision}>
              {ready ? "asking for a DeFi quote" : v.blocker}
            </div>
          )}
        </div>
      )}
    </Card>
  );
}

// The arb, both ways: how far the CeFi bid sits over the reference or the ask under it, whichever
// is nearer, against what it needs (the arb edge plus both fees); then, for that side, how long
// it has stood against the linger and what an arb now would trade; the last quote; and what holds
// it back.
function ArbCard({ s, v }: { s: QuoterStatus; v: QuoterArbView }) {
  const base = s.market.baseSymbol;
  const ready = v.enabled && !v.blocker;
  const minEdge = Number(s.params.arbMinEdgeBps ?? 0);
  const need = `${minEdge} bps edge + ${v.takerFeeBps} bps CeFi taker fee + ${v.defiFeeBps === null ? "the DeFi fee (not known until a quote shows it)" : `${v.defiFeeBps.toFixed(1)} bps DeFi fee`}`;
  const digits = priceDigits(s);
  const l = v.last;
  const near = v.near === "BUY" ? v.buy : v.sell;
  const word = v.near === "BUY" ? "ask" : "bid";
  return (
    <Card
      title={
        <span title="Trades the CeFi book against DeFi when they're far enough apart: sells into a CeFi bid over the DeFi price and buys it back on DeFi, or buys a CeFi ask under it and sells it on DeFi">
          DeFi arb
        </span>
      }
      plain
      action={
        <span className="flex items-center gap-2">
          {v.available && <CheckNow symbol={s.market.symbol} what="arb" enabled={v.enabled} />}
          <Counts done={s.stats.arbs} asked={s.stats.arbQuotes} what="Arbs" />
        </span>
      }
    >
      {!v.available ? (
        <div className="text-faint">needs an API key (or paper mode): the DeFi leg goes through the gateway</div>
      ) : (
        <div className="num text-xs">
          <ArbGap v={v} ready={ready} need={need} digits={digits} />
          <dl className="mt-1 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-[3px] [&_dd]:truncate">
            <Row label={`${word === "bid" ? "Bid" : "Ask"} stood`} title={`How long the CeFi ${word} has stayed at one price past the threshold. A DeFi quote waits for the linger: one that sits there is usually someone's stuck order`}>
              {near.stoodSecs === null ? <span className="text-faint">—</span> : `${Math.floor(near.stoodSecs)}s`} <span className="text-faint">/ {v.lingerSecs}s</span>
            </Row>
            <Row
              label={v.near === "BUY" ? "Would buy" : "Would sell"}
              title={
                v.near === "BUY"
                  ? "What an arb now would buy at the CeFi ask and sell on DeFi: the least of the ask's size, the max arb size, the USDC free on CeFi and the base the DeFi sale draws on. Then what it costs"
                  : "What an arb now would sell into the CeFi bid and buy back on DeFi: the least of the bid's size, the max arb size, the base free on CeFi and the USDC free to buy back with. Then the DeFi quote it asks for"
              }
            >
              {Number(near.qty) > 0 ? (
                <>
                  {fmtQty(near.qty, 6)} {base} <span className="text-faint">{fmtUsd(Number(near.usd))}</span>
                </>
              ) : (
                <span className="text-faint">—</span>
              )}
            </Row>
            <Row
              label="Last quote"
              title={
                l
                  ? `${ago(Date.parse(l.time))}, at ${new Date(l.time).toLocaleTimeString()}: a DeFi ${l.side === "BUY" ? "sale" : "buy"}, its price all in against the CeFi ${l.side === "BUY" ? "ask" : "bid"} ${fmtPrice(Number(l.cefiPrice), digits)}, and the edge after both fees. ${l.decision}`
                  : "No DeFi quote asked for yet"
              }
            >
              {l ? (
                <>
                  <span className="text-faint">{l.side === "BUY" ? "sell" : "buy"}</span>{" "}
                  {Number(l.defiPrice) > 0 ? fmtPrice(Number(l.defiPrice), digits) : <span className="text-faint">failed</span>}{" "}
                  {l.edgeBps !== null && (
                    <>
                      {bps(l.edgeBps, 0)} <span className="text-faint">/ {minEdge} bps</span>
                    </>
                  )}
                </>
              ) : (
                <span className="text-faint">—</span>
              )}
            </Row>
          </dl>
          {v.current ? (
            <div className="mt-0.5">
              <TopUpLine t={v.current} base={base} digits={digits} compact />
            </div>
          ) : (
            <div className={cx("mt-0.5 truncate text-[11px]", v.stage ? "text-accent" : ready ? "text-buy" : "text-faint")} title={l?.decision}>
              {v.stage ?? (ready ? "asking for a DeFi quote" : v.blocker)}
            </div>
          )}
        </div>
      )}
    </Card>
  );
}

// The arb's nearer side: the CeFi bid over the reference or the ask under it, against the
// threshold. One side going past the reference means the other is inside the spread, so only the
// nearer one shows; the bar runs both ways from zero in the middle, the ask to the left and the bid
// to the right, each end that side's threshold. Hover for both.
function ArbGap({ v, ready, need, digits }: { v: QuoterArbView; ready: boolean; need: string; digits: number }) {
  const sell = v.near !== "BUY";
  const side = sell ? v.sell : v.buy;
  const gap = side.gapBps;
  const fill = gap === null || v.thresholdBps <= 0 ? 0 : Math.max(0, Math.min(1, gap / v.thresholdBps));
  const bar = cx("block h-full rounded-full", fill >= 1 ? (ready ? "bg-buy" : "bg-accent") : "bg-info");
  const line = (w: string, x: QuoterArbView["sell"]) => `${w} ${x.gapBps === null ? "—" : `${x.gapBps.toFixed(1)} bps`}: ${x.blocker}`;
  return (
    <div title={`The free pre-check, needing ${v.thresholdBps.toFixed(0)} bps: ${need}.\n${line("Bid over ref", v.sell)}\n${line("Ask under ref", v.buy)}`}>
      <div className="flex items-baseline gap-2 whitespace-nowrap">
        <span className="text-muted">{sell ? "Bid over ref" : "Ask under ref"}</span>
        <span className={cx("min-w-0 truncate text-[10px] text-faint", !v.enabled && "line-through")} title={v.enabled ? undefined : "off: turn on DeFi arb in the parameters"}>
          {side.price ? `${sell ? "bid" : "ask"} ${fmtPrice(Number(side.price), digits)}` : sell ? "no bid" : "no ask"}
        </span>
        <span className="ml-auto">
          {bps(gap)} <span className="text-faint">/ {v.thresholdBps.toFixed(0)} bps</span>
        </span>
      </div>
      <span className="mt-0.5 mb-1 grid h-1 grid-cols-2 gap-px overflow-hidden rounded-full bg-raised">
        <span className="flex justify-end">{!sell && <span className={bar} style={{ width: `${fill * 100}%` }} />}</span>
        <span className="flex">{sell && <span className={bar} style={{ width: `${fill * 100}%` }} />}</span>
      </span>
    </div>
  );
}

// A DeFi card's count in its header: bought out of quoted.
// Check now: a DeFi quote on the book's next step, without the free pre-check, the linger or the
// check interval. The quote's edge still decides whether it trades; the card's Last quote shows it.
// If it can't ask now (off, something in progress, nothing to size), the toast says why.
function CheckNow({ symbol, what, enabled }: { symbol: string; what: "arb" | "topup"; enabled: boolean }) {
  const check = useCheckDefiNow();
  return (
    <Button
      size="xs"
      tone="ghost"
      disabled={check.isPending || !enabled}
      onClick={() => check.mutate({ symbol, what })}
      title={
        enabled
          ? what === "arb"
            ? "Ask for a DeFi arb quote now, without waiting for the pre-check, the linger or the check interval. It still trades only if the quote clears the edge after fees"
            : "Price a top-up now, without waiting for the check interval. It still buys only past the trigger, and within the max ask premium"
          : `${what === "arb" ? "DeFi arb" : "Top-up"} is off: turn it on in the parameters first`
      }
    >
      Check now
    </Button>
  );
}

function Counts({ done, asked, what }: { done?: number; asked?: number; what: string }) {
  return (
    <span className="num text-[10px] normal-case tracking-normal text-faint" title={`${what}: ${done ?? 0} bought out of ${asked ?? 0} DeFi quotes asked for`}>
      {done ?? 0}/{asked ?? 0}
    </span>
  );
}

// One top-up in two short lines that fit the card: what it bought and when, then its edge, fee and
// transaction (or, for a failed one, why). The full sentence is in the tooltip. compact: the first
// line only, for the top-up card's status line.
function TopUpLine({ t, base, digits, compact }: { t: QuoterTopUp; base: string; digits: number; compact?: boolean }) {
  const tone = t.stage === "done" ? "text-buy" : t.stage === "failed" ? "text-sell" : "text-accent";
  const fee = t.fee !== undefined && Number(t.fee) > 0 ? Number(t.fee) : null;
  return (
    <div className="num min-w-0 text-xs" title={t.result}>
      <div className="flex items-baseline gap-2 whitespace-nowrap">
        <span className={tone}>{t.stage}</span>
        {t.kind && <span className="rounded bg-info-soft px-1 text-[10px] text-info">{t.kind === "cefi top-up" ? "CeFi" : "arb"}</span>}
        <span className="min-w-0 truncate">
          {fmtQty(t.qty, 6)} {base} <span className="text-faint">@</span> {fmtPrice(Number(t.price), digits)}
        </span>
        <span className="ml-auto text-faint">{ago(Date.parse(t.doneAt ?? t.startedAt))}</span>
      </div>
      {!compact && (
        <div className="flex items-baseline gap-2 truncate text-[11px] text-faint">
          {t.stage === "failed" && t.result ? (
            <span className="truncate text-sell">{t.result}</span>
          ) : (
            <>
              {t.kind === "arb defi buy" ? (
                <span title="Under the CeFi bid the arb sold at, after the CeFi taker fee and the DeFi fee">{t.edgeBps.toFixed(0)} bps under the bid sold</span>
              ) : t.kind === "arb defi sell" ? (
                <span title="Over the CeFi ask the arb bought at, after the CeFi taker fee and the DeFi fee">{t.edgeBps.toFixed(0)} bps over the ask bought</span>
              ) : t.kind === "cefi top-up" ? (
                <span title="Under the DeFi price, both fees included">{t.defiPrice ? `${t.edgeBps.toFixed(0)} bps under DeFi` : "DeFi couldn't sell"}</span>
              ) : (
                <span title="Under the CeFi best ask, the fee included">{t.edgeBps.toFixed(0)} bps under ask</span>
              )}
              {fee !== null && <span title="The fee, in the quote currency: on the trade and in the book's fees">· fee {fmtUsd(fee)}</span>}
            </>
          )}
          {t.explorerUrl && (
            <a href={t.explorerUrl} target="_blank" rel="noreferrer" className="ml-auto shrink-0 text-info hover:underline">
              transaction
            </a>
          )}
        </div>
      )}
    </div>
  );
}

// ---------- trades ----------

// One fill, with what the table sorts and filters on worked out.
interface TradeRow {
  id: string;
  timeMs: number;
  symbol: string;
  side: string;
  kind: string;
  level: number;
  qty: number;
  price: number;
  notional: number;
  fair: number | null; // null: no reference price at the fill (just after a start, or filled while down)
  // Set for a DeFi top-up: fair is the CeFi best ask it was bought under, and it has no mark-outs.
  benchmark?: string;
  // Edge and mark-outs in the unit the switch shows: bps, or dollars of this trade's notional.
  edge: number | null;
  // The fee in the same unit, as a cost (positive); null while it isn't known yet. pending: the
  // quoter is still waiting to read it.
  fee: number | null;
  // The fee in dollars whatever the unit switch shows, as a cost (positive): what was paid.
  feeUsd: number | null;
  feePending: boolean;
  liquidity: string | undefined;
  // Edge at fill less the fee; null without both.
  net: number | null;
  markouts: (number | null)[];
  kept: number | null;
  // Kept after the fee: the last mark-out less the fee, over edge at fill; null until the fee is in.
  netKept: number | null;
}

// A fee as it counts toward PnL: negative is paid, positive a rebate.
const feeAsPnl = (v: number | null | undefined) => (v === null || v === undefined ? null : -v);

// Edge at fill less fees, in dollars or bps; null until both are in. The quoter works it out over
// the trades that have both; an older one sends only the separate totals.
function netEdge(b: QuoterTradeSummary, usd: boolean): number | null {
  if (b.netEdgeBps !== undefined) return usd ? (b.netEdgePnl ?? null) : b.netEdgeBps;
  if (usd) return b.edgePnl === null || b.fees === undefined ? null : b.edgePnl - b.fees;
  return b.edgeBps === null || b.feeBps === undefined || b.feeBps === null ? null : b.edgeBps - b.feeBps;
}

const tradeHelper = createColumnHelper<TradeRow>();
const summaryHelper = createColumnHelper<QuoterTradeSummary>();
// Sorts nulls (not marked yet) below every number.
const nullsLast = (id: string) => (a: { getValue: <V>(id: string) => V }, b: { getValue: <V>(id: string) => V }) =>
  (a.getValue<number | null>(id) ?? -Infinity) - (b.getValue<number | null>(id) ?? -Infinity);

function TradesView({ onOpen }: { onOpen: (symbol: string) => void }) {
  const { data: session } = useSession();
  const q = useQuoterTrades(!!session?.quoter);
  const rq = useQuoterRejects(!!session?.quoter);
  const [tab, setTab] = useStoredChoice<"trades" | "rejects">("cefi-console:quoter-trades-tab", "trades", ["trades", "rejects"]);
  const r = q.data;
  const rejects = rq.data?.rejects ?? [];
  if (!r) return <Empty>{q.error ? q.error.message : "Loading trades…"}</Empty>;
  return (
    <Split id="quoter-trades" orientation="vertical">
      <Pane id="quoter-trades-summary" defaultSize="32" minSize={120}>
        <div className={pane}>
          <SummaryTable byBook={r.byBook} total={r.total} hz={r.horizonsSecs} onOpen={onOpen} />
        </div>
      </Pane>
      <Divider vertical />
      <Pane id="quoter-trades-list" defaultSize="68" minSize={160}>
        <div className={pane}>
          <Panel
            title={
              <span role="tablist" className="-ml-1.5 flex items-center gap-0.5">
                {(
                  [
                    ["trades", `Trades · all books (${r.total.trades})`],
                    ["rejects", `Rejects (${rejects.length})`],
                  ] as const
                ).map(([key, label]) => (
                  <button
                    key={key}
                    type="button"
                    role="tab"
                    aria-selected={tab === key}
                    onClick={() => setTab(key)}
                    className={cx(
                      "rounded px-1.5 py-0.5 uppercase tracking-wider",
                      tab === key ? "bg-raised text-ink" : "text-faint hover:text-ink",
                      key === "rejects" && rejects.length > 0 && tab !== key && "text-sell",
                    )}
                  >
                    {label}
                  </button>
                ))}
              </span>
            }
            className="h-full"
          >
            {tab === "trades" ? (
              <TradesTable id="quoter-trades" trades={r.trades} hz={r.horizonsSecs} onOpen={onOpen} />
            ) : (
              <RejectsTable rejects={rejects} onOpen={onOpen} error={rq.error?.message} />
            )}
          </Panel>
        </div>
      </Pane>
    </Split>
  );
}

function SummaryTable({
  byBook,
  total,
  hz,
  onOpen,
}: {
  byBook: QuoterTradeSummary[];
  total: QuoterTradeSummary;
  hz: number[];
  onOpen: (symbol: string) => void;
}) {
  const [filters, setFilters] = useState<ColumnFiltersState>([]);
  const units = useUnits();
  const usd = units === "usd";
  const lastH = hz[hz.length - 1];
  const columns = useMemo(
    () => [
      summaryHelper.accessor("symbol", {
        id: "symbol",
        header: "Book",
        size: 120,
        meta: { label: "Book", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => (
          <SymbolLink className="font-medium" onOpen={() => onOpen(c.getValue())} title={`Open ${c.getValue()}`}>
            {c.getValue()}
          </SymbolLink>
        ),
      }),
      summaryHelper.accessor("trades", {
        id: "trades",
        header: "Trades",
        size: 80,
        meta: { label: "Trades", align: "right", filter: { kind: "range" } } satisfies ColMeta,
        cell: (c) => (
          <span
            title={Object.entries(c.row.original.byKind)
              .map(([k, n]) => `${n} ${k}`)
              .join(", ")}
          >
            {c.getValue()}
          </span>
        ),
      }),
      summaryHelper.accessor((b) => Number(b.notional), {
        id: "notional",
        header: "Notional",
        size: 100,
        meta: { label: "Notional", align: "right", filter: { kind: "range", unit: "$" } } satisfies ColMeta,
        cell: (c) => fmtUsd(c.getValue()),
      }),
      summaryHelper.accessor((b) => (usd ? b.edgePnl : b.edgeBps), {
        id: "edge",
        header: `Edge at fill ${usd ? "$" : "bps"}`,
        size: 110,
        sortingFn: nullsLast("edge"),
        meta: {
          label: "Edge at fill",
          align: "right",
          title: usd ? "In dollars in our favor, summed" : "Notional-weighted, in bps in our favor",
          filter: { kind: "range", unit: usd ? "$" : undefined },
        } satisfies ColMeta,
        cell: (c) => money(c.getValue(), units),
      }),
      // As it counts toward PnL, like the cells: negative is paid, so a filter reads what's shown.
      summaryHelper.accessor((b) => feeAsPnl(usd ? b.fees : b.feeBps), {
        id: "fees",
        header: `Fees ${usd ? "$" : "bps"}`,
        size: 90,
        sortingFn: nullsLast("fees"),
        meta: {
          label: "Fees",
          align: "right",
          title: usd ? "What the exchange charged, summed" : "What the exchange charged, notional-weighted, in bps",
          filter: { kind: "range", unit: usd ? "$" : undefined },
        } satisfies ColMeta,
        cell: (c) => {
          const v = c.getValue();
          const waiting = c.row.original.feesPending ?? 0;
          return (
            <span title={waiting ? `${waiting} trade${waiting === 1 ? "" : "s"} still waiting for the fee` : undefined}>
              {v === null ? <span className="text-faint">—</span> : money(v, units)}
              {waiting > 0 && <span className="text-faint">…</span>}
            </span>
          );
        },
      }),
      summaryHelper.accessor((b) => netEdge(b, usd), {
        id: "netEdge",
        header: `Net edge ${usd ? "$" : "bps"}`,
        size: 100,
        sortingFn: nullsLast("netEdge"),
        meta: { label: "Net edge", align: "right", title: "Edge at fill less fees", filter: { kind: "range", unit: usd ? "$" : undefined } } satisfies ColMeta,
        cell: (c) => money(c.getValue(), units),
      }),
      ...hz.map((h, i) =>
        summaryHelper.accessor((b) => (usd ? b.markedPnl[i] : b.markouts[i]) ?? null, {
          id: `m${h}`,
          header: `+${h}s ${usd ? "$" : "bps"}`,
          size: 90,
          sortingFn: nullsLast(`m${h}`),
          meta: {
            label: `Mark-out +${h}s`,
            align: "right",
            title: usd ? `Mark-out ${h}s after each fill, in dollars, summed` : `Mark-out ${h}s after each fill, notional-weighted, bps`,
            filter: { kind: "range", unit: usd ? "$" : undefined },
          } satisfies ColMeta,
          cell: (c) => <span title={`${c.row.original.marked[i]} of ${c.row.original.trades} trades marked`}>{money(c.getValue(), units)}</span>,
        }),
      ),
      ...hz.map((h, i) =>
        summaryHelper.accessor((b) => b.retention[i] ?? null, {
          id: `k${h}`,
          header: `Kept +${h}s`,
          size: 96,
          sortingFn: nullsLast(`k${h}`),
          meta: {
            label: `Kept +${h}s`,
            align: "right",
            title: `Mark-out at +${h}s over edge at fill: 100% kept it all`,
            filter: { kind: "range", scale: 100, unit: "%" },
          } satisfies ColMeta,
          cell: (c) => pct(c.getValue()),
        }),
      ),
      ...hz.map((h, i) =>
        summaryHelper.accessor((b) => b.netRetention?.[i] ?? null, {
          id: `nk${h}`,
          header: `Net kept +${h}s`,
          size: 112,
          sortingFn: nullsLast(`nk${h}`),
          meta: {
            label: `Net kept +${h}s`,
            align: "right",
            title: `Mark-out at +${h}s less fees, over edge at fill, over the trades whose fee is in`,
            filter: { kind: "range", scale: 100, unit: "%" },
          } satisfies ColMeta,
          cell: (c) => pct(c.getValue()),
        }),
      ),
      summaryHelper.accessor((b) => b.markedPnl[b.markedPnl.length - 1] ?? null, {
        id: "pnl",
        header: `PnL +${lastH}s`,
        size: 100,
        sortingFn: nullsLast("pnl"),
        meta: {
          label: `PnL +${lastH}s`,
          align: "right",
          title: `Mark-out at +${lastH}s in dollars, summed`,
          filter: { kind: "range", unit: "$" },
        } satisfies ColMeta,
        cell: (c) => {
          const v = c.getValue();
          return v === null ? <span className="text-faint">—</span> : signedUsd(v);
        },
      }),
      summaryHelper.accessor((b) => b.topUpSavings ?? null, {
        id: "topUpSaved",
        header: "Top-up saved",
        size: 108,
        sortingFn: nullsLast("topUpSaved"),
        meta: {
          label: "Top-up saved",
          align: "right",
          title: "What top-ups saved over the other place to buy, after their fee, in dollars: DeFi ones over the CeFi best ask, CeFi ones over DeFi. Top-ups are left out of every edge and mark-out figure here",
          filter: { kind: "range", unit: "$" },
        } satisfies ColMeta,
        cell: (c) => {
          const v = c.getValue();
          return v === null ? <span className="text-faint">—</span> : signedUsd(v);
        },
      }),
    ],
    [hz, lastH, onOpen, units, usd],
  );
  const facets = useMemo(() => ({ symbol: byBook.map((b) => ({ value: b.symbol, count: b.trades })) }), [byBook]);
  // New row objects when the unit changes: the table caches each row's values.
  const data = useMemo(() => byBook.map((b) => ({ ...b })), [byBook, units]); // eslint-disable-line react-hooks/exhaustive-deps
  const totalPnl = total.markedPnl[total.markedPnl.length - 1];
  const totalKept = total.retention[total.retention.length - 1];
  const totalNetKept = total.netRetention?.[total.netRetention.length - 1];
  return (
    <Panel title="Edge retention by book" className="h-full">
      <div className="flex h-full flex-col">
        <div className="min-h-0 flex-1">
          <DataTable<QuoterTradeSummary>
            id="quoter-trade-summary"
            data={data}
            columns={columns as ColumnDef<QuoterTradeSummary, unknown>[]}
            getRowId={(b) => b.symbol}
            defaultSorting={[{ id: "notional", desc: true }]}
            filters={filters}
            onFiltersChange={setFilters}
            facets={facets}
            toolbar={
              <span className="num flex flex-wrap gap-x-3 text-[11px] text-muted">
                <span className="font-semibold text-ink">All books</span>
                <span>
                  <span className="text-ink">{total.trades}</span> trades
                </span>
                <span>
                  <span className="text-ink">{fmtUsd(Number(total.notional))}</span> notional
                </span>
                <span>
                  edge {money(usd ? total.edgePnl : total.edgeBps, units)}
                  {usd ? "" : " bps"}
                </span>
                <span>
                  kept +{lastH}s {pct(totalKept)}
                </span>
                <span>
                  net kept +{lastH}s {pct(totalNetKept ?? null)}
                </span>
                <span>
                  PnL +{lastH}s {totalPnl === null || totalPnl === undefined ? <span className="text-faint">—</span> : signedUsd(totalPnl)}
                </span>
              </span>
            }
            empty="No fills yet this run"
          />
        </div>
        <Help>
          <p className="shrink-0 border-t border-line px-3 py-2 text-[11px] leading-relaxed text-faint">
            Edge at fill is how far each fill was from fair value (the reference mid) in your favor. The mark-outs measure the same thing {hz.join(" and ")}{" "}
            seconds later. A maker gets filled exactly when the market moves through its quote, so the mid often keeps going: a fill that looked good can mark
            out at a loss. Kept is the mark-out over the edge at fill. 100% means the edge held, below 0 means the market took it all and more. Net kept takes
            each fill's fee off the mark-out first (a rebate adds to it), so it's what you kept after fees. That loss is adverse selection, and it's what your
            spread has to pay for.
          </p>
        </Help>
      </div>
    </Panel>
  );
}

// onOpen, where given, makes each trade's book open that book.
function TradesTable({ id, trades, hz, onOpen }: { id: string; trades: QuoterTrade[]; hz: number[]; onOpen?: (symbol: string) => void }) {
  const [filters, setFilters] = useState<ColumnFiltersState>([]);
  const units = useUnits();
  const usd = units === "usd";
  // Rebuilt when the unit changes: the table caches each row's values, so the rows themselves
  // carry the unit shown.
  const rows = useMemo<TradeRow[]>(
    () =>
      trades.map((t) => {
        const last = t.markouts[t.markouts.length - 1];
        // Added by hand, recovered after a restart, or with no reference: no fair value to measure against.
        const priced = !t.recovered && !t.unpriced && !t.manual;
        const vsAsk = !!t.benchmark;
        const notional = Number(t.notional);
        const shown = (v: number | null | undefined) => (v === null || v === undefined ? null : usd ? (v / 10_000) * notional : v);
        const fee = t.fee === null || t.fee === undefined ? null : usd ? Number(t.fee) : (t.feeBps ?? null);
        const edge = priced ? shown(t.edgeBps) : null;
        return {
          id: String(t.id),
          timeMs: Date.parse(t.time),
          symbol: t.symbol,
          side: t.side,
          kind: kindName(t.kind),
          level: t.level,
          qty: Number(t.qty),
          price: Number(t.price),
          notional,
          fair: priced ? Number(t.refMid) : null,
          benchmark: t.benchmark,
          edge,
          fee,
          feeUsd: t.fee === null || t.fee === undefined ? null : Number(t.fee),
          // The quoter reads fees for an hour after each fill; an older quoter never does.
          feePending: fee === null && !!t.orderId && Date.now() - Date.parse(t.time) < 3_600_000,
          liquidity: t.liquidity,
          net: edge !== null && fee !== null ? edge - fee : null,
          markouts: vsAsk ? t.markouts.map(() => null) : t.markouts.map(shown),
          // Not over an edge under 1 bps: -8 over +0.2 reads as -4000%, which says nothing.
          kept: priced && !vsAsk && last !== null && last !== undefined && t.edgeBps >= 1 ? last / t.edgeBps : null,
          netKept:
            priced && !vsAsk && last !== null && last !== undefined && t.edgeBps >= 1 && t.feeBps !== null && t.feeBps !== undefined
              ? (last - t.feeBps) / t.edgeBps
              : null,
        };
      }),
    [trades, usd],
  );
  const columns = useMemo(
    () => [
      tradeHelper.accessor("timeMs", {
        id: "time",
        header: "Time",
        size: 96,
        meta: { label: "Time", filter: { kind: "since" } } satisfies ColMeta,
        cell: (c) => <span className="text-faint">{new Date(c.getValue()).toLocaleTimeString()}</span>,
      }),
      tradeHelper.accessor("symbol", {
        id: "symbol",
        header: "Book",
        size: 116,
        meta: { label: "Book", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) =>
          onOpen ? (
            <SymbolLink className="font-medium" onOpen={() => onOpen(c.getValue())} title={`Open ${c.getValue()}`}>
              {c.getValue()}
            </SymbolLink>
          ) : (
            <span className="font-medium">{c.getValue()}</span>
          ),
      }),
      tradeHelper.accessor("side", {
        id: "side",
        header: "Side",
        size: 64,
        meta: { label: "Side", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => <span className={c.getValue() === "BUY" ? "text-buy" : "text-sell"}>{c.getValue()}</span>,
      }),
      tradeHelper.accessor("kind", {
        id: "kind",
        header: "Kind",
        size: 96,
        // maker takes every level; maker L0, L1... one each.
        filterFn: (row, _id, v: string[] | undefined) => matchesKind(row.original, v),
        meta: { label: "Kind", title: "maker (with its ladder level), profit take, takeout, or a top-up with where it bought", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => {
          const t = c.row.original;
          return <span className={t.kind === "maker" ? "text-muted" : "text-accent"}>{t.kind === "maker" ? `maker L${t.level}` : t.kind}</span>;
        },
      }),
      tradeHelper.accessor("qty", {
        id: "qty",
        header: "Qty",
        size: 96,
        meta: { label: "Qty", align: "right", filter: { kind: "range" } } satisfies ColMeta,
        cell: (c) => fmtQty(c.getValue()),
      }),
      tradeHelper.accessor("price", {
        id: "price",
        header: "Price",
        size: 96,
        meta: { label: "Price", align: "right", filter: { kind: "range" } } satisfies ColMeta,
        cell: (c) => fmtPrice(c.getValue()),
      }),
      tradeHelper.accessor("notional", {
        id: "notional",
        header: "Notional",
        size: 96,
        meta: { label: "Notional", align: "right", filter: { kind: "range", unit: "$" } } satisfies ColMeta,
        cell: (c) => fmtUsd(c.getValue()),
      }),
      tradeHelper.accessor("fair", {
        id: "fair",
        header: "Fair",
        size: 96,
        sortingFn: nullsLast("fair"),
        meta: {
          label: "Fair",
          align: "right",
          title: "The reference mid at the fill; for a top-up, the price at the other place to buy: the CeFi best ask for a DeFi one, DeFi's for a CeFi one",
          filter: { kind: "range" },
        } satisfies ColMeta,
        cell: (c) => {
          const v = c.getValue();
          if (v !== null && c.row.original.benchmark)
            return (
              <span
                className="text-faint"
                title={
                  c.row.original.benchmark === "defi"
                    ? "The DeFi price, fee included, this top-up on CeFi beat: its edge is what it saved over buying there"
                    : "The CeFi best ask this top-up on DeFi was bought under: its edge is what it saved over buying there"
                }
              >
                <span className="mr-1 text-[10px] tracking-wider uppercase">{c.row.original.benchmark === "defi" ? "defi" : "ask"}</span>
                {fmtPrice(v)}
              </span>
            );
          return <span className="text-faint">{v === null ? "—" : fmtPrice(v)}</span>;
        },
      }),
      tradeHelper.accessor("edge", {
        id: "edge",
        header: `Edge ${usd ? "$" : "bps"}`,
        size: 84,
        sortingFn: nullsLast("edge"),
        meta: {
          label: "Edge",
          align: "right",
          title: `${usd ? "Dollars" : "bps"} from fair value in our favor, at the fill. — when there was no reference price then, and the trade is left out of the averages. A top-up's is under the other place to buy instead, and it's left out too`,
          filter: { kind: "range", unit: usd ? "$" : undefined },
        } satisfies ColMeta,
        cell: (c) =>
          c.row.original.benchmark ? (
            <span title="Under the price in Fair, before its own fee: what this top-up saved over buying there. Left out of the edge averages">
              {money(c.getValue(), units)}
            </span>
          ) : (
            money(c.getValue(), units)
          ),
      }),
      tradeHelper.accessor((t) => feeAsPnl(t.fee), {
        id: "fee",
        header: `Fee ${usd ? "$" : "bps"}`,
        size: 80,
        sortingFn: nullsLast("fee"),
        meta: {
          label: "Fee",
          align: "right",
          title:
            "What the exchange charged (negative) or paid as a rebate (positive), and whether the fill was maker, taker or setter. It turns up a few seconds after the fill, once the quoter reads the account's fills",
          filter: { kind: "range", unit: usd ? "$" : undefined },
        } satisfies ColMeta,
        cell: (c) => {
          const t = c.row.original;
          if (t.fee === null)
            return t.feePending ? (
              <span className="text-faint" title="Waiting for the exchange's fee">
                …
              </span>
            ) : (
              <span className="text-faint">—</span>
            );
          return <span title={t.liquidity?.toLowerCase()}>{money(-t.fee, units)}</span>;
        },
      }),
      // What the fee came to in dollars, whichever unit the switch shows the rest in.
      tradeHelper.accessor((t) => feeAsPnl(t.feeUsd), {
        id: "feeUsd",
        header: "Fee paid",
        size: 84,
        sortingFn: nullsLast("feeUsd"),
        meta: {
          label: "Fee paid",
          align: "right",
          title: "The fee in dollars: what this fill actually cost (or a rebate paid you)",
          filter: { kind: "range", unit: "$" },
        } satisfies ColMeta,
        cell: (c) => {
          const t = c.row.original;
          if (t.feeUsd === null)
            return t.feePending ? (
              <span className="text-faint" title="Read from the account's fills a few seconds after the fill">
                …
              </span>
            ) : (
              <span className="text-faint">—</span>
            );
          return feeUsd(t.feeUsd);
        },
      }),
      tradeHelper.accessor("net", {
        id: "net",
        header: `Net ${usd ? "$" : "bps"}`,
        size: 80,
        sortingFn: nullsLast("net"),
        meta: { label: "Net", align: "right", title: "Edge at fill less the fee", filter: { kind: "range", unit: usd ? "$" : undefined } } satisfies ColMeta,
        cell: (c) => money(c.getValue(), units),
      }),
      ...hz.map((h, i) =>
        tradeHelper.accessor((t) => t.markouts[i] ?? null, {
          id: `m${h}`,
          header: `+${h}s ${usd ? "$" : "bps"}`,
          size: 84,
          sortingFn: nullsLast(`m${h}`),
          meta: {
            label: `Mark-out +${h}s`,
            align: "right",
            title: `${usd ? "Dollars" : "bps"} in our favor ${h}s after the fill`,
            filter: { kind: "range", unit: usd ? "$" : undefined },
          } satisfies ColMeta,
          cell: (c) => {
            const v = c.getValue();
            if (c.row.original.benchmark)
              return (
                <span className="text-faint" title="A top-up refills inventory rather than taking a view, so it isn't marked out">
                  —
                </span>
              );
            return v === null ? (
              <span className="text-faint" title={`due ${h}s after the fill`}>
                …
              </span>
            ) : (
              money(v, units)
            );
          },
        }),
      ),
      tradeHelper.accessor("kept", {
        id: "kept",
        header: "Kept",
        size: 72,
        sortingFn: nullsLast("kept"),
        meta: {
          label: "Kept",
          align: "right",
          title: "The last mark-out over the edge at fill",
          filter: { kind: "range", scale: 100, unit: "%" },
        } satisfies ColMeta,
        cell: (c) => pct(c.getValue()),
      }),
      tradeHelper.accessor("netKept", {
        id: "netKept",
        header: "Net kept",
        size: 84,
        sortingFn: nullsLast("netKept"),
        meta: {
          label: "Net kept",
          align: "right",
          title: "The last mark-out less the fee, over the edge at fill: what you kept after fees",
          filter: { kind: "range", scale: 100, unit: "%" },
        } satisfies ColMeta,
        cell: (c) => pct(c.getValue()),
      }),
    ],
    [hz, onOpen, units, usd],
  );
  const facets = useMemo(() => {
    const count = (f: (r: TradeRow) => string) => {
      const m = new Map<string, number>();
      for (const r of rows) m.set(f(r), (m.get(f(r)) ?? 0) + 1);
      return [...m].map(([value, count]) => ({ value, count }));
    };
    return { symbol: count((r) => r.symbol), side: count((r) => r.side), kind: kindFacets(rows) };
  }, [rows]);
  return (
    <DataTable<TradeRow>
      id={id}
      data={rows}
      columns={columns as ColumnDef<TradeRow, unknown>[]}
      getRowId={(r) => r.id}
      defaultSorting={[{ id: "time", desc: true }]}
      filters={filters}
      onFiltersChange={setFilters}
      facets={facets}
      empty="No fills yet this run"
    />
  );
}

interface RejectRow {
  id: string;
  timeMs: number;
  book: string;
  request: string;
  side: string;
  level: string;
  price: number | null;
  qty: number | null;
  reason: string;
  via: string;
}

const rejectHelper = createColumnHelper<RejectRow>();

// Every book's latest rejects and failed requests (the quoter keeps the last 500 per book), so a
// run of them can be traced to a book, a side, a level and the exchange's reason.
function RejectsTable({ rejects, onOpen, error }: { rejects: QuoterReject[]; onOpen: (symbol: string) => void; error?: string }) {
  const [filters, setFilters] = useState<ColumnFiltersState>([]);
  const rows = useMemo<RejectRow[]>(
    () =>
      rejects.map((x, i) => ({
        id: `${x.time}:${x.book}:${i}`,
        timeMs: Date.parse(x.time),
        book: x.book,
        request: x.request ?? "",
        side: x.side ?? "",
        level: x.level ?? "",
        price: x.price ? Number(x.price) : null,
        qty: x.qty ? Number(x.qty) : null,
        reason: x.reason,
        via: x.via,
      })),
    [rejects],
  );
  const columns = useMemo(
    () => [
      rejectHelper.accessor("timeMs", {
        id: "time",
        header: "Time",
        size: 96,
        meta: { label: "Time", filter: { kind: "since" } } satisfies ColMeta,
        cell: (c) => <span className="text-faint">{new Date(c.getValue()).toLocaleTimeString()}</span>,
      }),
      rejectHelper.accessor("book", {
        id: "book",
        header: "Book",
        size: 116,
        meta: { label: "Book", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => (
          <SymbolLink className="font-medium" onOpen={() => onOpen(c.getValue())} title={`Open ${c.getValue()}`}>
            {c.getValue()}
          </SymbolLink>
        ),
      }),
      rejectHelper.accessor("reason", {
        id: "reason",
        header: "Reason",
        size: 240,
        meta: { label: "Reason", title: "What the exchange said, or why the request didn't send", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => (
          <span className="text-sell" title={c.getValue()}>
            {c.getValue()}
          </span>
        ),
      }),
      rejectHelper.accessor("request", {
        id: "request",
        header: "Request",
        size: 76,
        meta: { label: "Request", title: "What was refused: a new order, a modify or a cancel", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => <span className="text-muted">{c.getValue() || "—"}</span>,
      }),
      rejectHelper.accessor("side", {
        id: "side",
        header: "Side",
        size: 60,
        meta: { label: "Side", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => <span className={c.getValue() === "BUY" ? "text-buy" : c.getValue() === "SELL" ? "text-sell" : "text-faint"}>{c.getValue() || "—"}</span>,
      }),
      rejectHelper.accessor("level", {
        id: "level",
        header: "Level",
        size: 60,
        meta: { label: "Level", filter: { kind: "multi" } } satisfies ColMeta,
        cell: (c) => <span className="text-muted">{c.getValue() || "—"}</span>,
      }),
      rejectHelper.accessor("price", {
        id: "price",
        header: "Price",
        size: 92,
        sortingFn: nullsLast("price"),
        meta: { label: "Price", align: "right", title: "The price the refused request asked for", filter: { kind: "range" } } satisfies ColMeta,
        cell: (c) => (c.getValue() === null ? <span className="text-faint">—</span> : fmtPrice(c.getValue()!)),
      }),
      rejectHelper.accessor("qty", {
        id: "qty",
        header: "Qty",
        size: 84,
        sortingFn: nullsLast("qty"),
        meta: { label: "Qty", align: "right", filter: { kind: "range" } } satisfies ColMeta,
        cell: (c) => (c.getValue() === null ? <span className="text-faint">—</span> : fmtQty(c.getValue()!)),
      }),
      rejectHelper.accessor("via", {
        id: "via",
        header: "Via",
        size: 116,
        meta: {
          label: "Via",
          title: "drop copy: the exchange rejected the order; FIX cancel reject: it refused a modify or cancel; send: the request itself failed",
          filter: { kind: "multi" },
        } satisfies ColMeta,
        cell: (c) => <span className="text-faint">{c.getValue()}</span>,
      }),
    ],
    [onOpen],
  );
  const facets = useMemo(() => {
    const count = (f: (r: RejectRow) => string) => {
      const m = new Map<string, number>();
      for (const r of rows) m.set(f(r), (m.get(f(r)) ?? 0) + 1);
      return [...m].map(([value, count]) => ({ value, count })).sort((a, b) => b.count - a.count);
    };
    return {
      book: count((r) => r.book),
      request: count((r) => r.request),
      side: count((r) => r.side),
      level: count((r) => r.level),
      reason: count((r) => r.reason),
      via: count((r) => r.via),
    };
  }, [rows]);
  return (
    <DataTable<RejectRow>
      id="quoter-rejects"
      data={rows}
      columns={columns as ColumnDef<RejectRow, unknown>[]}
      getRowId={(r) => r.id}
      defaultSorting={[{ id: "time", desc: true }]}
      filters={filters}
      onFiltersChange={setFilters}
      facets={facets}
      empty={error ?? "No rejects since the books started or their counts were last reset"}
    />
  );
}
