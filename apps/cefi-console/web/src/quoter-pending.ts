import type { QuoterDeskStatus } from "../../shared/api.ts";

// A modify or cancel the quoter has sent and is still waiting on. The exchange only reports an
// order as MODIFY_PENDING for the moment it takes to apply one, so a replace the exchange refuses
// or never sees leaves the order ACTIVE there; this is the quoter's side of it.
export interface QuoterPending {
  status: "MODIFY_PENDING" | "CANCEL_PENDING";
  ms: number; // how long it has been waiting
  price?: string; // where a modify is moving the order
}

// A modify normally comes back in tens of milliseconds, so one still waiting after this is jammed.
// The quoter gives up and resyncs after 5 s, which clears the wait, so a jammed order shows
// pending again and again rather than one ever-growing wait.
export const SLOW_PENDING_MS = 1_000;

// The quoter's in-flight modifies and cancels, by exchange order id.
export function quoterPending(desk: QuoterDeskStatus | undefined): Map<string, QuoterPending> {
  const out = new Map<string, QuoterPending>();
  for (const book of desk?.books ?? []) {
    for (const o of book.quotes ?? []) {
      if (!o.orderId || (o.status !== "MODIFY_PENDING" && o.status !== "CANCEL_PENDING")) continue;
      out.set(o.orderId, { status: o.status, ms: o.pendingMs ?? 0, price: o.pendingPrice });
    }
  }
  return out;
}

export function slowCount(pending: Map<string, QuoterPending>): number {
  let n = 0;
  for (const p of pending.values()) if (p.ms >= SLOW_PENDING_MS) n++;
  return n;
}
