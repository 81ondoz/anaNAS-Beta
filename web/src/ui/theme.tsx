// SPDX-License-Identifier: AGPL-3.0-only

import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from "react";

/** The seven themes: each is a set of colour tokens in tokens.css (`[data-palette]`) on a light or dark base. */
export const themes = [
  { id: "ana-dark", mode: "dark" },
  { id: "ana-light", mode: "light" },
  { id: "sol-dark", mode: "dark" },
  { id: "sol-light", mode: "light" },
  { id: "dracula", mode: "dark" },
  { id: "nord", mode: "dark" },
  { id: "gruvbox", mode: "dark" },
] as const;

export type ThemeId = (typeof themes)[number]["id"];
/** "system" follows the light or dark setting of the device with the two anaNAS themes. */
export type ThemeChoice = "system" | ThemeId;
export type ResolvedMode = "light" | "dark";

const STORAGE_KEY = "ananas.theme";

export const isThemeChoice = (v: unknown): v is ThemeChoice => v === "system" || themes.some((t) => t.id === v);
export const themeMode = (id: ThemeId): ResolvedMode => themes.find((t) => t.id === id)!.mode;

interface ThemeContextValue {
  /** What the user chose. */
  choice: ThemeChoice;
  /** The theme shown now (a preview wins over the choice while it lasts). */
  theme: ThemeId;
  /** Its base: light or dark. */
  resolved: ResolvedMode;
  setChoice: (choice: ThemeChoice) => void;
  /** Shows a theme without choosing it (the picker, while an entry has the focus); null ends the preview. */
  preview: (theme: ThemeChoice | null) => void;
}

const ThemeContext = createContext<ThemeContextValue | null>(null);

function systemMode(): ResolvedMode {
  return window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

function storedChoice(): ThemeChoice {
  try {
    const v = localStorage.getItem(STORAGE_KEY);
    if (isThemeChoice(v)) return v;
  } catch {
    // Storage can be unavailable (private mode): fall back to the system theme.
  }
  return "system";
}

/** Applies a theme to an element: the page root, or a preview in the kit. */
export function themeAttributes(theme: ThemeId) {
  return { "data-theme": themeMode(theme), "data-palette": theme } as const;
}

/** Follows the system unless the user picks a theme; the choice is kept in this browser and in the preferences. */
export function ThemeProvider({ children }: { children: ReactNode }) {
  const [choice, setChoiceState] = useState<ThemeChoice>(storedChoice);
  const [previewing, setPreviewing] = useState<ThemeChoice | null>(null);
  const [system, setSystem] = useState<ResolvedMode>(systemMode);

  useEffect(() => {
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = () => setSystem(mq.matches ? "dark" : "light");
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  const shown = previewing ?? choice;
  const theme: ThemeId = shown === "system" ? (system === "dark" ? "ana-dark" : "ana-light") : shown;
  const resolved = themeMode(theme);

  useEffect(() => {
    const root = document.documentElement;
    root.dataset.theme = resolved;
    root.dataset.palette = theme;
  }, [theme, resolved]);

  const setChoice = useCallback((next: ThemeChoice) => {
    setChoiceState(next);
    setPreviewing(null);
    try {
      localStorage.setItem(STORAGE_KEY, next);
    } catch {
      // Not persisted; the choice still applies to this page.
    }
  }, []);

  const value = useMemo(() => ({ choice, theme, resolved, setChoice, preview: setPreviewing }), [choice, theme, resolved, setChoice]);
  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

export function useTheme(): ThemeContextValue {
  const ctx = useContext(ThemeContext);
  if (!ctx) throw new Error("useTheme must be used inside ThemeProvider");
  return ctx;
}
