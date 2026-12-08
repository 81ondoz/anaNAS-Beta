// SPDX-License-Identifier: AGPL-3.0-only

import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "./index.css";
// The edition fills its extension points before anything is drawn (Base adds nothing).
import "@edition";

import { QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { MotionConfig } from "motion/react";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";

import { queryClient } from "./api/client";
import { ready } from "./i18n";
import { router } from "./router";
import { Toaster, TooltipProvider } from "./ui/overlay";
import { ThemeProvider } from "./ui/theme";

// Nothing is drawn before the strings of the language in use are there: no key is ever shown in their place.
void ready.then(() =>
  createRoot(document.getElementById("root")!).render(
    <StrictMode>
      <ThemeProvider>
        <MotionConfig reducedMotion="user">
          <TooltipProvider delayDuration={400}>
            <QueryClientProvider client={queryClient}>
              <RouterProvider router={router} />
            </QueryClientProvider>
            <Toaster />
          </TooltipProvider>
        </MotionConfig>
      </ThemeProvider>
    </StrictMode>,
  ),
);
