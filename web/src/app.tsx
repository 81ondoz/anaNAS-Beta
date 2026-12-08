// SPDX-License-Identifier: AGPL-3.0-only

// The root of the application: first run, sign-in or the workspace, depending on what the backend says.
import { ServerCrash } from "lucide-react";
import { useTranslation } from "react-i18next";

import { useSession, useSetupNeeded } from "@/api/client";
import { errorMessage } from "@/lib/format";
import { Button } from "@/ui/button";
import { EmptyState, Spinner } from "@/ui/feedback";

import { Login, Setup } from "./auth/auth";
import { Workspace } from "./shell/workspace";

export function App() {
  const { t } = useTranslation();
  const session = useSession();
  const setup = useSetupNeeded();

  if (session.data) return <Workspace />;

  const failed = session.error ?? setup.error;
  if (failed) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-bg">
        <EmptyState
          icon={ServerCrash}
          title={t("shell.unreachable")}
          action={
            <Button
              variant="primary"
              onClick={() => {
                void session.refetch();
                void setup.refetch();
              }}
            >
              {t("common.retry")}
            </Button>
          }
        >
          {errorMessage(failed)}
        </EmptyState>
      </div>
    );
  }
  if (session.isPending || setup.isPending) {
    return (
      <div className="flex min-h-dvh items-center justify-center text-accent-text" style={{ background: "var(--backdrop)" }}>
        <Spinner className="size-6" />
      </div>
    );
  }
  return setup.data ? <Setup /> : <Login />;
}
