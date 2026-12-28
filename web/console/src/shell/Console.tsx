import Icon from "@cloudscape-design/components/icon";
import { Suspense, lazy, useEffect, useRef, useState } from "react";
import type { ConsoleApi } from "../api/client";
import { LoadingState } from "../components/common";
import { useRoute } from "../route";
import { useAlarms } from "../useAlarms";
import { Menu } from "./Menu";
import { PageBoundary } from "./PageBoundary";
import { BarFrame } from "./BarFrame";
import { PAGES, mayOpen, whoLine, type PageId, type Viewer } from "./pages";

// Each page is loaded when it is first opened, so nobody waits for the code of pages they may not even see.
const Chat = lazy(() => import("../screens/Chat").then((m) => ({ default: m.Chat })));
const Deployments = lazy(() => import("../screens/Deployments").then((m) => ({ default: m.Deployments })));
const Metrics = lazy(() => import("../screens/Metrics").then((m) => ({ default: m.Metrics })));
const Usage = lazy(() => import("../screens/Usage").then((m) => ({ default: m.Usage })));
const Audit = lazy(() => import("../screens/Audit").then((m) => ({ default: m.Audit })));
const TenantDeployments = lazy(() => import("../screens/TenantDeployments").then((m) => ({ default: m.TenantDeployments })));
const TenantAudit = lazy(() => import("../screens/TenantAudit").then((m) => ({ default: m.TenantAudit })));
const Home = lazy(() => import("../screens/Home").then((m) => ({ default: m.Home })));
const Alarms = lazy(() => import("../screens/Alarms").then((m) => ({ default: m.Alarms })));
const AlarmDetail = lazy(() => import("../screens/AlarmDetail").then((m) => ({ default: m.AlarmDetail })));
const Logs = lazy(() => import("../screens/Logs").then((m) => ({ default: m.Logs })));
const Requests = lazy(() => import("../screens/Requests").then((m) => ({ default: m.Requests })));
const RequestDetail = lazy(() => import("../screens/RequestDetail").then((m) => ({ default: m.RequestDetail })));

// The bar's search and menus are most of the design system, so the page is not held back until they are there.
const TopBar = lazy(() => import("./TopBar").then((m) => ({ default: m.TopBar })));

// Console is everything a signed-in person sees: the bar, the menu and one page.
export function Console({ viewer, api, onSignOut }: { viewer: Viewer; api: ConsoleApi; onSignOut: () => void }) {
  const route = useRoute();
  const pages = PAGES.filter((p) => mayOpen(viewer, p.needs));
  const current = pages.find((p) => p.id === route.page) ?? pages[0];
  const page: PageId | undefined = current?.id;
  const label = current?.label;
  // Somebody of one tenant gets the control API's own answers about that tenant, and never the platform's.
  const ofOneTenant = viewer.state === "signedIn" && !viewer.admin;
  const alarms = useAlarms(api, pages.some((p) => p.id === "alarms"));
  // "auto" shows the menu where there is room for it, which only the style sheet can say.
  const [menu, setMenu] = useState<"auto" | "open" | "closed">("auto");
  const opener = useRef<HTMLButtonElement>(null);
  const closer = useRef<HTMLButtonElement>(null);
  const main = useRef<HTMLElement>(null);
  const place = `${page}/${route.page === page ? (route.item ?? "") : ""}`;
  const shown = useRef(place);
  useEffect(() => {
    if (shown.current === place) return;
    shown.current = place;
    // The link that was pressed stays in the menu, so without this a keyboard user would tab through the menu again on every page.
    main.current?.focus({ preventScroll: true });
    window.scrollTo?.(0, 0);
  }, [place]);

  const show = () => {
    setMenu("open");
    // The button that opened it goes away with it, and the focus would go with the button.
    requestAnimationFrame(() => closer.current?.focus());
  };
  const hide = () => {
    setMenu("closed");
    requestAnimationFrame(() => opener.current?.focus());
  };

  return (
    <div className="app" data-menu={menu}>
      <title>{label ? `${label} · GPU Platform` : "GPU Platform"}</title>
      <a
        className="skip-link"
        href="#main"
        onClick={(e) => {
          // The address holds the page, so the link moves the focus and leaves the address alone.
          e.preventDefault();
          main.current?.focus();
        }}
      >
        Skip to content
      </a>
      <header className="topbar">
        <PageBoundary>
          <Suspense fallback={<BarFrame />}>
            <TopBar viewer={viewer} pages={pages} alarms={alarms.list?.alarms ?? []} firing={alarms.firing} onSignOut={onSignOut} />
          </Suspense>
        </PageBoundary>
      </header>
      <div className="body">
        <nav
          className="menu"
          aria-label="Console"
          onKeyDown={(e) => {
            if (e.key === "Escape" && menu === "open") hide();
          }}
        >
          <button ref={closer} type="button" className="menu-button menu-close" onClick={hide}>
            <Icon name="angle-left" />
            <span className="visually-hidden">Hide the menu</span>
          </button>
          <Menu pages={pages} current={page} firing={alarms.firing} onFollow={() => setMenu((m) => (m === "open" ? "auto" : m))} />
          <p className="who" aria-label="signed in as">
            {whoLine(viewer)}
          </p>
        </nav>
        <div className="page-col">
          <button ref={opener} type="button" className="menu-button menu-open" onClick={show}>
            <Icon name="menu" />
            <span>Menu</span>
          </button>
          <main id="main" ref={main} tabIndex={-1} aria-label={label}>
            {/* A page that failed must not keep the next one from being shown. */}
            <PageBoundary key={page}>
              <Suspense fallback={<LoadingState label={`Opening ${label ?? "the page"}`} />}>
                {page === "home" && <Home api={api} alarms={alarms} tenant={ofOneTenant ? viewer.tenant : undefined} />}
                {page === "chat" && <Chat api={api} />}
                {page === "deployments" && (ofOneTenant ? <TenantDeployments api={api} /> : <Deployments api={api} find={route.query.get("q") ?? ""} />)}
                {page === "alarms" && (route.item ? <AlarmDetail key={route.item} api={api} alarms={alarms} route={route} /> : <Alarms alarms={alarms} />)}
                {page === "logs" && <Logs api={api} route={route} />}
                {page === "requests" && (route.item ? <RequestDetail key={route.item} api={api} route={route} /> : <Requests api={api} route={route} />)}
                {page === "metrics" && <Metrics api={api} />}
                {page === "usage" && (
                  // An administrator belongs to no tenant, and one request's record is read as its tenant.
                  <Usage api={api} requestId={viewer.state === "signedIn" && !viewer.tenant ? undefined : (route.query.get("request") ?? undefined)} />
                )}
                {page === "audit" && (ofOneTenant ? <TenantAudit api={api} /> : <Audit api={api} />)}
              </Suspense>
            </PageBoundary>
          </main>
        </div>
      </div>
    </div>
  );
}
