import type { QuoterParamSpec } from "../../shared/api.ts";

// The arithmetic behind the all-books parameter editor: set every book to a value, add to each
// book's own value, or scale it. Kept apart from the component so it can be tested.

export type BulkOp = "set" | "add" | "scale";

// The new value for one book, as the string the form holds, or an error. Integers round to whole
// numbers; everything else keeps up to 8 decimals, so 0.1 + 0.2 doesn't leak float noise.
export function applyOp(spec: QuoterParamSpec, op: BulkOp, current: string, raw: string): { value: string } | { error: string } {
  const v = raw.trim();
  if (!/^-?\d+(\.\d+)?$/.test(v)) return { error: "enter a number" };
  const x = Number(v);
  if (op === "scale" && !(x > 0)) return { error: "scale by more than 0" };
  const cur = Number(current);
  if (op !== "set" && !Number.isFinite(cur)) return { error: "no current value" };
  const n = op === "set" ? x : op === "add" ? cur + x : cur * x;
  return { value: formatParam(spec, n) };
}

export function formatParam(spec: QuoterParamSpec, n: number): string {
  if (spec.type === "integer") return String(Math.round(n));
  return String(Number(n.toFixed(8)));
}

// Set and add only make sense when every book reads the value in the same unit. A size is in the
// base asset or the quote currency per book (its sizeUnit), and the base differs per book; scaling
// works whatever the unit.
export function opAllowed(op: BulkOp, units: string[]): boolean {
  return op === "scale" || new Set(units).size <= 1;
}

// The schema's parameters in their sections, in schema order. A quoter that predates sections
// puts everything in one.
export function paramSections(specs: QuoterParamSpec[]): { group: string; specs: QuoterParamSpec[] }[] {
  const out: { group: string; specs: QuoterParamSpec[] }[] = [];
  for (const spec of specs) {
    const group = spec.group || "Parameters";
    const last = out.find((s) => s.group === group);
    if (last) last.specs.push(spec);
    else out.push({ group, specs: [spec] });
  }
  return out;
}

export interface ParamCell {
  book: string;
  value: string;
  unit: string;
}

// The books whose value for one parameter stands out from the rest, and the value most books
// share. It compares with the column's usual value rather than the rows next to it, where one odd
// book would mark both its neighbours too. With no single most common value every book is marked,
// unless the books read it in different units: 1 BTC and 1 ETH were never going to match.
export function oddBooks(cells: ParamCell[]): { usual?: string; books: Set<string> } {
  const norm = (c: ParamCell) => {
    const v = c.value.trim();
    return `${v !== "" && Number.isFinite(Number(v)) ? Number(v) : v} ${c.unit}`.trim();
  };
  const counts = new Map<string, number>();
  for (const c of cells) counts.set(norm(c), (counts.get(norm(c)) ?? 0) + 1);
  if (counts.size <= 1) return { books: new Set() };
  const most = Math.max(...counts.values());
  const top = [...counts].filter(([, n]) => n === most);
  if (top.length === 1) {
    const usual = top[0]![0];
    return { usual, books: new Set(cells.filter((c) => norm(c) !== usual).map((c) => c.book)) };
  }
  const mixed = new Set(cells.map((c) => c.unit)).size > 1;
  return { books: new Set(mixed ? [] : cells.map((c) => c.book)) };
}
