import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it } from "vitest";
import { applyTheme, THEME_STORAGE_KEY } from "../lib/theme";
import { BrandLogo } from "./brand-logo";
import { ThemeToggle } from "./theme-toggle";

// Reset every theme side channel between tests: persisted preference and the
// <html> attributes mirrored by applyTheme.
function resetThemeState() {
  window.localStorage.clear();
  delete document.documentElement.dataset.theme;
  delete document.documentElement.dataset.themePref;
}

afterEach(() => {
  cleanup();
  resetThemeState();
});

describe("BrandLogo", () => {
  it("renders the Y-node mark and the Yumme wordmark at sm size by default", () => {
    const { container } = render(<BrandLogo />);
    const svg = container.querySelector("svg");
    expect(svg).not.toBeNull();
    expect(svg?.getAttribute("viewBox")).toBe("0 0 32 32");
    expect(svg?.getAttribute("width")).toBe("24");
    expect(svg?.getAttribute("height")).toBe("24");
    expect(screen.getByText("Yumme")).toBeTruthy();
  });

  it("scales the mark to md size and still shows the wordmark", () => {
    const { container } = render(<BrandLogo size="md" />);
    const svg = container.querySelector("svg");
    expect(svg?.getAttribute("width")).toBe("30");
    expect(svg?.getAttribute("height")).toBe("30");
    expect(screen.getByText("Yumme")).toBeTruthy();
  });

  it("can render the mark without the wordmark", () => {
    const { container } = render(<BrandLogo showWordmark={false} />);
    expect(container.querySelector("svg")).not.toBeNull();
    expect(screen.queryByText("Yumme")).toBeNull();
  });

  it("keeps the wordmark hidden across size and prop changes on rerender", () => {
    const { container, rerender } = render(<BrandLogo size="md" />);
    rerender(<BrandLogo size="sm" showWordmark={false} />);
    expect(container.querySelector("svg")?.getAttribute("width")).toBe("24");
    expect(screen.queryByText("Yumme")).toBeNull();
  });
});

describe("ThemeToggle", () => {
  it("starts in dark mode with an accessible label and does not persist until selected", () => {
    render(<ThemeToggle />);
    expect(screen.getByRole("button", { name: "切换主题（当前：深色）" })).toBeTruthy();
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBeNull();
  });

  it("opens a 3-item menu to switch dark / light / auto and syncs storage + <html data-theme>", async () => {
    const user = userEvent.setup();
    render(<ThemeToggle />);
    const toggle = () => screen.getByRole("button", { name: /切换主题/ });

    // Select light: Sun icon, resolved light mirrored onto <html> and storage.
    await user.click(toggle());
    await user.click(await screen.findByRole("menuitem", { name: "浅色" }));
    expect(toggle().getAttribute("aria-label")).toBe("切换主题（当前：浅色）");
    expect(toggle().querySelector("svg.lucide-sun")).not.toBeNull();
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");

    // Select auto: Monitor icon; jsdom has no matchMedia, so auto resolves dark.
    await user.click(toggle());
    await user.click(await screen.findByRole("menuitem", { name: "跟随系统" }));
    expect(toggle().getAttribute("aria-label")).toBe("切换主题（当前：跟随系统）");
    expect(toggle().querySelector("svg.lucide-monitor")).not.toBeNull();
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("auto");
    expect(document.documentElement.dataset.theme).toBe("dark");

    // Select dark: back to Moon and the dark palette.
    await user.click(toggle());
    await user.click(await screen.findByRole("menuitem", { name: "深色" }));
    expect(toggle().getAttribute("aria-label")).toBe("切换主题（当前：深色）");
    expect(toggle().querySelector("svg.lucide-moon")).not.toBeNull();
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");
  });

  it("reflects a persisted non-default preference on mount", () => {
    applyTheme("light");
    render(<ThemeToggle />);
    expect(screen.getByRole("button", { name: "切换主题（当前：浅色）" })).toBeTruthy();
    expect(document.documentElement.dataset.theme).toBe("light");
  });
});
