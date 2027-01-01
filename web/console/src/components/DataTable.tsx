import type { ReactNode } from "react";

export interface Column<T> {
  name: string;
  num?: boolean;
  nowrap?: boolean;
  cell: (row: T) => ReactNode;
}

// DataTable is a table that turns into one card for each row on a phone, where every value keeps its column's name.
// The roles are written out because that layout takes the table's display away, and some browsers take its meaning with it.
export function DataTable<T>({ label, columns, rows, keyOf }: { label: string; columns: Column<T>[]; rows: T[]; keyOf: (row: T) => string }) {
  return (
    <div className="table-wrap">
      <table className="cards" role="table">
        <caption className="visually-hidden">{label}</caption>
        <thead role="rowgroup">
          <tr role="row">
            {columns.map((c) => (
              <th key={c.name} scope="col" role="columnheader" className={c.num ? "num" : undefined}>
                {c.name}
              </th>
            ))}
          </tr>
        </thead>
        <tbody role="rowgroup">
          {rows.map((row) => (
            <tr key={keyOf(row)} role="row">
              {columns.map((c, i) => {
                const cls = [c.num && "num", c.nowrap && "nowrap"].filter(Boolean).join(" ") || undefined;
                return i === 0 ? (
                  <th key={c.name} scope="row" role="rowheader" className={cls}>
                    {c.cell(row)}
                  </th>
                ) : (
                  <td key={c.name} role="cell" className={cls} data-name={c.name}>
                    <div>{c.cell(row)}</div>
                  </td>
                );
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
