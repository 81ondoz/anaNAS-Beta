// SPDX-License-Identifier: AGPL-3.0-only

// The translations are not part of the first script: only the language in use is loaded before anything is
// drawn (`ready`), English follows in the background as the fallback for a key a translation lacks, and
// another language is loaded when the user chooses it, before the interface switches to it.
import i18n, { type Callback, type ResourceLanguage } from "i18next";
import { initReactI18next } from "react-i18next";

export const languages = [
  { code: "en", name: "English" },
  { code: "it", name: "Italiano" },
] as const;

export type Language = (typeof languages)[number]["code"];

const STORAGE_KEY = "ananas.language";
const FALLBACK: Language = "en";

const files: Record<Language, () => Promise<{ default: ResourceLanguage }>> = {
  en: () => import("./en.json"),
  it: () => import("./it.json"),
};
const loading = new Map<Language, Promise<void>>();

const known = (lng: unknown): lng is Language => typeof lng === "string" && lng in files;

/** Loads the strings of a language once. An edition's own strings, added before, are kept. */
export function loadLanguage(lng: Language): Promise<void> {
  let pending = loading.get(lng);
  if (!pending) {
    pending = files[lng]().then(
      (file) => void i18n.addResourceBundle(lng, "translation", file.default, true, true),
      (err: unknown) => {
        loading.delete(lng); // the next use tries again
        throw err;
      },
    );
    loading.set(lng, pending);
  }
  return pending;
}

function initialLanguage(): Language {
  try {
    const stored = localStorage.getItem(STORAGE_KEY);
    if (known(stored)) return stored;
  } catch {
    // Storage unavailable: use the browser language.
  }
  return navigator.language.toLowerCase().startsWith("it") ? "it" : "en";
}

const initial = initialLanguage();

void i18n.use(initReactI18next).init({
  resources: {}, // loaded below and on demand
  lng: initial,
  fallbackLng: FALLBACK,
  interpolation: { escapeValue: false }, // React escapes already
  returnNull: false,
  // Strings that arrive after the first render (the fallback, an edition's) are drawn when they arrive.
  react: { bindI18nStore: "added" },
});

// Every caller switches with i18n.changeLanguage: the strings are there before the switch, so no key is ever shown.
const change = i18n.changeLanguage.bind(i18n);
i18n.changeLanguage = (lng?: string, callback?: Callback) =>
  (known(lng) ? loadLanguage(lng) : Promise.resolve()).catch(() => undefined).then(() => change(lng, callback));

i18n.on("languageChanged", (lng) => {
  document.documentElement.lang = lng;
  try {
    localStorage.setItem(STORAGE_KEY, lng);
  } catch {
    // Not persisted.
  }
});
document.documentElement.lang = i18n.language;

/**
 * Resolves when the strings of the language in use are loaded: nothing is drawn before (main.tsx). If they
 * cannot be loaded the fallback is tried, so the interface is in English rather than in keys.
 */
export const ready: Promise<void> = loadLanguage(initial)
  .catch(() => loadLanguage(FALLBACK))
  .catch(() => undefined)
  .then(() => {
    if (initial === FALLBACK) return;
    const later = () => void loadLanguage(FALLBACK).catch(() => undefined);
    if ("requestIdleCallback" in window) requestIdleCallback(later);
    else setTimeout(later, 1500);
  });

export default i18n;
