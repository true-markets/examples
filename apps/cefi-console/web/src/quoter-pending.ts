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

// The Status labels of an order with a modify or cancel in flight, by the quoter's word or the
// exchange's: the Pending tab, and choices the Status filter always offers.
export const PENDING_LABELS: readonly string[] = ["MODIFY PENDING", "CANCEL PENDING"];
