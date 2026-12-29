import type { Theme } from "@cloudscape-design/components/theming";

// What the console changes of the design system's own look: a black page, raised panels and larger type.
// It is not applied at run time, because that writes a style element into the page and the content security policy refuses one.
// cloudscape-theme.css holds the style sheet made from it, and cloudscape-theme.test.ts fails when the two differ.
export const THEME: Theme = {
  tokens: {
    colorBackgroundLayoutMain: { light: "#ffffff", dark: "#0b0f14" },
    colorBackgroundContainerContent: { light: "#ffffff", dark: "#141a22" },
    fontSizeBodyM: "16px",
    lineHeightBodyM: "24px",
    fontSizeBodyS: "14px",
    lineHeightBodyS: "20px",
  },
};
