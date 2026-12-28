// Saves a 1440x900 PNG of each console screen, in light and dark, and one of the playground at phone width, to docs/screens/.
// It serves the console in sample mode, so every capture carries the Sample data badge and shows no live system.
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { chromium } from "playwright";
import { createServer } from "vite";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const out = join(root, "docs", "screens");
const SCREENS = ["deployments", "usage", "latency", "audit", "playground"];
const THEMES = ["light", "dark"];

process.env.VITE_CONSOLE_DATA = "sample";
const server = await createServer({ root, configFile: join(root, "vite.config.ts"), server: { port: 0, host: "127.0.0.1" }, logLevel: "error" });
await server.listen();
const base = server.resolvedUrls?.local[0];
if (!base) throw new Error("vite did not report a local URL");

// An empty playground shows nothing of an answer, so one question is asked of the sample model first.
async function ready(page, id) {
  await page.goto(`${base}#/${id}`);
  await page.waitForSelector('[data-state="ready"]', { timeout: 15000 });
  if (id !== "playground") return;
  await page.getByLabel("Message").fill("What does a prefix cache do?");
  await page.getByRole("button", { name: "Send" }).click();
  await page.getByText("Complete", { exact: true }).waitFor({ timeout: 15000 });
  await page.getByText("34", { exact: true }).waitFor({ timeout: 15000 });
}

// A page wider than the viewport would show a horizontal scrollbar in the capture.
async function save(page, name) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  if (overflow > 0) {
    console.error(`${name}: page is ${overflow}px wider than the viewport`);
    failed++;
  }
  // Sending a message leaves the focus, and with it the scroll position, at the message box.
  await page.evaluate(() => window.scrollTo(0, 0));
  const file = join(out, `${name}.png`);
  await page.screenshot({ path: file, animations: "disabled" });
  console.log(`saved ${file}`);
}

await mkdir(out, { recursive: true });
const browser = await chromium.launch();
let failed = 0;
try {
  for (const theme of THEMES) {
    // deviceScaleFactor 2 keeps text sharp in a blog post while the layout stays exactly 1440x900 CSS pixels.
    // A fixed clock, time zone and locale keep the "Updated" time and the event times identical between runs, so a re-capture only changes when the screen does.
    const context = await browser.newContext({
      viewport: { width: 1440, height: 900 },
      deviceScaleFactor: 2,
      colorScheme: theme,
      reducedMotion: "reduce",
      timezoneId: "UTC",
      locale: "en-US",
    });
    await context.clock.setFixedTime(new Date("2026-12-04T10:00:00Z"));
    const page = await context.newPage();
    const errors = [];
    page.on("pageerror", (e) => errors.push(String(e)));
    for (const id of SCREENS) {
      await ready(page, id);
      await save(page, `${id}-${theme}`);
    }
    // Every screen has to fit a phone, and the playground, the widest in controls, is the one that is kept.
    await page.setViewportSize({ width: 390, height: 844 });
    for (const id of SCREENS) {
      await page.goto("about:blank");
      await ready(page, id);
      if (id === "playground" && theme === "light") await save(page, "playground-phone");
      else if ((await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)) > 0) {
        console.error(`${id} ${theme}: wider than a phone`);
        failed++;
      }
    }
    if (errors.length > 0) {
      console.error(`page errors in ${theme}:\n${errors.join("\n")}`);
      failed++;
    }
    await context.close();
  }
} finally {
  await browser.close();
  await server.close();
}
process.exit(failed > 0 ? 1 : 0);
