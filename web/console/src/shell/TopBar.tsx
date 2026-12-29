import Autosuggest, { type AutosuggestProps } from "@cloudscape-design/components/autosuggest";
import TopNavigation, { type TopNavigationProps } from "@cloudscape-design/components/top-navigation";
import { useState } from "react";
import type { Alarm } from "../api/types";
import logo from "../design/logo.svg";
import { readTheme, saveTheme } from "../design/theme";
import { link } from "../route";
import type { Page, Viewer } from "./pages";

const go = (href: string) => {
  window.location.hash = href;
};

// Search opens what the console can really look up: its pages, the alarms it has loaded, a deployment by name and a request by its ID.
function Search({ pages, alarms }: { pages: readonly Page[]; alarms: Alarm[] }) {
  const [text, setText] = useState("");
  const typed = text.trim();
  const has = (id: Page["id"]) => pages.some((p) => p.id === id);
  const lookUps: AutosuggestProps.Option[] =
    typed === ""
      ? []
      : [
          ...(has("deployments") ? [{ value: link("deployments", null, { q: typed }), label: `Find deployments named ${typed}`, filteringTags: [typed] }] : []),
          ...(has("logs") ? [{ value: link("logs", null, { requestId: typed }), label: `Find request ${typed} in the logs`, filteringTags: [typed] }] : []),
        ];
  const names = [...new Set(alarms.map((a) => a.name))];
  const options: AutosuggestProps.Options = [
    ...(lookUps.length ? [{ label: "Look up", options: lookUps }] : []),
    { label: "Pages", options: pages.map((p) => ({ value: link(p.id), label: p.label })) },
    ...(names.length ? [{ label: "Alarms", options: names.map((n) => ({ value: link("alarms", n), label: n })) }] : []),
  ];
  return (
    <Autosuggest
      value={text}
      onChange={(e) => setText(e.detail.value)}
      onSelect={(e) => {
        // Enter on the text itself takes the first look-up, which is what the list shows first.
        const href = e.detail.value.startsWith("#/") ? e.detail.value : lookUps[0]?.value;
        if (href) go(href);
        setText("");
      }}
      options={options}
      hideEnteredTextOption
      placeholder={has("logs") ? "Search pages, alarms and request IDs" : "Search pages and deployments"}
      ariaLabel="Search"
      clearAriaLabel="Clear the search"
      empty="Nothing found"
    />
  );
}

// TopBar is the dark bar over every page: search, alarms, settings and who is signed in.
export function TopBar({
  viewer,
  pages,
  alarms,
  firing,
  onSignOut,
}: {
  viewer: Viewer;
  pages: readonly Page[];
  alarms: Alarm[];
  // Undefined while nobody knows how many alarms are firing.
  firing: string | undefined;
  onSignOut: () => void;
}) {
  const [theme, setTheme] = useState(readTheme);
  const utilities: TopNavigationProps.Utility[] = [];
  if (pages.some((p) => p.id === "alarms"))
    utilities.push({
      type: "button",
      iconName: "notification",
      ariaLabel: firing === undefined ? "Alarms, state not known" : `Alarms, ${firing} firing`,
      badge: firing !== undefined && firing !== "0",
      href: link("alarms"),
    });
  utilities.push({
    type: "menu-dropdown",
    iconName: "settings",
    ariaLabel: "Settings",
    title: "Settings",
    items: [{ id: "light", itemType: "checkbox", text: "Light theme", checked: theme === "light" }],
    onItemClick: (e) => {
      const next = e.detail.checked ? "light" : "dark";
      saveTheme(next);
      setTheme(next);
    },
  });
  if (viewer.state === "signedIn")
    utilities.push({
      type: "menu-dropdown",
      iconName: "user-profile",
      text: viewer.admin ? "Administrator" : (viewer.tenant ?? "Account"),
      description: viewer.admin ? "Every tenant" : undefined,
      items: [{ id: "out", text: "Sign out" }],
      onItemClick: onSignOut,
    });
  return (
    <TopNavigation
      identity={{ href: link(pages[0]?.id ?? "usage"), title: "GPU Platform", logo: { src: logo, alt: "" } }}
      search={<Search pages={pages} alarms={alarms} />}
      utilities={utilities}
      i18nStrings={{
        searchIconAriaLabel: "Search",
        searchDismissIconAriaLabel: "Close search",
        overflowMenuTriggerText: "More",
        overflowMenuTitleText: "All",
        overflowMenuBackIconAriaLabel: "Back",
        overflowMenuDismissIconAriaLabel: "Close menu",
      }}
    />
  );
}
