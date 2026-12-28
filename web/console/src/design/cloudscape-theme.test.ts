import { generateThemeStylesheet } from "@cloudscape-design/components/theming";
import { expect, it } from "vitest";
import { THEME } from "./cloudscape-theme";

// The names in the file carry hashes that change with the design system's version, so an upgrade without a new file would silently lose the theme.
// `npx vitest run -u src/design` writes the file again.
it("has the style sheet that the installed design system makes of the theme", async () => {
  await expect(`${generateThemeStylesheet({ theme: THEME })}\n`).toMatchFileSnapshot("./cloudscape-theme.css");
});
