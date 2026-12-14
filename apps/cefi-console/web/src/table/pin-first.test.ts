import type { Row, RowModel, Table } from "@tanstack/react-table";
import { describe, expect, it } from "vitest";
import { pinFirst } from "./DataTable.tsx";

describe("pinFirst", () => {
  const rows = ["a", "b", "c", "d"].map((id) => ({ id, original: { id } }) as unknown as Row<{ id: string }>);
  const sorted = () => () => ({ rows, flatRows: rows, rowsById: {} }) as RowModel<{ id: string }>;
  const t = {} as Table<{ id: string }>;

  it("moves pinned rows to the top, each group keeping its sorted order", () => {
    let pin: ((r: { id: string }) => boolean) | undefined = (r) => r.id === "c" || r.id === "d";
    const model = pinFirst(sorted, () => pin)(t);
    expect(model().rows.map((r) => r.id)).toEqual(["c", "d", "a", "b"]);
    // The pin is read on every call, so a change outside the rows takes effect.
    pin = (r) => r.id === "b";
    expect(model().rows.map((r) => r.id)).toEqual(["b", "a", "c", "d"]);
    pin = undefined;
    expect(model().rows.map((r) => r.id)).toEqual(["a", "b", "c", "d"]);
  });
});
