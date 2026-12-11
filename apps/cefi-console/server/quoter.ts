// The connection to a running cefi-quoter's management API (apps/cefi-quoter). The console server
// calls it on the browser's behalf, so the quoter's admin token, like your API key, never reaches
// the browser. Set QUOTER_URL (and QUOTER_TOKEN if the quoter has ADMIN_TOKEN) to turn it on.

import { TmError } from "./tm/errors.ts";

export class QuoterClient {
  constructor(
    readonly url: string,
    private readonly token?: string,
  ) {}

  // Every book at a glance: shared balances and connections, one line per book, books on offer.
  status(): Promise<unknown> {
    return this.call("GET", "/api/status");
  }

  // Fills this run, newest first, with edge at fill and mark-outs.
  trades(limit = 500): Promise<unknown> {
    return this.call("GET", `/api/trades?limit=${Math.max(1, Math.min(5000, Math.floor(limit)))}`);
  }

  // Rejects and failed requests across every book, newest first.
  rejects(limit = 1000): Promise<unknown> {
    return this.call("GET", `/api/rejects?limit=${Math.max(1, Math.min(5000, Math.floor(limit)))}`);
  }

  book(symbol: string): Promise<unknown> {
    return this.call("GET", `/api/books/${encodeURIComponent(symbol)}`);
  }

  // Add a book: the listing's default reference, one named reference, or a blend of sources.
  addBook(symbol: string, reference?: string, blend?: unknown): Promise<unknown> {
    return this.call("POST", "/api/books", { symbol, reference: reference || undefined, blend });
  }

  // Change a book's reference blend: sources, weights, multipliers.
  setReference(symbol: string, blend: unknown): Promise<unknown> {
    return this.call("PUT", `/api/books/${encodeURIComponent(symbol)}/reference`, blend);
  }

  // The reference sources the quoter found for a book.
  suggestSources(symbol: string): Promise<unknown> {
    return this.call("GET", `/api/references/${encodeURIComponent(symbol)}/suggest`);
  }

  // A blend evaluated against live prices, without saving it.
  previewReference(symbol: string, blend: unknown): Promise<unknown> {
    return this.call("POST", `/api/references/${encodeURIComponent(symbol)}/preview`, blend);
  }

  removeBook(symbol: string): Promise<unknown> {
    return this.call("DELETE", `/api/books/${encodeURIComponent(symbol)}`);
  }

  params(symbol: string): Promise<unknown> {
    return this.call("GET", `/api/books/${encodeURIComponent(symbol)}/params`);
  }

  // The quoter-wide settings (rate limits) and their schema.
  settings(): Promise<unknown> {
    return this.call("GET", "/api/settings");
  }

  updateSettings(patch: Record<string, unknown>): Promise<unknown> {
    return this.call("PATCH", "/api/settings", patch);
  }

  updateParams(symbol: string, patch: Record<string, unknown>): Promise<unknown> {
    return this.call("PATCH", `/api/books/${encodeURIComponent(symbol)}/params`, patch);
  }

  // Start a book's position, PnL and activity counts from zero, or only the parts named
  // ("position,pnl,activity").
  resetPosition(symbol: string, parts?: string): Promise<unknown> {
    return this.call("POST", `/api/books/${encodeURIComponent(symbol)}/reset${parts ? `?parts=${encodeURIComponent(parts)}` : ""}`);
  }

  // Count fills of yours from outside the quoter in a book's position; a dry run says which it
  // would add, and changes nothing.
  addFills(symbol: string, fills: unknown[], dryRun: boolean): Promise<unknown> {
    return this.call("POST", `/api/books/${encodeURIComponent(symbol)}/fills${dryRun ? "?dryRun=1" : ""}`, { fills });
  }

  // Start one book's reject, error and rate-limit counts from zero, or every book's.
  resetRejects(symbol?: string): Promise<unknown> {
    return this.call("POST", symbol ? `/api/books/${encodeURIComponent(symbol)}/reset-rejects` : "/api/reset-rejects");
  }

  // Ask for a DeFi quote for a book's arb or top-up now, without the pre-check, the linger or the
  // check interval. The quote still decides whether it trades.
  checkDefiNow(symbol: string, what: "arb" | "topup"): Promise<unknown> {
    return this.call("POST", `/api/books/${encodeURIComponent(symbol)}/check-now/${what}`);
  }

  // Start or stop one book, or every book when symbol is left out.
  control(action: "start" | "stop", symbol?: string): Promise<unknown> {
    return this.call("POST", symbol ? `/api/books/${encodeURIComponent(symbol)}/${action}` : `/api/${action}`);
  }

  private async call(method: string, path: string, body?: unknown): Promise<unknown> {
    const headers: Record<string, string> = {};
    if (this.token) headers.authorization = `Bearer ${this.token}`;
    if (body !== undefined) headers["content-type"] = "application/json";
    let res: Response;
    try {
      res = await fetch(this.url + path, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: AbortSignal.timeout(path.startsWith("/api/references") || method === "PUT" || method === "POST" ? 20_000 : 5_000),
      });
    } catch (err) {
      throw new TmError(`the quoter at ${this.url} isn't answering (${(err as Error).message}). Is cefi-quoter running?`, 502);
    }
    const data = (await res.json().catch(() => ({}))) as { error?: string };
    // The quoter's own 400s (a bad parameter) pass through as they are, so the UI can show why.
    if (!res.ok) throw new TmError(data.error ?? `quoter ${method} ${path} failed (${res.status})`, res.status === 401 ? 502 : res.status);
    return data;
  }
}
