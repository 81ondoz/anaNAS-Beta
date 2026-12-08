// SPDX-License-Identifier: AGPL-3.0-only

import { createRootRoute, createRoute, createRouter, lazyRouteComponent, Outlet } from "@tanstack/react-router";

import { App } from "./app";

const rootRoute = createRootRoute({ component: Outlet });

// The application is one page: apps are windows, not routes.
const indexRoute = createRoute({ getParentRoute: () => rootRoute, path: "/", component: App });

// The style guide is for developers: it is loaded only when somebody opens it.
const uiKitRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/ui-kit",
  component: lazyRouteComponent(() => import("./pages/ui-kit"), "UiKitPage"),
});

// The page an enrolled phone opens from the QR code of the sign-in: it needs no session.
const approveRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/approve/$id",
  component: lazyRouteComponent(() => import("./auth/approve"), "ApprovePage"),
});

export const router = createRouter({ routeTree: rootRoute.addChildren([indexRoute, uiKitRoute, approveRoute]) });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
