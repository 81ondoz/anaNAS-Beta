// SPDX-License-Identifier: AGPL-3.0-only

// Headings take their level from where they are drawn, so the outline of a page never skips a level: the same
// empty state, card or panel is a second-level heading right under the title of an app and a third-level one
// inside a section or a dialog. An app writes `Heading` and never a fixed `h3`.
import { createContext, useContext, type HTMLAttributes, type ReactNode } from "react";

const LevelContext = createContext(2);

/** The level a heading drawn here gets: 2 under the title of an app, one more inside each titled container. */
export function useHeadingLevel(): number {
  return useContext(LevelContext);
}

/**
 * Sets the level of the headings drawn inside: `level` for a container that knows its own title (a section, a
 * dialog), or one below the current level for a container with a title of its own (`below`).
 */
export function HeadingScope({ level, below, children }: { level?: number; below?: boolean; children: ReactNode }) {
  const current = useContext(LevelContext);
  return <LevelContext.Provider value={Math.min(6, level ?? (below ? current + 1 : current))}>{children}</LevelContext.Provider>;
}

interface HeadingProps extends HTMLAttributes<HTMLHeadingElement> {
  /** A heading under the nearest heading of the same container: one level below. */
  sub?: boolean;
}

/** A heading at the level of where it is drawn. Styling is the caller's, as for a plain heading element. */
export function Heading({ sub, ...props }: HeadingProps) {
  const Tag = `h${Math.min(6, useContext(LevelContext) + (sub ? 1 : 0))}` as "h2" | "h3" | "h4" | "h5" | "h6";
  return <Tag {...props} />;
}
