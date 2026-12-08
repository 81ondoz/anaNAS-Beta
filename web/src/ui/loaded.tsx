// SPDX-License-Identifier: AGPL-3.0-only

import type { UseQueryResult } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";

import { Banner, Skeleton } from "./feedback";

/** Loading and failure of a request, the same way in every app. Requests are retried by themselves. */
export function Loaded<T>({ query, children }: { query: UseQueryResult<T>; children: (data: T) => ReactNode }) {
  const { t } = useTranslation();
  if (query.data !== undefined) return <>{children(query.data)}</>;
  if (query.isError) return <Banner status="crit" title={errorMessage(query.error)}>{t("common.retrying")}</Banner>;
  return (
    <div className="flex flex-col gap-2" role="status" aria-label={t("common.loading")}>
      <Skeleton className="h-4 w-2/5" />
      <Skeleton className="h-8 w-3/5" />
      <Skeleton className="h-3 w-full" />
    </div>
  );
}
