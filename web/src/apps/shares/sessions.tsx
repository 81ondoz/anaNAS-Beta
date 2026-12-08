// SPDX-License-Identifier: AGPL-3.0-only

// Who is connected to the SMB shares right now, with the way to end a session.
import { MonitorSmartphone, Unplug } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useSmbSessions, write, type SmbSession } from "@/api/client";
import { relativeTime } from "@/lib/format";
import { reportError, useIsAdmin } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Badge, EmptyState } from "@/ui/feedback";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

/** "5 minutes ago" when the host gave a date it can be read as, otherwise the host's own text. */
export const since = (at: string) => (Number.isNaN(Date.parse(at)) ? at : relativeTime(at));

export function Sessions() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const sessions = useSmbSessions();
  const [closing, setClosing] = useState<SmbSession | null>(null);

  const kill = async () => {
    if (!closing) return;
    try {
      await write("/shares/sessions/kill", { body: { pid: closing.pid } }, ["smb-sessions"]);
      toast({ tone: "ok", title: t("shares.sessions.closed"), description: closing.user });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  return (
    <AppSection title={t("shares.sessions.title")} description={t("shares.sessions.lead")}>
      <Loaded query={sessions}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={MonitorSmartphone} title={t("shares.sessions.noneTitle")} action={null}>
                {t("shares.sessions.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <Card flush>
              <Table>
                <thead>
                  <tr>
                    <Th>{t("shares.sessions.user")}</Th>
                    <Th>{t("shares.sessions.from")}</Th>
                    <Th>{t("shares.sessions.shares")}</Th>
                    <Th>{t("shares.sessions.protocol")}</Th>
                    <Th>{t("shares.sessions.since")}</Th>
                    {admin && (
                      <Th>
                        <span className="sr-only">{t("common.actions")}</span>
                      </Th>
                    )}
                  </tr>
                </thead>
                <tbody>
                  {list.map((s) => (
                    <Tr key={s.session_id}>
                      <Td className="font-medium">{s.user}</Td>
                      <Td>
                        <span className="block">{s.machine}</span>
                        {s.address !== s.machine && <code className="block text-xs text-subtle">{s.address}</code>}
                      </Td>
                      <Td className="text-muted">{s.shares.join(", ") || "—"}</Td>
                      <Td>
                        <span className="flex items-center gap-1.5">
                          <code className="text-xs text-muted">{s.dialect}</code>
                          {s.encrypted && <Badge tone="accent">{t("shares.sessions.encrypted")}</Badge>}
                          {s.signed && <Badge>{t("shares.sessions.signed")}</Badge>}
                        </span>
                      </Td>
                      <Td className="text-muted">{since(s.connected_at)}</Td>
                      {admin && (
                        <Td className="w-0 pr-2">
                          <Button size="sm" variant="danger-outline" aria-label={t("shares.sessions.disconnectUser", { user: s.user })} onClick={() => setClosing(s)}>
                            <Unplug />
                            {t("shares.sessions.disconnect")}
                          </Button>
                        </Td>
                      )}
                    </Tr>
                  ))}
                </tbody>
              </Table>
            </Card>
          )
        }
      </Loaded>

      <ConfirmDialog
        open={closing !== null}
        onOpenChange={(open) => !open && setClosing(null)}
        title={t("shares.sessions.confirmTitle")}
        confirmLabel={t("shares.sessions.disconnect")}
        danger
        onConfirm={kill}
      >
        {closing && (
          <>
            <p>{t("shares.sessions.confirmBody", { user: closing.user, machine: closing.machine })}</p>
            <p className="text-[13px] text-muted">{t("shares.sessions.confirmNote")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
