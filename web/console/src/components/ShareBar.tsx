import type { ReactNode } from "react";

export interface Share {
  name: string;
  value: number;
  text: string;
}

const COLOURS = 5;

// colourOf gives each name the same colour on every page that knows the same names, whatever their order there.
// A sixth name has no colour of its own left, so it is grey and is told apart by its label.
export function colourOf(names: string[]): (name: string) => string {
  const order = [...new Set(names)].sort();
  return (name) => {
    const i = order.indexOf(name);
    return i >= 0 && i < COLOURS ? `part-${i + 1}` : "whole";
  };
}

// ShareBar is one total made of the shares of several, with each share's number in words under it.
// It is given no total where the only one known holds more than these shares.
export function ShareBar({ label, shares, total, note }: { label: string; shares: Share[]; total?: string; note?: ReactNode }) {
  const colour = colourOf(shares.map((s) => s.name));
  const sum = shares.reduce((a, s) => a + s.value, 0);
  const sorted = [...shares].sort((a, b) => b.value - a.value);
  return (
    <figure className="figure">
      <div className="share-bar" role="img" aria-label={`${label}: ${total ? `${total} in all, ` : ""}${sorted.map((s) => `${s.name} ${s.text}`).join(", ")}.`}>
        {sorted.filter((s) => s.value > 0).map((s) => <span key={s.name} className={`share ${colour(s.name)}`} style={{ flexGrow: s.value / sum }} />)}
      </div>
      <ul className="legend" aria-label="Legend">
        {sorted.map((s) => (
          <li key={s.name}>
            <span className={`swatch ${colour(s.name)}`} aria-hidden="true" />
            {s.name} <b>{s.text}</b>
            {sum > 0 && <span className="sub">{Math.round((s.value / sum) * 100)}%</span>}
          </li>
        ))}
        {total && (
          <li>
            All <b>{total}</b>
          </li>
        )}
      </ul>
      {note && <p className="footnote">{note}</p>}
    </figure>
  );
}
