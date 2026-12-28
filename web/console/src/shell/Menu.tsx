import { link } from "../route";
import type { Page, PageId } from "./pages";

// Menu lists the pages this person may open, in their groups.
export function Menu({ pages, current, firing, onFollow }: { pages: readonly Page[]; current: PageId | undefined; firing: number | undefined; onFollow: () => void }) {
  const groups = [...new Set(pages.map((p) => p.group))];
  return (
    <>
      {groups.map((g) => (
        <div key={g} className="menu-group">
          {g && <h2 id={`menu-${g}`}>{g}</h2>}
          <ul aria-labelledby={g ? `menu-${g}` : undefined}>
            {pages
              .filter((p) => p.group === g)
              .map((p) => (
                <li key={p.id}>
                  <a href={link(p.id)} aria-current={current === p.id ? "page" : undefined} onClick={onFollow}>
                    <svg viewBox="0 0 20 20" aria-hidden="true">
                      <path d={p.icon} />
                    </svg>
                    <span className="nav-label">{p.label}</span>
                    {p.id === "alarms" && firing !== undefined && firing > 0 && (
                      <span className="count">
                        {firing}
                        <span className="visually-hidden"> firing</span>
                      </span>
                    )}
                  </a>
                </li>
              ))}
          </ul>
        </div>
      ))}
    </>
  );
}
