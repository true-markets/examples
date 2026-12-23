# CeFi Quoter

A market maker for the True Markets CeFi exchange, written to be read. One process quotes **as many books as you add**, and every book draws on **one shared view of the account's balances**, so two books never spend the same USDC. For each book it quotes a ladder of post-only bids and asks around a reference price, keeps them in place with **modifies**, crosses the spread to get out of inventory when the exchange's book pays for it, and follows every order on the WebSocket **drop copy**. Books are added, started, stopped and tuned while it runs from a small management API, which the [CeFi Console](../cefi-console/) puts a screen on.

It runs without an API key in **paper mode**: a simulated exchange priced off live market prices (Coinbase for crypto, Hyperliquid for tokenized stocks), so you can watch it quote, fill and manage inventory before any real money is involved.

> [!WARNING]
> - **With an API key, every order is real.** There is no sandbox on production. Use `TM_ENV=uat` (the default in `.env.example`) until you trust your settings.
> - **A market maker loses money to faster traders.** Your quotes fill exactly when the market moves through them. Spread, skew and the max position change are how you get paid for that risk; paper mode shows you how much of it there is.
> - **Run it on your own machine.** The management API listens on 127.0.0.1 and changes how your money is quoted. It refuses any other address unless you set `ADMIN_TOKEN`.

## Run it

You need Go 1.25 or newer (`brew install go`, or [go.dev/dl](https://go.dev/dl/)).

```bash
cp .env.example .env
```

```bash
go run .
```

With no key it starts in paper mode with 10,000 USDC, 0.05 BTC, 1 ETH and 20 SOL (`PAPER_BALANCES`), and offers BTC-USDC, ETH-USDC and SOL-USDC. It starts with no books. Add one from the console's Quoter screen (next section), or:

```bash
curl -X POST http://127.0.0.1:4860/api/books -d '{"symbol": "BTC-USDC"}'
```

A new book starts stopped, showing the ladder it would quote. To start every book:

```bash
curl -X POST http://127.0.0.1:4860/api/start
```

The books you add, and each book's settings, are saved to `books.json` and come back on the next start, stopped (or quoting, with `QUOTER_AUTOSTART=true`).

Ctrl-C cancels every order on every book and waits for the exchange to confirm before it exits.

### Watch it from the CeFi Console

In `../cefi-console`, add the quoter's address to `.env`, then start the console as usual:

```bash
echo QUOTER_URL=http://127.0.0.1:4860 >> .env
```

```bash
npm run dev
```

A **Trading | Quoter** switch appears in the header. The Quoter screen has:

- **Books**: every book, with its state, orders, position (in the asset and in USD) and PnL. Amounts in the quote currency are shown as USD, whichever dollar stablecoin it is. Pick one from the list of books the exchange offers to add it, then set up its reference sources with a live preview (see [Reference prices](#reference-prices)). **Start all** and **Stop all** act on every book.
- **Shared balances**: the ledger every book draws on, in USD with quantities under them: **Balance** (your CeFi balance), **Trading** (held by the quoter's orders), **Unused** (what's left for new orders), and **Other orders** when orders the quoter didn't place hold funds. Sortable and filterable.
- For the selected book: its state and the reason for it, the ladder (where each order rests next to where the strategy wants it), position and PnL, its budget, activity, an event feed, and a field for every parameter. Change one, press **Apply**, and the book uses it on its next cycle; it's saved to `books.json` too. **Start quoting** asks for confirmation on production. **Stop and pull quotes** cancels that book's orders. A stopped book with nothing resting can be removed.

### Going live

1. Create an API key at [app.truemarkets.co](https://app.truemarkets.co) (Settings, API keys) on an account enabled for CeFi trading. The browser downloads a JSON file with `key_id` and a P-256 `private_key`.
2. Move it into `.secrets/` (gitignored). With a key there, the quoter runs live.
3. Allocate the funds you want quoted to CeFi. The console's Balances panel does this.
4. Set `TM_ENV` (`uat` or `production`).
5. Start it and add books on the Quoter screen. The list is every active instrument on the exchange, re-read every 5 minutes, so a book the exchange lists later shows up without a restart (adding one by symbol through the API reads the list again right away). Give each book a `quoteSize` that clears the exchange's $1 minimum at its price (the screen warns when it doesn't), and when several books share a quote asset, a `maxQuoteAlloc` each (see below).
6. Check each preview ladder, then press **Start quoting**.

On start-up it cancels any orders an earlier run left on any book (recognized by the `cq` prefix on their client order ids), so a crash never leaves quotes it can't see.

### FIX instead of REST

Most people should quote over REST. FIX is there for firms that already run FIX, and it brings one real advantage: **cancel on disconnect**. If the session drops, the exchange pulls every order the session placed. REST has no equivalent.

```bash
ORDER_TRANSPORT=fix
FIX_ADDR=host:port          # from support@truemarkets.co; FIX runs over a private connection
FIX_TLS=false               # the default: plain FIX, not TLS
FIX_SENDER_COMP_ID=yourfirm-mm1
FIX_TARGET_COMP_ID=...      # assigned by the exchange
```

The connection is plain FIX over TCP, not TLS: the private network is what protects it. If the server logs "Received data that is not a FIX message" and drops you, the quoter is speaking TLS to it; check `FIX_TLS=false`. Every book shares one FIX session; each order names its symbol. The session uses the same API key file as REST. The Logon carries your `key_id` as Username (553) and, as Password (554), an ES256 signature over `SendingTime + MsgType + MsgSeqNum + SenderCompID + TargetCompID + Username` ([fix/session.go](fix/session.go)). Only order entry moves to FIX. Order state still comes from the WebSocket drop copy, so the rest of the quoter can't tell the difference.

Every logon resets sequence numbers, so nothing is stored between sessions. If the exchange asks for a resend, the quoter answers with a gap-fill and never replays an old order. The exchange then never acts on the requests in that range. A skipped replace leaves the quoter's chain of ClOrdIDs pointing at one the exchange has never seen, and every replace or cancel after it is refused as "Unknown order". So after a gap-fill, each book gives up on all of its orders: it cancels each one over REST by its exchange order ID (`DELETE /v1/cefi/orders/{id}`), which doesn't depend on the chain, and quotes a fresh ladder. A single replace refused as "Unknown order" is handled the same way, for that one order only. Until the exchange confirms an order is gone, its fills still count toward position.

## How it works

```
                      ┌───────────────────────── cefi-quoter ─────────────────────────┐
                      │  desk: routes each message to its book                        │
 Coinbase/HL/Kraken ─▶│   ┌─ book BTC-USDC ─────────────────────────────┐             │
  (one connection,    │   │ reference ─▶ ladder ─▶ plan ─▶ reserve ─▶ send ──REST/FIX──▶ exchange
   every product)     │   │ EBBO, depth, drop copy ─▶ orders, position   │   ▲         │
 CeFi WS: EBBO,DEPTH─▶│   └──────────────────────────────────────────────┘   │         │
 CeFi WS: DROPCOPY ──▶│   ┌─ book ETH-USDC ── (the same) ──────────────────┐ │         │
                      │   └────────────────────────────────────────────────┘ │         │
                      │                                                      │         │
 GET /balances ──────▶│   ledger: one view of the balances for every book ───┘         │
  (every 10 s)        │                                                                │
 GET /orders/trade ──▶│   journal: each fill's fee, while any is still missing         │
                      └────────────────────── management API :4860 ────────────────────┘
                                                    ▲
                                         CeFi Console / curl
```

Each book runs its own loop. Every cycle, which runs on each reference tick, drop copy or parameter change and at least every 250 ms:

1. **Fair value.** The book's reference mid ([reference/](reference/)). A market maker needs a price from somewhere deeper than the book it quotes into; [Reference prices](#reference-prices) says where each book's comes from.
2. **Skew.** The mid shifts toward the inventory the book should have ([Inventory](#inventory-what-a-book-holds-and-what-it-risks)): over it means a lower mid, so the asks fill more readily than the bids, and under it a higher one. Up to `SKEW_BPS`.
3. **Ladder.** Level *i* sits `SPREAD_BPS × LEVEL_SPREAD_MULT^i` from the mid, sized `QUOTE_SIZE × LEVEL_SIZE_MULT^i`, rounded to the exchange's tick and lot. With the [Top-up](#top-up-refilling-inventory) on and inventory down, the asks move out to pay for a refill. Sizes are capped inside out by the max position change and the budget, so the inner levels get funded first ([quoter/ladder.go](quoter/ladder.go)).
4. **Plan.** Compare the ladder with the orders resting and work out the fewest requests that close the gap ([quoter/plan.go](quoter/plan.go)). That is the part worth reading closely, and the next section explains it.
5. **Reserve and send**, one request at a time. Before a new order or a modify goes out, it takes its funds from the shared ledger, so a book never sends an order another book has already spent the money for ([Many books, one balance](#many-books-one-balance)).

### Modify, don't cancel and replace

The quoter prefers modifying an order in place (`PATCH /v1/cefi/orders`, or a FIX OrderCancelReplaceRequest) to canceling it and placing a new one:

- **It keeps the funds held.** The exchange re-sizes a modified order's hold in place. Cancel-then-new releases the hold and then needs it back, and the new order can reach the exchange before the cancel has freed anything. When you quote with nearly all of your balance, that new order is rejected for insufficient balance, and the level goes dark until the next cycle. A modify never has that window.
- **It's half the traffic.** One request and one drop copy instead of two of each, against the same rate limit.
- **The order keeps its identity.** Same client order id, so nothing has to re-learn which order is which.

The order of the requests matters as much as the kind. A plan goes out as cancels first, then modifies that hold the same or less, then modifies that hold more, then new orders. Every request that needs funds therefore comes after the ones that release them. Within each group, moves away from the spread go before moves toward it. Every price is also clamped one tick inside our own nearest order on the other side, and inside the exchange's best price on the other side, so a post-only quote is never sent at a price where it would be rejected.

`paper/exchange_test.go` shows the difference in a few lines: with the whole balance on one bid, moving it with a modify works, and placing a second order does not.

A modify goes out for a price that moved past `modifyThresholdBps`, or for a size more than 10% away from what rests (`resizeTolerance` in [quoter/plan.go](quoter/plan.go)). Smaller size changes wait, because sizes move all the time without anything worth sending. A book sized in dollars has a different base size at every tick of the reference. When a ladder uses its whole budget, its deepest level is sized by whatever budget is left, and that moves with every fill, fee hold and order any other book places on the same asset. Before the tolerance, each of those sent a modify, one size increment at a time. `TestRequotesDontChaseEveryTick` replays 300 cycles of a dollar-sized book on a fully used budget, with no price past the threshold: 329 modifies without the tolerance, none with it. Two exceptions: an order the position limit cuts shrinks at once, however little, and a price move takes the new size with it. A modify that the free balance would cut back to exactly what already rests isn't sent.

### Staying under the rate limit

The exchange's order checks hold each account to a number of orders **per second** and a number **per minute** (100 and 2,000 on production; `ORDER_RATE_LIMIT` and `ORDER_RATE_LIMIT_PER_MIN` default to 90 and 1,800). Each is a fixed window that opens with the first request after the last one ran out. New orders and modifies count; cancels don't, and are never refused for the rate. A request the minute limit refuses doesn't count toward it, so once the minute is spent, every new order and modify is refused until that window ends, up to a minute later.

Every book shares one budget to match (`quoter/pacer.go`): no more than `ORDER_RATE_LIMIT` new orders and modifies in any one second and `ORDER_RATE_LIMIT_PER_MIN` in any one minute, counted back from each send. A rolling window never holds more than a fixed one of the same length, so staying under it keeps the exchange's count under too, however its windows line up. Leave some room under the exchange's numbers: requests spaced out here can still arrive bunched together. A book that runs out mid-round stops there and plans again on its next cycle, with fresh prices, rather than queueing requests that would be stale by the time they went out. Cancels always go out, so stopping a book pulls its quotes at once even with the budget spent.

Both limits can be changed while the quoter runs (`PATCH /api/settings`, or **Quoter settings** at the top of the console's all-books parameter editor). They take effect at once and are saved under `"settings"` in the books file, where they win over `.env` on the next start.

If the exchange rejects a request for its rate limit anyway ("Rate limit exceeded" over FIX, a 429 over REST), every book stops sending new orders and modifies for a second, and its state reads "rate limited". Resting quotes stay where they are. Another rate-limit reject within 30s of the last pause doubles it, up to 30s, long enough for the exchange's minute to run out. Rejects for requests already on the wire land during the pause and neither extend it nor fill the events: each pause is one event.

Each pause counts as one hit on the book whose request set it off (`rateLimitPauses` in its stats), and every request refused counts in `rateLimited`. Both carry across restarts with the rest of the activity. `GET /api/status` also reports `idPrefix`, the client order id prefix on every quoter order, so other tools can tell its orders apart; it adds the rate-limit counts up in `totals` and gives the pacer's limits (`perSec`, `perMin`), the new orders and modifies sent in the last second and minute (`used`, `usedMin`), the most in any second over the last minute (`peak`), any pause running and the last hit this run in `rateLimit`; the Quoter screen shows them in the Activity bar and each book's Activity card. `POST /api/books/{symbol}/reset-rejects` (or **Reset rejects** on the book's Activity card) starts one book's reject, error and rate-limit counts from zero; `POST /api/reset-rejects` (or **Reset rejects** on the Activity bar) does every book and forgets the last hit. Nothing else is reset.

### Taking: getting unstuck

Resting quotes alone can jam a book. A move fills one side up to the max position change, that side stops quoting, and the position only comes back when someone trades against the other side's quotes. So each book has two takers that cross the spread with an IOC (immediate or cancel) order when the exchange's book pays for it. Both are ported from the internal Python quoter ([quoter/taker.go](quoter/taker.go)):

- **Profit taker (on by default).** While long, it sells into the best bid; while short, it buys the best ask, when that price beats the skewed mid by enough. "Enough" starts at `TAKE_EDGE_BPS` and falls toward `TAKE_FLATTEN_FLOOR_BPS` as the position nears the max position change: a full book gets out readily, a nearly flat one waits for a good price. It never closes below what the position cost, after the taker fee. Getting flat isn't worth booking a loss, so an underwater position is left for the ladder's quotes to work off.
- **Takeout (off by default).** It crosses to build a position when the book sits at least `TAKE_EDGE_BPS` past fair value, betting the dislocation closes. Past half the max position change it needs more edge and takes less, and it stops at 90%, so there's always room left for the ladder and for getting out.

All take edges are measured against the skewed mid, net of the taker fee (see Fees below): with a 25 bps take edge and a 5 bps taker fee, a takeout needs the book 30 bps past fair value. The Quoter screen shows each side's edge after the fee, and the fee itself. They count only other people's orders: if our own quote is the best price, it's subtracted, so a take never trades with ourselves. A take is sized to the least of what the book shows, `TAKE_MAX_SIZE`, the room under the max position change (a profit take stops at flat) and what's free. It reserves its funds from the shared ledger like any order. If a profit take has the edge but the book's own quotes on that side hold everything, it cancels the outermost quote first and takes on the next cycle. One take is in flight at a time, at most one per `TAKE_COOL_DOWN_MS`. Takes show on the Quoter screen's Activity card and in the event feed.

**Under the $1 minimum, an IOC goes out at $1 anyway.** The exchange refuses an order worth less than $1, so a sub-$1 order resting at a price worth taking (often a mispriced one) would otherwise sit in the way for good. A take, an arb's CeFi leg or the IOC after an arb frees base is sized up to the least size on the lot that meets $1, if the funds cover it: an IOC fills only what's there and cancels the rest. The DeFi legs do the same. A top-up short by less than $1's worth buys $1, and an arb's buy-back or DeFi sale for a fill under $1 trades $1, leaving the book a hair past where it started.

### Fees

CeFi charges three rates, in bps of notional (negative is a rebate): **taker** on an order that crosses the spread, **maker** on a resting order that fills, and **setter** on a resting order that filled while it was the order that set the best bid or ask (entered strictly better than every other order on its side; Rulebook 2.14.2). The quoter reads the account's rates from `GET /v1/cefi/clients/fees` at start and every 5 minutes. It reads `setter_fee_bps` when the exchange returns one; until then setters are charged the maker rate, as the rulebook says.

They price like this:

- **Quotes.** Every level sits Spread plus the maker fee from the mid, so Spread is your edge after the fee.
- **Setter rebate.** When the setter fee is below the maker fee, the first level may move in by up to the difference, to one tick better than everyone else's best price, as the rebate makes up the edge. It only moves as far as it needs to: if its normal price already sets the best, it stays there and the rebate is extra. The Ladder card marks such a target "set". Deeper levels don't move.
- **Takes.** Every take's edge is counted after the taker fee, and a profit take must clear the position's cost plus the fee.

Each book can override the exchange's rates: turn on **Override exchange fees** in its parameters and set **Maker fee**, **Taker fee** and **Setter fee**. Those parameters also price a book until the exchange's rates are first read. The Fees heading in Parameters shows what the book prices with now and what the exchange last reported. `OVERRIDE_FEES`, `MAKER_FEE_BPS`, `TAKER_FEE_BPS` and `SETTER_FEE_BPS` set the starting values. In paper mode the "exchange" reports `PAPER_MAKER_FEE_BPS` and `PAPER_TAKER_FEE_BPS`.

In paper mode the exchange's best bid and offer are the reference's, with its sizes, so takes fill against the live Coinbase or Hyperliquid book. Because that's the same book the quoter prices from, takes are rare there unless you lower the take edge. Live, they fire when the CeFi book moves away from the reference.

Left out of the port: the momentum taker (retired in the Python quoter: it made 1–3 bps gross against 6–10 bps of taker cost), takes against our own ladder's targets, mark-out learning and the regime gates.

### Inventory: what a book holds, and what it risks

Stock is what a market maker works with, so each book is measured by what it has against what it should have ([quoter/exposure.go](quoter/exposure.go)):

| Setting | What it does |
|---|---|
| **Always keep** (`MIN_INVENTORY`) | A long-term holding. No ask, take or arb may touch it. |
| **Quoting inventory** (`TOPUP_INVENTORY`) | The stock to quote with, on top of that. The skew leans toward it: up as it runs out, down as it piles up. |
| **Max position change** (`MAX_POSITION`) | How far over the quoting inventory the bids may take it. This is what a falling market can leave a book with. |
| **Always keep in USDC** (`QUOTE_RESERVE`) | One amount for the whole quoter. No bid, take, arb or top-up may use it. |
| **Max top-up loss a day** (`TOPUP_MAX_LOSS`) | Stops top-ups from chasing a price that runs away. |

The most a book can hold is the first three added up. Nothing stops the asks but running out: what refills them has limits of its own. A fill counts toward the limit at once, before a balance read shows it, and so does a top-up on its way.

> [!IMPORTANT]
> A book that holds more than its quoting inventory plus the max position change doesn't bid until it has sold down to that. If you hold more on purpose, put the rest in **Always keep**.

With no quoting inventory set, there's no telling what a book should have. It's measured from where it started instead: bought minus sold, limited both ways by the max position change.

### Top-up: refilling inventory

A book can only show asks while the account has the base asset on CeFi. When that runs low, or out, the quoter buys more on DeFi and allocates it to CeFi, so it keeps quoting both sides ([quoter/topup.go](quoter/topup.go)). Off by default; turn on **Top-up** in a book's parameters (`TOPUP=true` for new books) and set **Quoting inventory** (`TOPUP_INVENTORY`). It buys nothing until that's set.

What the position sold at doesn't decide whether to refill. Say a book sold its AMZN at $120 and the price is now $150. The $30 is already missed whether it refills or not, and refusing to buy over $120 only leaves it with no asks for as long as the rally lasts. It does decide how much: buying back at $150 what sold at $120 books the $30, and in a rally that can happen again and again. **Max top-up loss a day** caps it. Each top-up buys only as much as keeps the book's realized PnL over the last 24 hours, after fees, above that loss; what the book earned in that time counts toward it. Past it, the asks sell what's left and the bids do the refilling, until older losses are a day old or the price comes back.

Within that, what matters is whether the refill can be sold for more than it costs:

- **The asks pay for it.** From the top-up target down, the first ask sits no lower than what DeFi charges for a replacement, after its fee, plus the maker fee and `TOPUP_MIN_PROFIT_BPS` (20). With the reference at $150 and DeFi at $150.30 all in, that's an ask of $150.60 before any maker fee. The levels behind it keep their distance. Between quotes the DeFi price is taken as the reference plus the last quote's premium.
- **It only buys if that ask is worth showing.** When it would sit more than `TOPUP_MAX_PREMIUM_BPS` (50) over the reference, DeFi is too dear and it doesn't buy. Replacement cost never pushes an ask past this either.
- **The asks thin out.** From the trigger down, each ask is at most half of what's left, down to the exchange's $1 minimum, so there's something to show while a refill settles. A fast run of fills can still empty the book before it does.

> [!WARNING]
> A refill is inventory bought at today's price. If the price falls before the asks fill, it sells for less than it cost. `TOPUP_INVENTORY` bounds what top-ups buy up to (the bids can add to it, up to the max position change), so set it to what you're willing to hold. The DeFi price can also be over the best ask on CeFi: the refill then waits for the market to come to its ask.

DeFi quotes and orders use **the True Markets router only** (`include_quoters: ["true_markets"]`), for top-ups and the arb alike. They never go to the outside aggregators, whose rate limit every True Markets user shares. If the router doesn't trade an asset, the gateway refuses the quote and the book waits at least a minute before asking again. The router covers Base and Robinhood Chain. Each quote still costs RPC credits, so a top-up asks only when it needs one:

1. **Low enough.** At least `TOPUP_TRIGGER_PCT` (80%) of the quoting inventory is gone, by the account's CeFi balance, whatever the position says. Checked every second, for free.
2. **Not too often.** At least `TOPUP_CHECK_SECS` (10) since this book's last quote, and room in the quote budget every book shares: `DEFI_QUOTES_PER_MIN` (30), changed live in **Quoter settings**. A 429 from the gateway stops every book's top-ups for a minute, doubling up to 10 minutes if it keeps happening.
3. **One quote,** for enough that only `TOPUP_TARGET_PCT` (30%) is gone, capped by `TOPUP_MAX_SIZE`, `TOPUP_MAX_LOSS` and the free USDC. That USDC is set aside from every book until a balance read shows it spent, because the gateway may take it from CeFi to pay.
4. **Buy only if the ask that pays for it is within the premium.** Otherwise the quote is never executed, which costs nothing.
5. **Settle and allocate.** It follows the DeFi order until it settles on chain and counts it as a fill on the book: the position, the PnL and the trade journal, where it shows as kind `defi top-up` with liquidity `DEFI`. A top-up refills inventory rather than taking a view on fair value, so the journal measures it against the CeFi best ask it was bought under (Fair reads `ASK`): its edge is what it saved over buying on the CeFi book, negative if DeFi was dearer. Bought with no CeFi ask showing, it's left unmeasured. It gets no mark-outs and stays out of every edge and mark-out average; the Trades summary shows what top-ups saved, after their fee, as **Top-up saved**. Its price is the venue's before the fee, and the gateway's fee goes on the trade and into the book's fees, as an exchange fee does. Then it allocates what it bought to CeFi, follows the allocation, and reads balances at once so the asks can use it.

**Buying on CeFi instead.** With `TOPUP_BOOK=true` (**Also top up on CeFi**, off by default), each check also prices the same amount from other people's asks on the exchange's book, taker fee included, and buys wherever it's cheaper ([quoter/topup_cefi.go](quoter/topup_cefi.go)):

- **CeFi wins only with the whole amount for less** than the DeFi quote. A small cheap ask isn't worth throwing the quote away for.
- **When DeFi can't sell** (too dear, no quote left in the budget, the quote failed, not listed, no DeFi venue), it buys what CeFi has.
- **The same limit applies to every ask it takes:** the ask that pays for it, with the taker fee, the maker fee and the refill profit, must be within `TOPUP_MAX_PREMIUM_BPS`. The ladder's asks are then held to what the refill cost.
- **It never reaches our own asks.** It buys only below the lowest of them.

It goes out as an IOC, so there's no allocation to wait for. In the journal it's kind `cefi top-up`, measured against the DeFi price it beat (Fair reads `DEFI`), or left unmeasured when there was none. Like a DeFi top-up it stays out of the edge and mark-out averages and counts in **Top-up saved**. The catch is that it pays the spread to resell on the same book: its asks sit above the ones it bought, and may wait for the price to come to them.

One top-up runs at a time per book. A stage that fails stops there and says why in the book's events: after a failed allocation the asset is in the wallet, and the console's Balances panel allocates it. CeFi still looks empty until then, so the book buys no more until the asset arrives or you press **Check now**. A top-up in progress isn't followed across a restart, but it holds back further buying the same way; check the Balances panel after stopping the quoter mid top-up. The Quoter screen shows each book's top-up (how much inventory is gone against the trigger, the price the asks are held to, the last quote and what it decided). The DeFi orders, with transaction links, are in the console's Orders and Fills. The Activity bar shows the DeFi quotes used.

Live, top-ups use the gateway with the same API key, which needs a wallet. In paper mode they run against a simulated DeFi venue priced at the reference moved by `PAPER_DEFI_GAP_BPS`. Set a book's quoting inventory above what the paper account holds to watch one; `PAPER_DEFI_GAP_BPS=100` makes DeFi too dear to buy.

### DeFi arb: trading a CeFi quote that's away from DeFi

Sometimes someone's CeFi quote sits well away from what the asset trades at on DeFi, often a stuck order. The arb trades it from what the book holds on CeFi and trades the same amount back on DeFi the other way, then allocates what DeFi paid out to CeFi ([quoter/arb.go](quoter/arb.go)). It works both ways, each side named by its CeFi leg:

- **Sell:** a CeFi bid over DeFi. An IOC sells into the bid, DeFi buys the base back, and the base is allocated to CeFi.
- **Buy:** a CeFi ask under DeFi. An IOC buys the ask, DeFi sells the same base (the gateway frees it from the CeFi allocation to pay), and the USDC it gets is allocated to CeFi.

The position ends where it started, so the max position change doesn't hold it back the way it holds back takeout. Off by default; turn on **DeFi arb** in a book's parameters (`ARB=true` for new books). It asks for a DeFi quote as sparingly as a top-up, on its own edge (`ARB_MIN_EDGE_BPS`) and its own check interval (`ARB_CHECK_SECS`), and shares the quote budget and the top-up's one-at-a-time slot. The two sides share the threshold and settings, and each keeps its own linger clock; when both qualify, the one that has stood the linger goes first, the sell side if both have:

1. **A free pre-check.** The CeFi best bid sits over the reference, or the best ask under it, by at least `ARB_MIN_EDGE_BPS` (30) plus the CeFi taker fee plus the DeFi fee, as this book's last DeFi quote charged (nothing until one has). The fees are added to the edge, so the edge is what's kept.
2. **The quote lingers.** It has stayed at one price over that threshold for `ARB_LINGER_SECS` (10). A quote that flickers would be gone before the DeFi quote comes back.
3. **Not too often.** `ARB_CHECK_SECS` (10) since this book's last arb quote, and room in `DEFI_QUOTES_PER_MIN`. A top-up's quotes don't hold it back, and its quotes don't hold back a top-up; the budget is what keeps the two together under the gateway's rate limit.
4. **One quote.** A sell is sized at the least of the bid's size (our own orders there aside), `ARB_MAX_USD` (100) of the base asset, the base on CeFi (free, or held by this book's own asks) and the USDC free to buy back with; it spends that much at the reference plus the DeFi fee and 10 bps more, so it buys back at least what the IOC sells, and the book ends a hair long rather than a size step short. A buy is sized at the least of the ask's size, `ARB_MAX_USD`, the USDC free on CeFi to pay the ask and its fee, and the base free on CeFi for the DeFi sale to draw on; the DeFi quote sells exactly that much. If a sell needs base the book's asks hold (a bid one tick under our ask is just when they hold it all), it takes the book's asks down, and the ladder leaves them down until the IOC goes out: as soon as the cancels free the base, or after 5 seconds with what came free. If the bid leaves meanwhile it doesn't trade, and the asks go back up.
5. **CeFi first.** If the DeFi price clears the CeFi price by `ARB_MIN_EDGE_BPS` after both fees, an IOC takes the CeFi quote. CeFi is the leg that can vanish; a DeFi quote holds for a minute.
6. **Undo what traded.** If the IOC filled nearly all of it (95%), the DeFi quote is executed as it is. Otherwise a fresh quote is asked for what it did fill. If the CeFi quote was gone, nothing more happens and the DeFi quote is never executed. If the fresh quote has no edge, the book is left short (or long) and says so in its events; a top-up or the ladder can bring it back.
7. **Settle and allocate,** as a top-up does: the base after a DeFi buy, the USD stablecoin after a DeFi sale. A sale pays out in USDC where the base's chain has it, or else in the chain's one USD stablecoin (USDG on Robinhood Chain), and allocating that bridges it back to USDC. A chain with several USD stablecoins and no USDC fails the allocation rather than guess. The proceeds can need a bridge to reach CeFi: the gateway then creates the allocation as `funding`, with payloads to sign within 3 minutes, and the quoter signs them with the API key at once (`POST /custody/allocations/{id}/execute`). Until the DeFi leg is in, profit takes wait, so they don't close the position the arb is about to close. The journal shows the CeFi leg as kind `arb sell` or `arb buy`, measured against fair value like any take, and the DeFi leg as `arb defi buy` or `arb defi sell`, measured against the CeFi price it undoes and kept out of the averages.

   An allocation the exchange rejects is tried once more a minute later. The exchange refuses a deposit that would leave CeFi's balance above what custody has allocated, and CeFi's balance moves with every fill while custody catches up only as trades settle, so a deposit made in that gap can be refused though nothing is wrong. A second rejection is final: the event says the asset is in the wallet, to allocate from the console's Balances panel.

**Check now** on the Top-up or DeFi arb card (`POST /api/books/{symbol}/check-now/topup` or `/check-now/arb`) asks for a DeFi quote on the book's next step without waiting for the arb's free pre-check and linger, or the check interval. The quote still decides: it trades only if the DeFi price pays after fees, the same as any check, and the card's Last quote and the events say what came of it. The arb takes whichever side it can size that sits further past the reference. A top-up still needs inventory down to its trigger, since that's what sizes it. When it can't ask now (the feature off, the book stopped, something in progress, nothing to size, or no DeFi quote left in the budget) the request is refused with the reason.

The reference guard still applies: a quote past `REF_GUARD_BPS` stops the book, and the arb with it, since a quote that far from the reference more likely means the reference is wrong. The Quoter screen shows each book's arb next to its top-up: the bid over and the ask under the reference against the threshold, how long the nearer one has stood, what it would trade, its last quote and a DeFi leg under way. The console's Quoting table has a DeFi arb column for every book. The trades themselves are in Trades, and each step is in the book's events.

To watch one in paper mode, `PAPER_STUCK_BID_BPS=80` parks a bid 80 bps over the reference on every paper book, and `PAPER_STUCK_ASK_BPS=80` an ask 80 bps under it, each worth `PAPER_STUCK_USD` (200). They are placed at the book's first tick and never move, like a real stuck order, until they have been traded down under $1. Set `ARB_LINGER_SECS` low to see one sooner.

### Trades and edge retention

Every fill goes in a journal ([quoter/journal.go](quoter/journal.go)) with its **edge at fill**: how far the price was from fair value (the reference mid) in your favor, in bps. The same measure is taken again 30 seconds and 5 minutes later; those are the **mark-outs**. A maker is filled exactly when the market moves through its quote, so the mid often keeps going. A fill with +10 bps of edge that marks out at −5 bps was a loser, however good it looked when it happened. That's adverse selection, and it's what the spread has to pay for. **Kept** is the mark-out over the edge at fill: 100% means the edge held, and below 0 means the market took all of it and more. It's left blank when the edge at fill is under 1 bps, where the ratio means nothing. A fill that came in while the book had no reference price has no edge to measure; it shows — and is left out of the averages.

**Fees.** The drop copy doesn't say what a fill cost. So while any fill from the last hour has no fee yet, the quoter reads the account's fills (`GET /orders/trade`, on the balance cadence) and charges each of its fills its order's `trade_fee_bps` on the fill's own notional. The fee goes on the trade, with whether it was a maker or taker fill, and into the book's position, where it's counted against the PnL. Realized and open PnL are before fees, so the Quoter screen shows them and the fees side by side, and the PnL after fees. A fill that can't be tied to an exchange order, or whose fee doesn't turn up within the hour, is left without one. A DeFi top-up's fee is known from its quote, so it's on the trade from the start.

The Quoter screen's Trades view shows every fill with its mark-outs and fee, and a summary per book and across all books, weighted by notional. Watch it when you change the spread: a wider spread earns more edge at fill, and the mark-outs show how much of it survives. The journal is saved in the state file, so it survives a restart.

### Following orders: the drop copy

`DROPCOPY` on the CeFi WebSocket sends the full state of one of your orders every time it changes. The quoter treats it as the only source of truth:

- **Requests are recorded before they're sent.** The drop copy for a request can arrive before the request's own HTTP response, so state set after the call can overwrite an answer that already came in ([quoter/orders.go](quoter/orders.go)).
- **One request per order in flight.** While an order waits for an answer, nothing else is sent for it. In a fast market that costs one round trip of reaction time. In exchange, there is never any doubt about which answer belongs to which request.
- **A fill is growth in `executed_qty`**, not the `trade_qty` field, so a repeated message can't count a fill twice.
- **Nothing is polled that the WebSocket already sends.** Orders are read over REST only on start-up, after the drop copy reconnects, and if a request goes 5 seconds without an answer. Balances are the exception, because the WebSocket has no balance channel: they're read every 10 seconds, preferably while nothing is in flight, and fills are debited locally in between.

The budget for each side is the free balance plus what the book's own orders already hold, because a modify reuses its order's hold. Bids keep 0.5% of the quote back as headroom for fee holds.

### Reference prices

Each book's fair value is a **blend**: a weighted average of one or more sources, each lined up with a multiplier ([reference/blend.go](reference/blend.go)). A new book starts from its listing's default:

| Book | Default reference | Example |
| --- | --- | --- |
| Crypto | Coinbase Exchange's ticker for the base asset in USD | BTC-USDC prices off `BTC-USD` |
| Tokenized stock | Hyperliquid's perp on the stock, on its `xyz` equities dex | GOOGLC-USDC (Alphabet) prices off `hyperliquid:xyz:GOOGL` |

Coinbase Exchange lists no stocks, so a stock book can't use the crypto default. The quoter asks the public asset catalog (`GET /v1/gateway/assets?asset_class=stock`, no key) which listings are tokenized stocks, then takes the ticker from the issuer's naming rule. The issuer is the catalog's `issuer` field, or the end of the listing's slug when that's missing. Coinbase tokenized stocks drop a trailing C (GOOGLC to GOOGL, ANTC to ANT). Robinhood tokens are the ticker itself (NVDA, SPY). A stock from any other issuer has no default; name its reference when you add it. The ticker is only a guess at what other venues call the stock: a source is suggested only where a venue lists it, so a stock no venue lists gets no suggestion. SPY and QQQ have no perp of their own, but Hyperliquid lists 24/7 perps on the indexes they hold, `xyz:SP500` and `xyz:XYZ100`, far deeper than Kraken's thin SPYx/USD and QQQx/USD. Each is suggested beside the Kraken token, with a multiplier measured when it's suggested: the token's mid on Kraken over Hyperliquid's oracle price for the index, to four figures (about 0.1000 for SPY and 0.02438 for QQQ). A perp on the index isn't the ETF, so the ratio moves: it steps at each ex-dividend date and creeps with the fund's fees, and the perp carries a funding premium. So the index perps are suggested with **auto** on: the quoter keeps the multiplier lined up with the other sources by itself. Each reprice moves it a little of the way, with a one-hour time constant, so most of a lasting gap (a dividend, the fund's fees, a shift in the funding premium) is taken up within a few hours and a brief one barely shows. It learns only from sources without auto, and only while at least one of them is in the price: when Kraken's token goes quiet at the weekend, the multiplier holds and the perp carries the price on its own. It never chases a source beyond the max deviation, which is a bad price or a corporate action and still needs a person. Each 10 bps it moves is logged in the book's events, and the books file is rewritten with it every 30 seconds. Any source can be set to auto in the reference editor, under its multiplier; it suits one that prices something related but not the same.

Why Hyperliquid: real-time quotes on the stock itself need an account or come 15 minutes late. Hyperliquid's equity perps are keyless, pushed every block, open 24/7 and deep. The cost is that a perp's mid carries its funding premium, usually a few bps, which this quoter doesn't remove.

#### Several sources

One source is a single point of failure, and a thin one is easy to push around: whoever moves it moves your quotes. A blend checks every source against the others. Sources, all keyless and streamed:

| Source | Name | Quotes |
| --- | --- | --- |
| Coinbase Exchange | `BTC-USD` | crypto spot |
| Hyperliquid, any dex | `hyperliquid:BTC`, `hyperliquid:xyz:GOOGL`, `hyperliquid:io:NVDA` | perps on crypto and, on the HIP-3 dexes, on stocks |
| Kraken | `kraken:BTC/USD`, `kraken:GOOGLx/USD` | crypto spot, and xStocks (Backed's tokenized stocks) |

The quoter suggests every source it finds for a book's underlying (`GET /api/references/{symbol}/suggest`). A Kraken pair that's post-only (orders rest, nothing matches, so the price is only indicative) is suggested at weight 0. How the blend works:

- **Weights.** *Fixed* uses each source's weight as set; *by depth* multiplies it by the dollars shown at the source's touch, so a deeper market counts for more. Weight 0 **watches** a source: it's shown and checked, but doesn't move the price.
- **Outliers are left out.** Each source is measured against the median of the others (with two, against the other one). One further than the **max deviation** (100 bps by default) drops out of the price until it comes back, and the book's event feed says so. If the sources can't agree at all, or every one is stale, the book stops quoting rather than guess.
- **Stale sources drop out** after `REF_STALE_MS` of silence, or a minute with no price change (a closed market's last price, repeated).

#### Multipliers and corporate actions

Every source quotes something slightly different. A perp tracks the share price. A tokenized stock is one token, and an issuer may define that as more or less than one share: after a split some issuers change the shares per token rather than the number of tokens, and some pay dividends as more shares per token. Providers apply these on different days, or not at all. So:

- each source's **multiplier** turns its price into the price of one share (1 unless it quotes something else; a token worth 1/10 of a share has 10);
- the book's **token multiplier** turns the price of a share into the price of one token of the book you quote.

**Robinhood tokens say what theirs is.** Their contracts follow [ERC-8056](https://eips.ethereum.org/EIPS/eip-8056): a dividend is reinvested, and a split applied, by raising `uiMultiplier()`, the shares one token stands for. On December 22, 2026 a SPY token was worth 1.003985 shares, so a book taking it for one share priced it 40 bps too low. With **auto** on (`"autoTokenMultiplier": true`), a book follows the contract ([quoter/tokenmult.go](quoter/tokenmult.go)):

- It's read once a minute from `ROBINHOOD_RPC_URL`, all books in one request, and a change the contract has scheduled takes effect at its time. Each change goes in the book's events.
- A book still on a multiplier of 1 follows it unless you turn auto off, including books saved before this existed. One you set to something else is left alone, with a warning when the contract disagrees.
- The book doesn't quote until the multiplier has been read once. After that it keeps the last one if reads fail, across restarts too, and warns once it's 10 minutes old.
- A change of more than 5% is a split rather than a dividend, and the sources may not reflect it yet, so the book stops pricing. Check the sources, then save the book's reference to accept it.

Coinbase's tokens and crypto are unaffected.

A multiplier that should be set but isn't shows up as a source sitting a fixed ratio from the others, so the blend looks for exactly that. A ratio near a split ratio (2, 3, 4, 10, 1/2, …) is flagged as a **likely split**. Anything else out of line is flagged as a **likely multiplier**. Each flag comes with the multiplier that would line the source up. A smaller gap that's held (25 bps or more) is noted as **drift**: normal for a perp's funding premium, but if it lasts for days it's more likely dividends accruing in a token's multiplier.

The **reference guard** (`REF_GUARD_BPS`, 500 by default) catches what the sources can't: the book you're quoting into trading far through the blend. That covers a bid well above it or an ask well below, as when your token takes a split or multiplier your sources haven't. Someone crossing that far is more likely right about the price than handing out money, so the book stops quoting until the gap closes or you fix the reference.

The exchange runs a check of its own: it refuses orders more than a set percentage (5% today) from its own reference price for the book, with "Order outside book price bands". When your reference and the exchange's disagree by more than that, as when a stock gaps pre-market and the exchange's price hasn't caught up, every order on one side is refused and the quoter keeps sending them. Set the **band reject limit** (`BAND_REJECT_LIMIT`) to stop the book after that many band rejects within a minute; it pulls the book's quotes and stays stopped until you start it again.

#### Setting one up

On the Quoter screen, **Add…** opens the reference editor, filled with the suggested sources. **Edit…** on a book's Reference sources card opens the same editor. It previews every change against live prices before anything is saved, showing:
- each source's bid and ask and its adjusted price;
- its spread and depth, and its gap to the others;
- its share of the blend, and any corporate-action flag, with a button that applies the suggested multiplier.

Under the sources it shows the blended price per share, times the token multiplier, giving fair value. For a book that's already added, it also shows the book's own mid on True Markets, with the token multiplier that would line them up.

The same works over the API:

```bash
curl http://127.0.0.1:4860/api/references/GOOGLC-USDC/suggest
curl -X POST http://127.0.0.1:4860/api/references/GOOGLC-USDC/preview -d '{"sources": [
  {"ref": "hyperliquid:xyz:GOOGL", "weight": 2}, {"ref": "kraken:GOOGLx/USD", "weight": 1}]}'
curl -X PUT http://127.0.0.1:4860/api/books/GOOGLC-USDC/reference -d '{"sources": [...], "weighting": "depth",
  "maxDeviationBps": 100, "tokenMultiplier": "1"}'
```

Every source is checked with its provider before it's used, so a typo is refused instead of leaving the book with no price. Sources you preview stay subscribed until the quoter restarts.

### Many books, one balance

Run two separate quoters on BTC-USDC and ETH-USDC and each reads the account's 10,000 USDC, sizes its bids against all of it, and sends. The exchange takes whichever orders arrive first and rejects the rest for insufficient balance. Each quoter learns about the other's orders only at its next balance read, by which time it has already sent more. That is the race this design removes.

One process runs every book, and every book draws on one [`Ledger`](quoter/ledger.go):

```
free = spendable - foreign holds - our holds now
```

- **spendable** is the last `GET /balances`, less transfer holds and anything leaving at settlement, less what fills have spent since. One read serves every book.
- **foreign holds** are whatever the exchange held at that read that wasn't ours: orders you placed from the console, or another program on the same account. They count until a read shows them gone.
- **our holds** are summed live from every book's orders. When a cancel is confirmed its funds are free for any book at once, not at the next read.

The exchange's balance read can trail its own order checks: just after a fill, a read can still count what the fill sold, while an order for those funds is already refused. Each fresh read then hands the same funds out again, and the same order is refused every couple of seconds until the read catches up. So after a rejection for insufficient balance, the ledger holds back whatever it counts as free on that asset (`Ledger.HoldBack`). It stays held back until a read shows the account's settled balance has moved, or for a minute at most. Funds that orders release in the meantime are free as usual, and a completed allocation from a top-up or an arb lifts it at once, since what came from DeFi is known to be there. The Quoter screen's balances show the amount as `heldBack`.

Before a book sends a new order or a modify, it calls `Ledger.Reserve`. That hands the book the free balance (within the book's allocation) under one lock, and the book registers its order before the lock is released. The next book to ask already sees that money as held. If another book took some of it since this cycle's ladder was built, the order goes out smaller, or waits for the next cycle. It is never sent only to be rejected.

`maxQuoteAlloc` and `maxBaseAlloc` divide a shared asset between books. Without them, whichever book asks first can take all of it, and the Quoter screen warns when two running books share an asset and one has no allocation. `TestBooksShareOneBalance` in [quoter/engine_test.go](quoter/engine_test.go) runs two books against a fake exchange that rejects any overspend, with barely enough USDC for one ladder. It passes with no rejections, and fails when the reservation is taken out.

### Restarts: the state file

Each book's position, average cost, PnL, fees, volume, activity counts and recent events carry across restarts, and so does the trade journal. They live in a state file, one per environment: `state.production.json`, `state.uat.json` or `state.paper.json` (`QUOTER_STATE_FILE` to put it elsewhere). The quoter writes it every two seconds when something changed, and once more on shutdown, in one step so a crash never leaves half a file. Settings stay in `books.json`. The state is about what happened; the books file is about what you want.

- **The position counts from a point you choose.** Each book's Position card says since when: its first start, or the last time you reset its PnL (**Adjust → Reset** on the card, `POST /api/books/{symbol}/reset`). With no quoting inventory set, the max position change is measured from the position's last reset. A reset can take any of three parts, with `?parts=` a comma-separated list (all three when it's left out):
  - `position` forgets what the book counts as bought or sold, and its cost. Realized PnL, fees, volume and counts stay.
  - `pnl` starts realized PnL, fees and volume from zero, and "since" from now. The position keeps its cost, so its open PnL carries on.
  - `activity` starts the request, fill, take and reject counts from zero.

  None of them trades anything, changes a balance, or touches the trade journal.
- **Orders you place by hand can join a book's position.** The quoter only counts its own orders. An order you trade yourself on the same account moves the balance but not the book's position, so a book that was short stays short after you buy it back, keeps skewing to buy, and never sees what the buy cost. **Adjust → Add fills placed by hand** on the Position card lists your fills on that book since its position started counting, less any the quoter already counts. Adding them counts them like the quoter's own fills: the position and its cost move, the open PnL shows what they made against the reference, and selling them off realizes it. They show in the trade journal as `manual`, with their fee, outside the edge and mark-out averages, and a fill can't be added twice. Over the API: `POST /api/books/{symbol}/fills` with `{"fills": [{"id", "orderId", "side", "price", "qty", "feeBps", "liquidity", "time"}]}`, the fills as the account lists them; `?dryRun=1` says which it would add, and why it would skip the rest, without adding any.
- **A crash doesn't lose fills.** A clean shutdown pulls every quote first, so nothing can fill while the quoter is down. A crash (or `kill -9`) can leave quotes resting, and they can keep filling until the next start cancels them. The state lists what each book had resting and how much of each order had filled. On the next start, after those orders are canceled, the quoter reads the exchange's recent order history. Whatever filled since the save goes into the position, priced at the order's last price (what a resting post-only order trades at). The log, the event feed and the trade journal mark these fills as filled while the quoter was down. They're left out of the edge averages, since there was no fair value at the time to measure them against.
- **Mark-outs that came due while it was down stay empty.** The price at that moment is gone, and marking late would be wrong. Ones still to come are taken as usual.
- **Each book waits for its reference sources.** They connect one at a time and rarely agree to the bps, so for the first 10 seconds a book with a blend waits for every weighted source to report before it prices off the ones that have. Quoting around the first source alone gets picked off as the rest arrive.
- **Paper mode carries its account too.** `state.paper.json` keeps the paper balances, so restored positions still match them. `PAPER_BALANCES` only sets the balances the first time. Paper fills pay `PAPER_MAKER_FEE_BPS` or `PAPER_TAKER_FEE_BPS` (0 by default, like the published CeFi schedule) out of the USDC balance.
- **It belongs to one account.** A state file from another client is refused at start, rather than overwritten. Books start stopped, as always, unless `QUOTER_AUTOSTART` is on.

To start everything from zero, stop the quoter and delete the state file.

### When it stops quoting

The state on the Quoter screen always says why. A book pulls its quotes when you stop it, when the drop copy or market data disconnects (it would be quoting blind), when the reference feed has said nothing about its product for `REF_STALE_MS`, or when its price hasn't changed for a minute. Coinbase's ticker only publishes on trades and Hyperliquid's bbo only when the touch moves, so a quiet market's price can be seconds old while its feed is healthy; each source's per-product heartbeat is what counts as alive. It holds its quotes, without adding to them, while it waits for balances, reads its orders back after a reconnect, or waits out a [rate-limit pause](#staying-under-the-rate-limit).

## Settings

Everything goes in `.env`; [.env.example](.env.example) lists all of it with comments. The strategy settings below are what a newly added book starts with. Each book then has its own copy, changed live on the Quoter screen or with `PATCH /api/books/{symbol}/params`, and saved in `books.json`:

| Setting | Default | What it does |
| --- | --- | --- |
| `SPREAD_BPS` | 10 | First level's distance from the mid, each side |
| `LEVELS` | 3 | Orders per side |
| `LEVEL_SPREAD_MULT` | 1.5 | Each level out is this many times the previous spread |
| `SIZE_UNIT` | quote | What the sizes below are in: `quote` (USDC, converted to the base asset at the reference price every cycle) or `base` (each book's base asset) |
| `QUOTE_SIZE` | 10 | First level's size, in `SIZE_UNIT`. It has to cover at least one lot (the exchange's quantity step) and $1: on BTC near $60,000 one lot is 0.0001, about $6 |
| `LEVEL_SIZE_MULT` | 1 | Each level out is this many times the previous size |
| `MODIFY_THRESHOLD_BPS` | 2 | Leave an order alone until its target moves this far. Keep it under the spread |
| `MAX_POSITION` | 100 | **Max position change**: how much a book may hold over its quoting inventory before the bids stop, in `SIZE_UNIT`. With no quoting inventory set, how far it may move your holdings either way from where it started counting (bought minus sold), and a side stops at the limit. 0 is no limit |
| `MIN_INVENTORY` | 0 | **Always keep**: base asset the quoter never offers or sells, in `SIZE_UNIT` |
| `QUOTE_RESERVE` | 0 | **Always keep in USDC**: USDC no book may touch, across every book. Changed live in **Quoter settings** |
| `SKEW_BPS` | 5 | Mid shift toward the inventory the book should have, at the limit either way |
| `MAX_QUOTE_ALLOC` | 0 | Most quote this book's bids may hold (USDC, so already dollars); 0 means any free balance. Set one per book when books share a quote asset |
| `MAX_BASE_ALLOC` | 0 | Most of the base asset this book's asks may hold, in `SIZE_UNIT`; 0 means any free balance |
| `REF_STALE_MS` | 3000 | Leave a reference source out after this long silent; pull quotes when every source is |
| `REF_GUARD_BPS` | 500 | **Reference guard**: stop quoting while other people's orders on the book sit this far past the reference (a bid this far above it, an ask this far below). 0 turns it off |
| `ROBINHOOD_RPC_URL` | Robinhood Chain's public endpoint | Where Robinhood tokens' share multipliers are read from (see "Multipliers and corporate actions"). `off` doesn't read them, and token multipliers stay as set |
| `BAND_REJECT_LIMIT` | 0 | **Band reject limit**: stop the book and pull its quotes after this many orders are rejected for the exchange's price band within a minute. 0 turns it off |
| `MIN_REQUOTE_MS` | 100 | Smallest gap between rounds of order changes |
| `PROFIT_TAKER` | true | Cross to close inventory when the book pays at least the (scaled) take edge, never below cost |
| `TAKEOUT` | false | Cross to build inventory when the book sits at least `TAKE_EDGE_BPS` past fair value |
| `TAKE_EDGE_BPS` | 25 | Net edge over the skewed mid, after the taker fee, a take needs |
| `TAKE_FLATTEN_FLOOR_BPS` | 2 | The least edge a profit take accepts, reached at the max position change |
| `TAKE_MAX_SIZE` | 20 | Largest single take, in `SIZE_UNIT` |
| `TAKE_COOL_DOWN_MS` | 3000 | Least time between two takes on a book |
| `OVERRIDE_FEES` | false | Price with the fee parameters below instead of the account's rates from the exchange |
| `MAKER_FEE_BPS` | 0 | Maker fee, until the exchange's is read or when overriding. Every level's spread is counted after it |
| `TAKER_FEE_BPS` | 0 | Taker fee, likewise. Every take edge is counted after it |
| `SETTER_FEE_BPS` | 0 | Setter fee, likewise. Negative is a rebate, which lets the first level sit tighter to set the best price |
| `TOPUP` | false | Buy more of the base asset on DeFi when CeFi is low on it or out of it ([Top-up](#top-up-refilling-inventory)) |
| `TOPUP_BOOK` | false | Price each top-up from the CeFi asks too, and buy wherever it's cheaper |
| `TOPUP_INVENTORY` | 0 | **Quoting inventory**: how much of the base asset a book should have to quote with, over `MIN_INVENTORY`, in `SIZE_UNIT`. 0 measures it from where it started, and tops up nothing |
| `TOPUP_MAX_LOSS` | 5 | **Max top-up loss a day**, in dollars: top-ups may take a book's realized PnL over 24 hours no lower than this loss. 0 is no limit |
| `TOPUP_TRIGGER_PCT` | 80 | Top up once this % of the quoting inventory is gone |
| `TOPUP_TARGET_PCT` | 30 | Buy until only this % is gone |
| `TOPUP_MIN_PROFIT_BPS` | 20 | How far over the DeFi replacement cost the asks sit, after fees, from the target down |
| `TOPUP_MAX_PREMIUM_BPS` | 50 | Don't buy when the ask that pays for it would sit further than this over the reference |
| `TOPUP_CHECK_SECS` | 10 | Least time between two top-up DeFi quotes for a book (at least 2 while top-ups are on) |
| `TOPUP_MAX_SIZE` | 0 | Largest single top-up, in `SIZE_UNIT`; 0 means only the target limits it |
| `ARB` | false | Sell into a CeFi bid over the DeFi price and buy it back on DeFi ([DeFi arb](#defi-arb-selling-into-a-cefi-bid-over-defi)) |
| `ARB_MAX_USD` | 100 | Most one arb trades, in the quote currency |
| `ARB_MIN_EDGE_BPS` | 30 | Least edge an arb keeps after the CeFi taker fee and the DeFi fee |
| `ARB_CHECK_SECS` | 10 | Least time between two arb DeFi quotes for a book (at least 2 while the arb is on). Books saved before it existed keep their `topUpCheckSecs` |
| `ARB_LINGER_SECS` | 10 | How long a bid or ask must stand at one price past the threshold before a DeFi quote; 0 asks at once |

Sizes in USDC are the easy default: one set of numbers works on any book, from BTC to a $270 tokenized stock, and a $10 level stays $10 as the price moves. The exchange still sizes orders in the base asset, so each level is rounded down to the book's lot: $2.18 of GOOGLC at $272 is 0.008, which the 0.001 lot leaves as 0.007 ($1.91). Each book has its own **Sizes in** switch at the top of its parameters on the Quoter screen; flipping it converts that book's sizes at the current reference price. Books saved before this setting existed keep their sizes in the base asset.

Position and PnL count each book's fills at average cost, from the book's first start or its last reset, across restarts ([the state file](#restarts-the-state-file)). The position is the change in your holdings, not the holdings themselves, and with no quoting inventory set the max position change bounds it on each side.

Each book also shows its **buy and sell VWAPs**: the average price it bought at and sold at, after the fees known so far, with top-ups counted as buys. They make up the same PnL: the matched quantity × (sell VWAP − buy VWAP), plus the open rest marked to the reference. There's one pair since the last PnL reset, where what was still held counts at its cost, and one for the last 24 hours, taken from the trade journal (its last 5,000 trades across all books) and never from before the reset. In a rally the first can show buys above sells for a long time, because old sales stay in it; the 24-hour pair shows how the book is doing now. They're only shown: quotes don't lean on them, since the market doesn't care what a book paid. A state file from before these were kept has them rebuilt from the journal; if that no longer holds every fill, the first pair counts from when that file was saved, with what was held then at its average cost. The PnL still counts from its own start, so until the book's PnL is next reset the pair explains only what was made since.

`books.json` (`QUOTER_BOOKS_FILE`) can also be written by hand. A setting a book leaves out comes from `.env`:

```json
{
  "books": {
    "BTC-USDC": { "params": { "sizeUnit": "quote", "quoteSize": "20", "maxPosition": "500", "maxQuoteAlloc": "4000" } },
    "ETH-USDC": { "reference": "ETH-USD", "params": { "sizeUnit": "base", "quoteSize": "0.005", "maxQuoteAlloc": "4000" } },
    "GOOGLC-USDC": { "blend": { "sources": [
      { "ref": "hyperliquid:xyz:GOOGL", "weight": 2 },
      { "ref": "kraken:GOOGLx/USD", "weight": 1, "multiplier": "1" }
    ], "tokenMultiplier": "1" } }
  }
}
```

A book with neither `reference` nor `blend` uses its listing's default; `reference` is a blend of that one source.

## Management API

```bash
curl http://127.0.0.1:4860/api/status                    # every book, totals, shared balances, connections, books on offer
curl http://127.0.0.1:4860/api/trades?limit=100          # fills this run, newest first, with edge at fill and mark-outs
curl -X POST http://127.0.0.1:4860/api/books -d '{"symbol": "ETH-USDC"}'   # add a book, stopped ("reference" optional)
curl http://127.0.0.1:4860/api/books/ETH-USDC            # one book: ladder, orders, position, events, reference sources
curl http://127.0.0.1:4860/api/references/ETH-USDC/suggest   # reference sources found for the book
curl -X POST http://127.0.0.1:4860/api/references/ETH-USDC/preview -d '{"sources": [...]}'   # a blend on live prices, not saved
curl -X PUT http://127.0.0.1:4860/api/books/ETH-USDC/reference -d '{"sources": [...]}'      # change the book's blend
curl http://127.0.0.1:4860/api/books/ETH-USDC/params     # its settings, and a schema describing each one
curl -X PATCH http://127.0.0.1:4860/api/books/ETH-USDC/params -d '{"spreadBps": 15, "levels": 2}'
curl -X POST http://127.0.0.1:4860/api/books/ETH-USDC/start
curl -X POST http://127.0.0.1:4860/api/books/ETH-USDC/stop   # stop one book and pull its quotes
curl -X DELETE http://127.0.0.1:4860/api/books/ETH-USDC  # remove a stopped book with nothing resting
curl -X POST http://127.0.0.1:4860/api/start             # start every book
curl -X POST http://127.0.0.1:4860/api/stop              # stop every book and pull every quote
```

With `ADMIN_TOKEN` set, add `-H "Authorization: Bearer $ADMIN_TOKEN"`, and give the console the same value as `QUOTER_TOKEN`. The schema comes from the `param` tags on the `Params` struct ([quoter/params.go](quoter/params.go)). Add a field there and it shows up on the Quoter screen with no console change.

## Project structure

```
main.go            start-up: live or paper, feeds, management API, shutdown
config.go          .env and environment variables
books.go           books.json: the books to quote and their settings
tm/                True Markets: key file and ES256 signing, tokens, CeFi REST, CeFi WebSocket, the gateway's DeFi orders and allocations
fix/               a small FIX 5.0 SP2 order-entry session (no QuickFIX, no config files)
reference/         reference prices: Coinbase, Hyperliquid and Kraken feeds, and blends of them
  blend.go         weighted average, outliers, multipliers, corporate-action detection
quoter/
  desk.go          every book in the process: adds and removes them, routes feeds, reads balances
  ledger.go        the balances every book shares, and Reserve
  ladder.go        reference price -> target bids and asks
  taker.go         when to cross the spread: the profit taker and takeout
  topup.go         refilling the base asset from DeFi when it runs low
  defi.go          the DeFi venue (the gateway) and the DeFi quote budget every book shares
  plan.go          targets + resting orders -> creates, modifies, cancels, in a safe order
  orders.go        our orders, moved only by the drop copy
  engine.go        one book's loop, position, what to do when something is down
  transport.go     REST and FIX behind one interface
paper/             the simulated exchange for paper mode
admin/             the management API
```

## Tests

```bash
go test ./...
```

No test touches the network. The engine runs against a fake exchange that answers each request with the drop copy the real one would send, and the FIX session runs against a fake FIX server on localhost.

The profit taker and takeout came over too ([Taking](#taking-getting-unstuck)). Left out on purpose, because each is a strategy of its own and they obscure the core loop: the momentum taker, volatility- and imbalance-driven spreads, multi-maker scenarios and the terminal UI. Each would plug in as another input to `BuildLadder` or another kind of `Step`.
