// What this app's server returns to the browser under /api. The server reshapes the True Markets
// responses into these so the UI has one order shape whether a row came from REST or DROPCOPY.

import type { OrderEvent, OrderStatus, OrderType, Side, TimeInForce } from "./wire.ts";

export type Mode = "live" | "demo";

export interface Session {
  mode: Mode;
  environment: "production" | "uat" | "demo";
  clientId: string | null;
  // What to call the account in the header: TM_ACCOUNT_LABEL if set, else the email in the token's
  // sub claim, else the CeFi client's mnemonic (unless it is an opaque hash), else null.
  accountLabel: string | null;
  // Why something is missing, in plain words, so the UI can say it instead of failing quietly.
  warnings: string[];
  // Set when QUOTER_URL points at a cefi-quoter; the header then shows the Quoter screen.
  quoter?: { url: string } | null;
}

export interface Instrument {
  id: string;
  symbol: string;
  status: string;
  baseAssetId?: string;
  quoteAssetId?: string;
  referencePrice?: string;
  priceBandsPercent?: string;
  notional24h?: string;
  quantity24h?: string;
  // The DeFi listing of the same asset, when there is one. DeFi takes market orders only.
  // decimals is the token's on-chain precision, the only limit on a DeFi quantity.
  defi?: { assetId: string; chain: string | null; symbol: string; decimals?: number };
}

// A DeFi market order goes through the gateway: it is quoted first, then signed and executed.
export interface DefiOrderInput {
  symbol: string;
  side: "BUY" | "SELL";
  // A buy spends this much USDC; a sell sells this much of the asset.
  qty: string;
}

export interface DefiQuote {
  orderId: string;
  side: "BUY" | "SELL";
  symbol: string;
  chain: string | null;
  // What goes in and what is expected to come out, after fees, in the asset names the gateway uses.
  qtyIn: string;
  assetIn: string;
  qtyOut: string;
  assetOut: string;
  fee: string;
  feeAsset: string;
  issues: string[];
  // False when the quote can't be executed, e.g. "Insufficient balance".
  executable: boolean;
  // When the server stops accepting execute for this quote (ms since epoch).
  expiresAt: number;
}

export interface DefiOrderState {
  orderId: string;
  status: "initialized" | "pending" | "cancel_pending" | "complete" | "canceled" | "active" | "failed";
  side?: "BUY" | "SELL";
  symbol?: string;
  chain?: string | null;
  executedQty?: string;
  executedVwap?: string;
  fee?: string;
  txHash?: string;
  explorerUrl?: string;
  failureReason?: string;
}

export function isDefiDone(s: DefiOrderState["status"]): boolean {
  return s === "complete" || s === "failed" || s === "canceled";
}

export interface OrderRow {
  orderId: string;
  externalId?: string;
  instrumentId?: string;
  symbol: string;
  side: Side;
  type: OrderType;
  tif: TimeInForce;
  status: OrderStatus;
  price?: string;
  qty: string;
  leavesQty: string;
  executedQty: string;
  vwap?: string;
  // Nanosecond timestamps as strings; createdNs is the earliest time this app has seen the order.
  createdNs: string;
  updatedNs: string;
  lastEvent?: OrderEvent;
  text?: string;
  // The order's exec inst flags (ALO, AON), [] for none. Only REST carries them, not DROPCOPY, so an
  // order seen only on the stream has none known (undefined) until REST is read or this console placed it.
  execInst?: string[];
  // Set on a DeFi order (through the gateway, from this console or anywhere else); unset on CeFi.
  venue?: "defi";
  explorerUrl?: string;
}

export interface FillRow {
  // match_id plus order_id: one match fills two orders, and both may be yours.
  id: string;
  orderId: string;
  symbol: string;
  side: Side;
  price: string;
  qty: string;
  feeBps?: string;
  liquidity?: "TAKER" | "MAKER" | "SETTER";
  timestampNs: string;
  // A DeFi order's fill: the whole executed amount at its average price, with its fee as feeBps.
  venue?: "defi";
  explorerUrl?: string;
}

// DeFi orders from the gateway, as rows for the Orders and Fills tables.
export interface DefiHistory {
  orders: OrderRow[];
  fills: FillRow[];
}

export interface NewOrderInput {
  symbol: string;
  side: Side;
  type: "LIMIT" | "MARKET";
  tif: TimeInForce;
  qty: string;
  price?: string;
  postOnly?: boolean;
  // MARKET only: qty is an amount of the quote asset (USDC), converted by the exchange at entry
  // (the QUOTE_QTY flag). A buy never spends more than qty.
  quoteQty?: boolean;
  externalId?: string;
}

export interface ModifyOrderInput {
  qty: string;
  price: string;
}

export interface CancelResult {
  accepted: string[];
  failed: { orderId: string; error: string }[];
}

// One asset in the wallet with what part of it is committed to CeFi.
export interface WalletBalance {
  assetId: string;
  economicAssetId?: string;
  symbol: string;
  name?: string;
  chain: string | null;
  // In the wallet and not allocated: total net of allocated, as GET /balances reports it.
  total: string;
  // Of that, what is free to use (not held by a transfer).
  available: string;
  held: string;
  // Committed to CeFi trading. The tokens stay in the wallet but can't leave until released.
  allocated: string;
  stable: boolean;
  // The token's on-chain precision; an amount can't be finer than this.
  decimals?: number;
}

// One asset on the exchange, from GET /v1/cefi/balances.
export interface CefiBalance {
  assetId: string;
  symbol: string;
  balance: string;
  unsettled: string;
  orderHold: string;
  transferHold: string;
  // balance + unsettled - order_hold - transfer_hold (and the fee holds for the fee asset).
  tradable: string;
  state: string;
}

export interface AssetPrice {
  // USD per unit; null when the asset has no live price.
  price: number | null;
  // Everything held of the asset, in USD: wallet plus CeFi, with allocated funds counted once.
  valueUsd: number | null;
}

export interface Balances {
  // By asset symbol, from GET /v1/gateway/portfolio. Empty when it could not be read.
  prices: Record<string, AssetPrice>;
  wallet: WalletBalance[];
  cefi: CefiBalance[];
  feesHold: string;
  unsettledFees: string;
  // Symbols that trade on CeFi; only these can be allocated.
  cefiSymbols: string[];
}

// What CeFi holds every USD stablecoin as. Allocating any USD stablecoin, on any chain, bridges it
// to USDC on Solana on the way in, so the wallet's USD stablecoins are one balance as far as CeFi
// is concerned.
export const CEFI_USD = "USDC";
export const CEFI_USD_CHAIN = "solana";

// A dollar stablecoin (USDC, USDT, USDG, …), by the same test the quoter uses.
export function isUsdStable(w: { stable?: boolean; symbol: string }): boolean {
  return !!w.stable && w.symbol.toUpperCase().includes("USD");
}

// The listing CeFi's USDC is held as: an allocation from anywhere else bridges to it first.
export function isCefiUsdListing(w: { symbol: string; chain: string | null }): boolean {
  return w.symbol.toUpperCase() === CEFI_USD && (w.chain ?? "").toLowerCase() === CEFI_USD_CHAIN;
}

// "funding": the allocation has to bridge first (any USD stablecoin other than USDC on Solana), and
// waits for its payloads to be signed; unsigned, the gateway rejects it after 3 minutes.
export type AllocationStatus = "funding" | "allocating" | "crediting" | "releasing" | "completed" | "rejected" | "stranded";
export type ReleaseStatus = "debiting" | "completed" | "rejected" | "stranded";

export interface CustodyMove {
  id: string;
  kind: "allocation" | "release";
  status: AllocationStatus | ReleaseStatus;
  assetId: string;
  symbol: string;
  amount: string;
  allocatedTotal?: string;
  failureReason?: string;
  createdAt: string;
  updatedAt: string;
  // The exchange's own transfer behind this move. It usually finishes in well under a second, while
  // the gateway can take 20 s or more to mark the move completed.
  exchange?: { transferId: string; status: string; doneAt?: string };
}

export function isCustodyPending(move: CustodyMove): boolean {
  return !["completed", "rejected", "stranded"].includes(move.status);
}

// Done on the exchange: the funds are already tradable (allocation) or free (release), even if the
// gateway hasn't caught up yet.
export function isCustodySettled(move: CustodyMove): boolean {
  return !isCustodyPending(move) || move.exchange?.status === "COMPLETED";
}

export interface ApiError {
  error: string;
  status?: number;
}

// ---------- cefi-quoter management API (apps/cefi-quoter), passed through by this server ----------
// Decimals are strings, as everywhere else; plain numbers are numbers.

export interface QuoterParamSpec {
  key: string;
  label: string;
  type: "number" | "integer" | "decimal" | "choice" | "boolean";
  // A fixed unit (bps, ms, x), "quote" for the quote currency, or "size" for a size in whichever
  // unit sizeUnit chooses (the base asset or the quote currency).
  unit?: string;
  // The section it belongs to: knobs that work together (Ladder, Fees, Taking…). Older quoters
  // don't send it.
  group?: string;
  help: string;
  min?: number;
  max?: number;
  options?: string[]; // choice only
}

export type QuoterParams = Record<string, number | string | boolean>;

export interface QuoterParamsResponse {
  params: QuoterParams;
  schema: QuoterParamSpec[];
}

// The quoter-wide settings (not any one book's), with the same kind of schema as a book's parameters.
export interface QuoterSettingsResponse {
  settings: QuoterParams;
  schema: QuoterParamSpec[];
}

export interface QuoterConn {
  up: boolean;
  reason?: string;
  since: string;
}

export interface QuoterOrder {
  externalId: string;
  orderId?: string;
  side: "BUY" | "SELL";
  level: number;
  price: string;
  qty: string;
  leaves: string;
  executed: string;
  pendingPrice?: string;
  pendingQty?: string;
  status: "NEW_PENDING" | "ACTIVE" | "MODIFY_PENDING" | "CANCEL_PENDING";
  pendingMs?: number;
  take?: boolean; // an IOC crossing the spread (level -1), not a resting quote
}

export interface QuoterTarget {
  side: "BUY" | "SELL";
  level: number;
  price: string;
  qty: string;
  setter?: boolean; // at this price it would set the best bid or ask, so a fill pays the setter fee
}

// Fee rates in bps of notional; negative is a rebate.
export interface QuoterFeeRates {
  makerBps: number;
  takerBps: number;
  setterBps: number;
}

// The rates a book prices with. source: the account's rates read from the exchange, the book's
// own parameters by choice (override), or its parameters because the exchange's aren't read yet.
export type QuoterExchangeFees = QuoterFeeRates & { setterFromMaker?: boolean; readAt: string };

export interface QuoterFees extends QuoterFeeRates {
  source: "exchange" | "override" | "parameters";
  exchange: QuoterExchangeFees | null;
}

export interface QuoterEvent {
  time: string;
  kind: "info" | "warn" | "fill" | "take" | "reject" | "param";
  message: string;
}

export interface QuoterMarket {
  symbol: string;
  instrumentId: string;
  baseAssetId: string;
  quoteAssetId: string;
  baseSymbol: string;
  quoteSymbol: string;
  reference: string; // the main source of fair value: a Coinbase product (BTC-USD), hyperliquid:xyz:GOOGL, kraken:GOOGLx/USD
  blend: QuoterBlend;
}

// A book's reference price: a weighted average of one or more sources, each lined up with a
// multiplier. See apps/cefi-quoter/reference/blend.go.
export interface QuoterSource {
  ref: string;
  weight: number; // 0 watches the source: checked against the others, not part of the price
  multiplier?: string; // turns the source's price into the price of one share; 1 if left out
  autoMultiplier?: boolean; // the quoter keeps the multiplier lined up with the other sources, slowly
  note?: string; // a suggestion's: where its multiplier came from
}

export interface QuoterBlend {
  sources: QuoterSource[];
  weighting?: "fixed" | "depth";
  maxDeviationBps?: number; // a source further than this from the others is left out
  tokenMultiplier?: string; // shares per token of the book; 1 if left out
  // Take tokenMultiplier from the token's contract. Left out, the quoter does if it's still 1.
  autoTokenMultiplier?: boolean;
  tokenMultiplierAt?: string; // when tokenMultiplier was read from the contract
}

// What a token's contract says one token is worth in shares, for a token that has one.
export interface QuoterToken {
  chain: string;
  address: string;
  auto: boolean; // the book follows it
  onChain: string | null; // null until it's been read
  readAt: string | null;
  changedAt?: string;
  next?: string; // a change scheduled for nextAt
  nextAt?: string;
}

export interface QuoterCorporateAction {
  kind: "split" | "multiplier" | "drift";
  ratio: number;
  multiplier: string; // the source multiplier that would line it up
  text: string;
}

export interface QuoterSourceView {
  ref: string;
  name: string;
  weight: number;
  multiplier: string;
  autoMultiplier?: boolean;
  bid: string | null;
  ask: string | null;
  mid: string | null;
  adjusted: string | null; // mid × multiplier
  spreadBps: number | null;
  depthUsd: string | null;
  ageMs: number | null;
  share: number; // of the blended price, 0 to 1
  gapBps: number | null; // against the other sources
  state: "in" | "watch" | "waiting" | "stale" | "out";
  note?: string;
  action?: QuoterCorporateAction;
}

export interface QuoterBlendView {
  sources: QuoterSourceView[];
  weighting: "fixed" | "depth";
  maxDeviationBps: number;
  tokenMultiplier: string;
  perShare: string | null;
  mid: string | null; // the book's fair value: per share × token multiplier
  bid: string | null;
  ask: string | null;
  used: number;
  problem?: string;
}

// POST /api/references/{symbol}/preview
export interface QuoterReferencePreview {
  symbol: string;
  blend: QuoterBlendView;
  bookBid: string | null;
  bookAsk: string | null;
  bookMid: string | null;
  bookGapBps: number | null;
  tokenMultiplier: string | null; // what would line the blend up with the book's own mid
  token?: QuoterToken;
  warnings: string[];
}

// Average prices after the fees known so far, counted from `since`; a side with no fills is null.
export interface QuoterVwap {
  buy: { qty: string; price: string } | null;
  sell: { qty: string; price: string } | null;
  since: string;
}

// GET /api/books/{symbol}: one book in full.
export interface QuoterStatus {
  market: QuoterMarket;
  enabled: boolean;
  state: "quoting" | "waiting" | "stopped";
  reason?: string;
  params: QuoterParams;
  reference: { mid: string; bid: string; ask: string; ageMs: number } | null;
  bestBid: string | null;
  bestAsk: string | null;
  mid: string | null;
  skewBps: number;
  // Since is when the position started counting (the book's first start, or its last reset); it
  // carries across quoter restarts.
  position: {
    qty: string;
    avgCost: string;
    realizedPnl: string; // before fees
    unrealizedPnl: string;
    // What the exchange charged for the fills counted here, as far as they're known. Older quoters don't send it.
    fees?: string;
    exit?: QuoterExit | null;
    limit?: QuoterPositionLimit | null;
    volumeBase: string;
    volumeQuote: string;
    // Average buy and sell prices after fees since `since`, DeFi buys included. Its since is later
    // than the position's when the quoter began keeping them partway. vwap24h is the same over the
    // last day. Null when the quoter can't tell; older quoters send neither.
    vwap?: QuoterVwap | null;
    vwap24h?: QuoterVwap | null;
    since: string;
  };
  // Free is shared by every book on the asset; budget and held are this book's. Kept is what no order
  // may use, left out of free.
  balances: { freeBase: string; freeQuote: string; budgetBase: string; budgetQuote: string; heldBase: string; heldQuote: string; keptBase?: string; keptQuote?: string; readAt: string | null };
  orders: QuoterOrder[];
  targets: QuoterTarget[];
  stats: {
    creates: number;
    modifies: number;
    cancels: number;
    rejects: number;
    errors: number;
    fills: number;
    takes: number;
    takeFills: number;
    // Requests refused for the exchange's rate limit, and how many of those paused every book.
    rateLimited?: number;
    rateLimitPauses?: number;
    // DeFi quotes asked for, and how many of them were bought.
    topUpQuotes?: number;
    topUps?: number;
    // DeFi quotes the arb asked for, and how many arbs bought back on DeFi.
    arbQuotes?: number;
    arbs?: number;
  };
  events: QuoterEvent[];
  warnings: string[];
  taking: QuoterTakeView | null;
  fees?: QuoterFees;
  // Buying the base asset back on DeFi. Older quoters don't send it.
  topUp?: QuoterTopUpView | null;
  stock?: QuoterStock; // as in the book list; absent for the same reasons
  cash?: QuoterStock;
  // Selling into a CeFi bid over DeFi and buying back there. Older quoters don't send it.
  arb?: QuoterArbView | null;
  token?: QuoterToken;
  blend?: QuoterBlendView;
}

// The last DeFi quote the arb asked for, and what came of it.
export interface QuoterArbCheck {
  time: string;
  side: "SELL" | "BUY"; // the CeFi leg: sell into a bid, or buy an ask
  cefiPrice: string; // the CeFi bid or ask it was measured against
  qty: string; // what the DeFi quote would buy or sell
  defiPrice: string; // all in; "0" when the quote failed
  edgeBps: number | null; // after both fees
  filled: string; // what the CeFi IOC filled
  decision: string;
}

// One way the arb could trade: SELL into a CeFi bid over the reference, or BUY an ask under it.
export interface QuoterArbSide {
  price: string | null; // the CeFi best bid (sell) or ask (buy)
  gapBps: number | null; // how far past the reference toward an arb: the bid over it, the ask under it
  stoodSecs: number | null; // how long it has stood past the threshold at one price
  qty: string; // what an arb now would trade
  usd: string; // the DeFi quote it would spend (sell), or what the CeFi buy costs (buy)
  blocker: string; // what stops this side, before the linger
}

export interface QuoterArbView {
  enabled: boolean;
  available: boolean;
  // How far past the reference a CeFi price must be: the arb edge plus the CeFi taker fee and the
  // DeFi fee (null until a quote has shown it).
  thresholdBps: number;
  takerFeeBps: number;
  defiFeeBps: number | null;
  lingerSecs: number;
  sell: QuoterArbSide;
  buy: QuoterArbSide;
  near: "SELL" | "BUY"; // the side nearer an arb, which blocker is about
  blocker: string; // why no quote goes out now; empty means one would
  nextCheckAt?: string;
  stage?: "selling on CeFi" | "buying on CeFi";
  current?: QuoterTopUp; // the DeFi leg, once the CeFi leg has filled
  last?: QuoterArbCheck;
}

// One DeFi top-up, from the quote it bought on to the allocation.
export interface QuoterTopUp {
  // Set for an arb's DeFi leg, absent for a top-up: "arb defi buy" buys back what it sold into a
  // CeFi bid (cefiAsk is that bid); "arb defi sell" sells what it bought at a CeFi ask (cefiAsk is
  // that ask), and then spend is the USDC it brings after the fee, which is what's allocated.
  // "cefi top-up" is a top-up bought on the CeFi book: no allocation, and defiPrice is the DeFi price
  // (all in) it beat, with edgeBps how far under that, absent and 0 when DeFi couldn't sell.
  kind?: "arb defi buy" | "arb defi sell" | "cefi top-up";
  defiPrice?: string;
  orderId: string;
  stage: "quoting" | "buying on DeFi" | "buying on CeFi" | "selling on DeFi" | "allocating" | "done" | "failed";
  startedAt: string;
  doneAt?: string;
  spend: string; // quote currency, fee included
  qty: string; // base asset: quoted, then received
  price: string; // before the fee: (spend - fee) / qty, or for a sale (spend + fee) / qty
  fee?: string; // the DeFi venue's fee, quote currency; older quoters don't send it
  cefiAsk: string;
  edgeBps: number; // under the CeFi ask, fee included
  txHash?: string;
  explorerUrl?: string;
  allocationId?: string;
  allocated?: string;
  result?: string;
}

// What other people's asks on CeFi would charge for a top-up, taker fee included.
export interface QuoterCefiOffer {
  qty: string; // how much they have at a price worth paying
  price: string; // all in, on average; "0" with no asks
  full: boolean; // the whole top-up
  blocker?: string; // why it can't be bought there
}

// The last time a book priced a top-up or arb, and what it decided.
export interface QuoterTopUpCheck {
  time: string;
  spend: string;
  qty: string;
  price: string;
  cefiAsk: string;
  edgeBps: number | null; // under the CeFi ask
  askBps?: number | null; // a top-up's: the ask that pays for it, over the reference
  bought: boolean;
  decision: string;
  cefi?: QuoterCefiOffer; // with "Also top up on CeFi" on
  source?: "defi" | "cefi"; // where it bought
}

export interface QuoterTopUpView {
  enabled: boolean;
  available: boolean;
  listing?: { assetId: string; symbol: string; chain: string; decimals: number };
  gonePct: number | null; // of the quoting inventory
  triggerPct: number;
  targetPct: number;
  inventory: string; // of the base asset, on CeFi
  full: string;
  askFloor?: string; // the replacement cost price the first ask is held to now
  blocker: string; // why no quote goes out now; empty means one would
  nextCheckAt?: string;
  current?: QuoterTopUp;
  last?: QuoterTopUpCheck;
  history: QuoterTopUp[];
  plan?: { qty: string; spend: string }; // what a quote now would ask for
  cefi?: QuoterCefiOffer; // what the CeFi asks would charge for it now, with "Also top up on CeFi" on
}

// How close one side is to a take. BUY takes the best ask; SELL hits the best bid.
export interface QuoterTakeSide {
  side: "BUY" | "SELL";
  kind: "profit take" | "takeout";
  enabled: boolean;
  price: string | null;
  qty: string; // shown there by other people
  edgeBps: number | null; // net, over the skewed mid, after the taker fee
  feeBps?: number; // the taker fee taken off edgeBps
  thresholdBps: number;
  size: string; // what a take would send now
  blocker?: string; // why it isn't taking; absent means it would
}

export interface QuoterTakeView {
  buy: QuoterTakeSide;
  sell: QuoterTakeSide;
}

type QuoterStats = QuoterStatus["stats"];

// Every book on one quote currency, added up.
// What closing a book's position now would fetch against the exchange's book, level by level,
// leaving out its own orders. source "top" when only the best bid or ask was known.
export interface QuoterExit {
  price: string; // average
  qty: string; // how much it could close; under the position when the book is thin
  value: string; // quote currency in (long) or out (short)
  pnl: string; // against the average cost, on qty
  levels: number;
  source: "depth" | "top";
}

// How far the book is from the inventory it should have, and the room left each way. target: measured
// from the quoting inventory, max being the most the bids may take it over; else from where the
// position started, max being the limit each way. Older quoters send only max and the rooms.
export interface QuoterPositionLimit {
  max: string;
  target?: boolean;
  off?: string; // base over (+) or under (-)
  ratio?: number; // -1..1, what the skew follows
  buyRoom: string;
  sellRoom: string;
}

export interface QuoterTotals {
  quote: string;
  books: number;
  quoting: number;
  realizedPnl: string;
  unrealizedPnl: string;
  fees?: string;
  volumeQuote: string;
  orders: number;
  stats: QuoterStats;
}

// One fill, with its edge at the time and mark-outs later (bps in our favor; null until due).
export interface QuoterTrade {
  id: number;
  time: string;
  symbol: string;
  quote: string;
  side: "BUY" | "SELL";
  kind: string; // maker, profit take or takeout
  level: number;
  qty: string;
  price: string;
  notional: string;
  refMid: string;
  edgeBps: number;
  markouts: (number | null)[];
  recovered?: boolean; // filled while the quoter was down: no fair value, left out of the averages
  unpriced?: boolean; // filled while the book had no reference price: the same
  // "cefi ask" for a DeFi top-up: refMid and edgeBps are against the CeFi best ask it was bought
  // under, it has no mark-outs, and it's left out of the edge and mark-out averages.
  // "defi" for a CeFi top-up: the same, against the DeFi price (all in) it beat.
  benchmark?: "cefi ask" | "defi";
  // A fill of yours from outside the quoter (placed by hand) that you added to the book's position:
  // no fair value at the time, so no edge or mark-outs, and left out of the averages. fillId is
  // the account fill it came from.
  manual?: boolean;
  fillId?: string;
  // The fee charged, in quote currency, and its rate: null until the quoter reads it from the
  // account's fills (a few seconds after the fill). Older quoters don't send them.
  orderId?: string; // the exchange's id for the order that filled
  fee?: string | null;
  feeBps?: number | null;
  liquidity?: "MAKER" | "TAKER" | "SETTER" | "DEFI";
}

export interface QuoterTradeSummary {
  symbol: string; // "" for every book
  trades: number;
  notional: string;
  edgeBps: number | null;
  edgePnl: number | null; // edge at fill in quote currency, summed
  fees?: number; // charged on the trades whose fee is known, in quote currency
  feeBps?: number | null; // notional-weighted over them
  feesPending?: number; // trades still waiting for their fee
  markouts: (number | null)[];
  retention: (number | null)[];
  // retention after fees: mark-out less the fee, over edge at fill, over trades whose fee is in. Older quoters don't send it.
  netRetention?: (number | null)[];
  // Edge at fill less fees, over the trades with both. Older quoters don't send them.
  netEdgeBps?: number | null;
  netEdgePnl?: number | null;
  marked: number[];
  markedPnl: (number | null)[];
  // What top-ups saved over the other place to buy (the CeFi best ask, or DeFi), after their fee, in quote currency;
  // missing with no top-ups, and from older quoters.
  topUpSavings?: number;
  byKind: Record<string, number>;
  horizonsSecs: number[];
}

// A request the exchange refused, or that failed to send.
export interface QuoterReject {
  time: string;
  book: string;
  request?: "create" | "modify" | "cancel";
  side?: "BUY" | "SELL";
  level?: string; // L0, L1, ... or take
  price?: string;
  qty?: string;
  reason: string;
  via: string; // drop copy, FIX cancel reject, or send
}

export interface QuoterTradesReport {
  trades: QuoterTrade[];
  total: QuoterTradeSummary;
  byBook: QuoterTradeSummary[];
  horizonsSecs: number[];
}

// One line per book in the desk status.
export interface QuoterBookSummary {
  market: QuoterMarket;
  enabled: boolean;
  state: QuoterStatus["state"];
  reason?: string;
  reference: string | null;
  position: string;
  // What the open PnL is made of: (reference − avgCost) × position, counting the book's own fills
  // since positionSince. Older quoters don't send these.
  avgCost?: string;
  positionSince?: string;
  realizedPnl: string;
  unrealizedPnl: string;
  fees?: string;
  exit?: QuoterExit | null;
  limit?: QuoterPositionLimit | null;
  orders: number;
  fills: number;
  heldBase: string;
  heldQuote: string;
  budgetBase: string;
  budgetQuote: string;
  maxQuoteAlloc: string;
  maxBaseAlloc: string;
  volumeQuote: string;
  // As in QuoterStatus's position; older quoters don't send them.
  vwap?: QuoterVwap | null;
  vwap24h?: QuoterVwap | null;
  stats: QuoterStats;
  // What the book is quoting against the exchange right now; older quoters don't send these. The
  // EBBO, the skewed mid the ladder centres on, the skew (+ shades the mid down while long) and its
  // cap, the book's own resting quotes (takes left out), and how close each side is to a take.
  bestBid?: string | null;
  bestAsk?: string | null;
  mid?: string | null;
  skewBps?: number;
  skewMaxBps?: number;
  quotes?: QuoterOrder[];
  taking?: QuoterTakeView | null;
  // The book's top-up in brief; absent without a DeFi venue, or from an older quoter.
  topUp?: QuoterTopUpSummary;
  // Absent until balances and the reference are in, with nothing to measure against, or from an older quoter.
  stock?: QuoterStock;
  cash?: QuoterStock;
  arb?: QuoterArbView;
}

// A book's base asset on CeFi against its target inventory: the quoting inventory, or the max position
// change when that isn't set. The same with top-ups on or off.
// For the quote currency (cash): what the book can bid with, against its cap, or the value of that
// target with no cap.
export interface QuoterStock {
  have: string; // over what's always kept
  kept?: string;
  target: string;
  basis: "topUpInventory" | "maxPosition" | "maxQuoteAlloc";
  leftPct: number; // 0..100
  lowPct: number; // left at the top-up trigger
  refillPct: number; // left after a top-up
}

// A book's top-up for the desk's quoting table: how much inventory is gone against the trigger
// (both % of the quoting inventory), the most the ask that pays for it may sit over the reference, what it's doing now, and the last quote.
export interface QuoterTopUpSummary {
  enabled: boolean;
  gonePct: number | null;
  triggerPct: number;
  maxPremiumBps: number;
  blocker: string;
  nextCheckAt?: string;
  current?: QuoterTopUp;
  last?: QuoterTopUpCheck;
}

// One asset in the ledger every book shares: free = spendable - foreign holds - our holds.
export interface QuoterAssetBalance {
  assetId: string;
  symbol: string;
  spendable: string;
  foreignHold: string;
  ourHold: string;
  aside?: string; // kept from every book for a DeFi top-up in flight
  kept?: string; // what no order may use: the USDC reserve, or a book's minimum inventory
  free: string;
  price: string | null; // one unit in the quote currency: 1 for USDC, a book's reference mid otherwise
}

export interface QuoterListing {
  symbol: string;
  instrumentId: string;
  baseSymbol: string;
  quoteSymbol: string;
  reference: string;
  underlying?: string;
  stock?: boolean;
}

// GET /api/status: the whole quoter process.
export interface QuoterDeskStatus {
  mode: "live" | "paper";
  // The client order id prefix on every order the quoter places. Older quoters don't send it.
  idPrefix?: string;
  environment: "production" | "uat" | "paper";
  transport: "rest" | "fix" | "paper";
  clientId: string;
  startedAt: string;
  connections: Partial<Record<"dropcopy" | "market" | "reference" | "orders", QuoterConn>>;
  balances: QuoterAssetBalance[];
  balancesReadAt: string | null;
  books: QuoterBookSummary[];
  available: QuoterListing[];
  warnings: string[];
  totals: QuoterTotals[];
  trades: QuoterTradeSummary;
  // The request pacer every book shares. Older quoters don't send it.
  // used / usedMin: new orders and modifies in the last second / minute; peak: the most in any second over the last minute.
  rateLimit?: { perSec: number; perMin?: number; used?: number; usedMin?: number; peak?: number; pausedForMs: number; lastAt: string | null };
  // The account's fee rates as the exchange last returned them (GET /clients/fees); missing until read,
  // and from older quoters. feesError is why the last read failed.
  fees?: QuoterExchangeFees;
  feesError?: string;
  // The DeFi quote budget every book's top-ups share. Older quoters don't send it.
  defiQuotes?: QuoterDefiQuotes;
}

// DeFi quotes share one rate limit with every user of the gateway, so the quoter keeps its own,
// far lower one. usedMin: quotes in the last minute; limited: 429s from the gateway this run.
export interface QuoterDefiQuotes {
  available: boolean;
  perMin: number;
  usedMin: number;
  pausedMs?: number;
  limited: number;
}

// What a reset starts from zero: the position and its cost, the PnL and volume, or the activity counts.
export type QuoterResetPart = "position" | "pnl" | "activity";

// A fill of yours from outside the quoter, offered to a book's position.
export interface QuoterManualFill {
  id: string;
  orderId: string;
  side: Side;
  price: string;
  qty: string;
  feeBps?: string;
  liquidity?: string;
  time: string;
}

// What the quoter made of fills offered to a book: how many it added (or would, on a dry run),
// and why it skipped the rest, by fill id.
export interface QuoterManualResult {
  added: number;
  dryRun?: boolean;
  skipped?: Record<string, string>;
}
