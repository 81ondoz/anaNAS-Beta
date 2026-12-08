// SPDX-License-Identifier: AGPL-3.0-only

// The extension points of the interface. The Base edition leaves them empty; a paid edition fills them
// once at start-up, from its own entry module (`@edition`, chosen by the build: see vite.config.ts), before
// anything is drawn. The core reads them and never imports an edition.
import type { LucideIcon } from "lucide-react";
import type { ComponentType } from "react";

import type { Principal } from "@/api/client";

/** A section an edition adds to the System app, shown to users holding `capability`. */
export interface SystemSection {
  id: string;
  /** i18n key of the label in the sidebar. */
  labelKey: string;
  icon: LucideIcon;
  capability: string;
  component: ComponentType;
}

/** Drawn under the access table of the share dialog: adds principals the local lists do not have. */
export interface PrincipalPickerProps {
  /** The principals the table has already: a picker does not offer them again. */
  taken: Principal[];
  /** Adds one row to the table (read-only access at first). */
  onPick: (principal: Principal) => void;
}

export interface Edition {
  /** "base", or the edition that filled the extension points. */
  name: string;
  systemSections: SystemSection[];
  SharePrincipalPicker: ComponentType<PrincipalPickerProps> | null;
  /** The hint under the user name of the sign-in. */
  SignInHint: ComponentType | null;
}

export const edition: Edition = { name: "base", systemSections: [], SharePrincipalPicker: null, SignInHint: null };

/** Called once by an edition's entry module, before the interface is drawn. */
export function extend(part: Partial<Edition>) {
  Object.assign(edition, part);
}
