import type { QuoterArbView, QuoterBookSummary, QuoterDeskStatus, QuoterOrder, QuoterStock, QuoterTakeSide, QuoterTopUpSummary } from "../../shared/api.ts";

// What each book is quoting against the exchange, one row per book: the exchange's best bid and
// ask (EBBO), the book's own best bid and ask and how many quotes it rests each side, the skew on
// its mid, and how close each side is to a take.

export interface TakeGauge {
  kind: QuoterTakeSide["kind"];
  enabled: boolean;
  edgeBps: number | null; // after the taker fee
  feeBps: number; // the taker fee
  thresholdBps: number;
  // Edge over what a take needs, 0 to 1: 1 is there. Over 1 is past it.
  closeness: number;
  // bps still short of taking; 0 or less is there.
  shortBps: number | null;
  // It would take now: on, and nothing in the way.
  would: boolean;
  blocker?: string;
}

export interface QuotingRow {
  symbol: string;
  quote: string;
  state: QuoterBookSummary["state"];
  bboBid: number | null;
  bboAsk: number | null;
  bboMid: number | null;
  // The book's reference mid, as in Open PnL, and how far the BBO mid sits from it in bps of it:
  // + is over the mark.
  mark: number | null;
  driftBps: number | null;
  bboSpread: number | null;
  bboSpreadBps: number | null;
  myBid: number | null;
  myAsk: number | null;
  // How far the book's best quote is behind the exchange's best on its side, in bps of the mid: 0
  // at the touch.
  bidBehindBps: number | null;
  askBehindBps: number | null;
  quoteSpread: number | null;
  quoteSpreadBps: number | null;
  bids: number;
  asks: number;
  // The resting quotes, for the track.
  quotes: QuoterOrder[];
  // The skewed mid, and the skew as a share of its cap: + shades the mid down (long, leaning to
  // sell), − up (short). null without a cap set.
  mid: number | null;
  skewBps: number;
  skewMaxBps: number;
  skewLean: number | null;
  // SELL hits the best bid; BUY lifts the best ask.
  take: { sell: TakeGauge; buy: TakeGauge } | null;
  topUp: TopUpGauge | null;
  arb: ArbGauge | null;
  // An older quoter sends none of this.
  known: boolean;
}

const num = (v: string | null | undefined) => {
  const n = v == null ? NaN : Number(v);
  return n > 0 ? n : null;
};

export function gauge(t: QuoterTakeSide): TakeGauge {
  const edge = t.edgeBps;
  let closeness = 0;
  if (edge !== null) closeness = t.thresholdBps > 0 ? Math.max(0, edge / t.thresholdBps) : edge > 0 ? 1 : 0;
  return {
    kind: t.kind,
    enabled: t.enabled,
    edgeBps: edge,
    feeBps: t.feeBps ?? 0,
    thresholdBps: t.thresholdBps,
    closeness,
    shortBps: edge === null ? null : t.thresholdBps - edge,
    would: t.enabled && !t.blocker,
    blocker: t.blocker,
  };
}

export function quotingRow(b: QuoterBookSummary): QuotingRow {
  const bboBid = num(b.bestBid);
  const bboAsk = num(b.bestAsk);
  const quotes = (b.quotes ?? []).filter((o) => num(o.price) !== null);
  const bidQuotes = quotes.filter((o) => o.side === "BUY");
  const askQuotes = quotes.filter((o) => o.side === "SELL");
  const myBid = bidQuotes.length ? Math.max(...bidQuotes.map((o) => Number(o.price))) : null;
  const myAsk = askQuotes.length ? Math.min(...askQuotes.map((o) => Number(o.price))) : null;
  const bboMid = bboBid !== null && bboAsk !== null ? (bboBid + bboAsk) / 2 : null;
  // Spreads and distances in bps of the EBBO mid, or the book's own mid without one.
  const mid = num(b.mid);
  const mark = num(b.reference);
  const base = bboMid ?? mid ?? mark;
  const bps = (v: number) => (base ? (v / base) * 10_000 : null);
  const bboSpread = bboBid !== null && bboAsk !== null ? bboAsk - bboBid : null;
  const quoteSpread = myBid !== null && myAsk !== null ? myAsk - myBid : null;
  const skewMaxBps = b.skewMaxBps ?? 0;
  const skewBps = b.skewBps ?? 0;
  return {
    symbol: b.market.symbol,
    quote: b.market.quoteSymbol,
    state: b.state,
    bboBid,
    bboAsk,
    bboMid,
    mark,
    driftBps: bboMid !== null && mark !== null ? (bboMid / mark - 1) * 10_000 : null,
    bboSpread,
    bboSpreadBps: bboSpread === null ? null : bps(bboSpread),
    myBid,
    myAsk,
    bidBehindBps: myBid !== null && bboBid !== null ? bps(Math.max(0, bboBid - myBid)) : null,
    askBehindBps: myAsk !== null && bboAsk !== null ? bps(Math.max(0, myAsk - bboAsk)) : null,
    quoteSpread,
    quoteSpreadBps: quoteSpread === null ? null : bps(quoteSpread),
    bids: bidQuotes.length,
    asks: askQuotes.length,
    quotes,
    mid,
    skewBps,
    skewMaxBps,
    skewLean: skewMaxBps > 0 ? Math.max(-1, Math.min(1, skewBps / skewMaxBps)) : null,
    take: b.taking ? { sell: gauge(b.taking.sell), buy: gauge(b.taking.buy) } : null,
    topUp: b.topUp ? topUpGauge(b.topUp) : null,
    arb: b.arb ? arbGauge(b.arb) : null,
    known: b.quotes !== undefined,
  };
}

// How far the BBO mid may sit from the mark, in bps, before it's tinted, and before it's tinted more.
export const DRIFT_BPS = 10;
export const DRIFT_FAR_BPS = 25;

export function driftTone(bps: number | null): "none" | "over" | "farOver" | "under" | "farUnder" {
  if (bps === null || Math.abs(bps) < DRIFT_BPS) return "none";
  const far = Math.abs(bps) >= DRIFT_FAR_BPS;
  return bps > 0 ? (far ? "farOver" : "over") : far ? "farUnder" : "under";
}

// A book's top-up for the quoting table: a bar of how much of its quoting inventory is gone (0 to 1)
// with the trigger marked, and one short line of what it's doing.
//   off      top-ups are off for the book
//   below    enough inventory left
//   checking past the trigger: asking DeFi on its interval, or held back (the tooltip says why)
//   active   a buy under way
export interface TopUpGauge {
  state: "off" | "below" | "checking" | "active";
  gone: number; // 0..1
  trigger: number; // 0..1
  text: string;
  title: string;
  // For sorting: how far past the trigger, with a buy under way first and off last.
  rank: number | undefined;
}

// The color of a book's stock in the book list: green down to where a top-up refills to, yellow from
// there to the trigger, red at or under it.
export function stockTone(s: QuoterStock): "ok" | "warn" | "high" {
  // Rounded against the refill level: a refill lands a hair to either side of it.
  return s.leftPct <= s.lowPct ? "high" : Math.round(s.leftPct) < s.refillPct ? "warn" : "ok";
}

const stageVerb: Record<string, string> = { quoting: "quoting", "buying on DeFi": "buying", "buying on CeFi": "buying", "selling on DeFi": "selling", allocating: "allocating" };

export function topUpGauge(t: QuoterTopUpSummary, now = Date.now()): TopUpGauge {
  const gone = Math.max(0, Math.min(1, (t.gonePct ?? 0) / 100));
  const trigger = Math.max(0, Math.min(1, t.triggerPct / 100));
  const goneText = t.gonePct === null ? "inventory not known" : `${Math.round(t.gonePct)}% of the quoting inventory gone, trigger ${t.triggerPct}%`;
  const lines = [goneText];
  if (t.blocker) lines.push(t.blocker);
  if (t.last) {
    const ago = Math.max(0, Math.round((now - Date.parse(t.last.time)) / 1000));
    lines.push(`Last quote ${ago}s ago: ${t.last.decision}`);
  }
  const title = lines.join("\n");
  if (!t.enabled) return { state: "off", gone, trigger, text: "off", title: "Top-up is off for this book", rank: undefined };
  if (t.current && stageVerb[t.current.stage]) {
    const qty = Number(t.current.qty);
    return { state: "active", gone, trigger, text: `${stageVerb[t.current.stage]}${qty > 0 ? ` ${trimQty(qty)}` : ""}…`, title, rank: 2 };
  }
  if (t.gonePct === null) return { state: "below", gone, trigger, text: t.blocker || "inventory not known", title, rank: gone - trigger };
  if (t.gonePct < t.triggerPct) return { state: "below", gone, trigger, text: "stocked", title, rank: gone - trigger };
  const next = t.nextCheckAt ? Math.ceil((Date.parse(t.nextCheckAt) - now) / 1000) : null;
  const ask = t.last?.askBps;
  let text: string;
  if (ask !== null && ask !== undefined) {
    text = `ask ${ask < 0 ? "−" : "+"}${Math.abs(Math.round(ask))} / ${t.maxPremiumBps} bps${next !== null && next > 0 ? ` · ${next}s` : ""}`;
  } else {
    text = t.blocker || "checking";
  }
  return { state: "checking", gone, trigger, text, title, rank: 1 + (gone - trigger) };
}

// A book's DeFi arb for the quoting table, on the side nearer an arb: a bar of how far the CeFi bid
// sits over the reference, or the ask under it, against the threshold (the arb edge and both
// fees), and one short line of what it's doing, led by which side ("bid" or "ask").
//   off       the arb is off for the book
//   below     neither side past the threshold
//   lingering past it, waiting for the price to stand the linger
//   checking  stood long enough: asking DeFi on its interval
//   held      past it, but something else holds it back (the text says what)
//   active    the CeFi leg in flight, or the DeFi leg settling
export interface ArbGauge {
  state: "off" | "below" | "lingering" | "checking" | "held" | "active";
  side: "bid" | "ask";
  closeness: number; // 0..1 of the threshold
  text: string;
  title: string;
  // For sorting: an arb under way first, then the nearest to firing, off last.
  rank: number | undefined;
}

export function arbGauge(a: QuoterArbView, now = Date.now()): ArbGauge {
  const side = a.near === "BUY" ? "ask" : "bid";
  const near = a.near === "BUY" ? a.buy : a.sell;
  const gap = near.gapBps;
  const thr = a.thresholdBps;
  const closeness = gap === null ? 0 : thr > 0 ? Math.max(0, Math.min(1, gap / thr)) : gap > 0 ? 1 : 0;
  const gapText = `${side} ${gap === null ? "—" : `${gap < 0 ? "−" : ""}${Math.abs(Math.round(gap))}`} / ${Math.round(thr)} bps`;
  const fee = a.defiFeeBps === null ? "the DeFi fee (not known until a quote shows it)" : `a ${a.defiFeeBps.toFixed(1)} bps DeFi fee`;
  const sideLine = (name: string, past: string, s: QuoterArbView["sell"]) =>
    s.gapBps === null ? `No CeFi ${name}` : `CeFi ${name} ${s.gapBps.toFixed(1)} bps ${past} the reference`;
  const lines = [
    `${sideLine("bid", "over", a.sell)}; ${sideLine("ask", "under", a.buy)}`,
    `Needs ${thr.toFixed(0)}, with the ${a.takerFeeBps} bps taker fee and ${fee}`,
  ];
  if (near.stoodSecs !== null) lines.push(`The ${side} has stood ${Math.floor(near.stoodSecs)}s of ${a.lingerSecs}s`);
  if (Number(near.qty) > 0) {
    lines.push(
      a.near === "BUY"
        ? `Would buy ${trimQty(Number(near.qty))} for ${Number(near.usd).toFixed(2)} and sell it on DeFi`
        : `Would sell ${trimQty(Number(near.qty))} and buy it back with a ${Number(near.usd).toFixed(2)} DeFi quote`,
    );
  }
  if (a.blocker) lines.push(a.blocker);
  if (a.last) {
    const ago = Math.max(0, Math.round((now - Date.parse(a.last.time)) / 1000));
    lines.push(`Last quote ${ago}s ago: ${a.last.decision}`);
  }
  const title = lines.join("\n");
  if (!a.enabled) return { state: "off", side, closeness, text: "off", title: "DeFi arb is off for this book", rank: undefined };
  if (a.stage) return { state: "active", side, closeness, text: `${a.stage}…`, title, rank: 3 };
  if (a.current && stageVerb[a.current.stage]) {
    const qty = Number(a.current.qty);
    return { state: "active", side, closeness, text: `${stageVerb[a.current.stage]}${qty > 0 ? ` ${trimQty(qty)}` : ""} on DeFi…`, title, rank: 3 };
  }
  if (gap === null || gap < thr) return { state: "below", side, closeness, text: gap === null ? `no ${side}` : gapText, title, rank: closeness };
  const next = a.nextCheckAt ? Math.ceil((Date.parse(a.nextCheckAt) - now) / 1000) : null;
  if (a.blocker.startsWith(`${side} has stood`)) {
    const stood = near.stoodSecs ?? 0;
    return { state: "lingering", side, closeness, text: `${gapText} · ${Math.floor(stood)}/${a.lingerSecs}s`, title, rank: 1 + stood / Math.max(1, a.lingerSecs) };
  }
  if (next !== null && next > 0) return { state: "checking", side, closeness, text: `${gapText} · ${next}s`, title, rank: 2 };
  if (a.blocker) return { state: "held", side, closeness, text: a.blocker, title, rank: 1 };
  return { state: "checking", side, closeness, text: "quoting…", title, rank: 2.5 };
}

const trimQty = (q: number) => (q >= 100 ? q.toFixed(0) : q >= 1 ? q.toFixed(2) : String(Number(q.toPrecision(2))));

// Quoting books first, then waiting, then stopped; by symbol within each.
export function quotingRows(d: QuoterDeskStatus): QuotingRow[] {
  const order = { quoting: 0, waiting: 1, stopped: 2 };
  return d.books.map(quotingRow).sort((a, b) => order[a.state] - order[b.state] || a.symbol.localeCompare(b.symbol));
}
