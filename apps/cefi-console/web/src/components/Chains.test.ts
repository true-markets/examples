import { describe, expect, it } from "vitest";
import { periodTiming } from "./Chains.tsx";

describe("periodTiming", () => {
  const open = Date.parse("2026-12-10T21:00:00Z");
  const p = { openTime: "2026-12-10T21:00:00Z", expiryTime: "2026-12-10T21:05:00Z" };
  it("counts down to the open, then to the expiry", () => {
    expect(periodTiming(p, open - 65_000)).toBe("opens in 1m 05s");
    expect(periodTiming(p, open - 9_000)).toBe("opens in 9s");
    expect(periodTiming(p, open)).toBe("expires in 5m 00s");
    expect(periodTiming(p, open + 299_000)).toBe("expires in 1s");
    expect(periodTiming(p, open + 300_000)).toBe("expired");
  });
});
