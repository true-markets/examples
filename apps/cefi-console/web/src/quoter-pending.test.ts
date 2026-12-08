import { describe, expect, it } from "vitest";
import type { QuoterDeskStatus, QuoterOrder } from "../../shared/api.ts";
import { quoterPending, slowCount } from "./quoter-pending.ts";

const order = (o: Partial<QuoterOrder>): QuoterOrder => ({ externalId: "x", side: "BUY", level: 0, price: "100", qty: "1", leaves: "1", executed: "0", status: "ACTIVE", ...o });
const desk = (quotes: QuoterOrder[]) => ({ books: [{ quotes }, {}] }) as unknown as QuoterDeskStatus;

describe("quoterPending", () => {
  it("keeps the quoter's in-flight modifies and cancels, by exchange order id", () => {
    const p = quoterPending(
      desk([
        order({ orderId: "1", status: "MODIFY_PENDING", pendingMs: 2400, pendingPrice: "101" }),
        order({ orderId: "2", status: "CANCEL_PENDING", pendingMs: 40 }),
        order({ orderId: "3", status: "ACTIVE" }),
        order({ status: "MODIFY_PENDING" }), // no exchange id yet: nothing in Orders to mark
      ]),
    );
    expect([...p.keys()]).toEqual(["1", "2"]);
    expect(p.get("1")).toEqual({ status: "MODIFY_PENDING", ms: 2400, price: "101" });
    expect(slowCount(p)).toBe(1);
  });

  it("is empty without a quoter", () => {
    expect(quoterPending(undefined).size).toBe(0);
  });
});
