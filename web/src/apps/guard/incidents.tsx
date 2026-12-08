// SPDX-License-Identifier: AGPL-3.0-only

// The incidents the host opened: why, who, from where, the files counted as evidence, the snapshots held, the
// steps of the block that failed; and the release, which repeats the blocked account and asks for a fresh
// confirmation. A release never unpauses the cloud tasks: each is enabled again in the Cloud app.
import { ShieldCheck } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";
import { useCan } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Banner, Badge, EmptyState, StatusBadge } from "@/ui/feedback";
import { Checkbox, Field, Input } from "@/ui/form";
import { Card, DetailList } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Dialog, DialogContent, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";
import { Heading } from "@/ui/heading";

import { release, useGuard, when, type GuardIncident } from "./api";

function ReleaseDialog({ incident, onClose }: { incident: GuardIncident; onClose: () => void }) {
  const { t } = useTranslation();
  const [typed, setTyped] = useState("");
  const [enable, setEnable] = useState(!!incident.account);
  const [holds, setHolds] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const releasedAlready = !incident.active;
  const ok = typed === incident.account;

  const submit = async () => {
    setBusy(true);
    setError(undefined);
    try {
      const r = await release(incident.id, { confirm_account: typed, enable_account: !releasedAlready && enable, release_holds: holds });
      toast({
        tone: "ok",
        title: releasedAlready ? t("guard.release.holdsDone") : t("guard.release.done"),
        description: [
          r.account_enabled && t("guard.release.accountEnabled"),
          r.interface_user_enabled && t("guard.release.userEnabled"),
          r.holds_released.length > 0 && t("guard.release.holdsReleased", { count: r.holds_released.length }),
        ]
          .filter(Boolean)
          .join(" "),
      });
      onClose();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <DialogContent
      size="md"
      title={releasedAlready ? t("guard.release.holdsTitle") : t("guard.release.title")}
      description={releasedAlready ? t("guard.release.holdsLead") : t("guard.release.lead")}
      footer={
        <>
          <Button onClick={onClose} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button variant="danger" loading={busy} disabled={!ok || (releasedAlready && !holds)} onClick={() => void submit()}>
            {releasedAlready ? t("guard.release.holdsConfirm") : t("guard.release.confirm")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4 text-sm">
        {!releasedAlready && <Banner status="warn" title={t("guard.release.check")}>{t("guard.release.checkLead")}</Banner>}
        {incident.account ? (
          <Field label={t("guard.release.typeAccount", { account: incident.account })}>
            <Input mono value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} placeholder={incident.account} />
          </Field>
        ) : (
          <p className="text-[13px] text-muted">{t("guard.release.noAccount")}</p>
        )}
        {!releasedAlready && incident.account && (
          <Checkbox
            checked={enable}
            onCheckedChange={(v) => setEnable(v === true)}
            label={t("guard.release.enable", { account: incident.account })}
            description={incident.interface_user ? t("guard.release.enableUserHelp", { user: incident.interface_user }) : t("guard.release.enableHelp")}
          />
        )}
        {incident.holds.length > 0 && (
          <Checkbox checked={holds} onCheckedChange={(v) => setHolds(v === true)} label={t("guard.release.holds", { count: incident.holds.length })} description={t("guard.release.holdsHelp")} />
        )}
        <p className="text-[13px] text-muted">{t("guard.release.cloud")}</p>
        {error && (
          <p role="alert" className="text-[13px] text-crit-text">
            {error}
          </p>
        )}
      </div>
    </DialogContent>
  );
}

function IncidentCard({ incident, onRelease, onRestore, canWrite }: { incident: GuardIncident; onRelease: () => void; onRestore: (snapshot: string) => void; canWrite: boolean }) {
  const { t } = useTranslation();
  const [all, setAll] = useState(false);
  const files = all ? incident.files : incident.files.slice(0, 10);
  return (
    <Card
      data-incident={incident.id}
      title={t(`guard.reason.${incident.reason}`)}
      aside={
        <>
          {incident.active ? (
            <StatusBadge status="crit" live>
              {t("guard.incidents.active")}
            </StatusBadge>
          ) : (
            <StatusBadge status="ok">{t("guard.incidents.released", { when: when(incident.released) })}</StatusBadge>
          )}
          {canWrite && (incident.active || incident.holds.length > 0) && (
            <Button size="sm" variant={incident.active ? "danger" : "secondary"} onClick={onRelease}>
              {incident.active ? t("guard.incidents.release") : t("guard.incidents.releaseHolds")}
            </Button>
          )}
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <DetailList
          items={[
            { label: t("guard.account"), value: incident.account || t("guard.incidents.noAccount") },
            { label: t("guard.incidents.address"), value: incident.address || "—", mono: true },
            { label: t("guard.share"), value: incident.share || "—" },
            { label: t("guard.incidents.opened"), value: when(incident.opened) },
            { label: t("guard.incidents.first"), value: when(incident.first_suspicious) },
            ...(incident.interface_user ? [{ label: t("guard.incidents.user"), value: incident.interface_user }] : []),
            { label: t("guard.incidents.id"), value: incident.id, mono: true },
          ]}
        />
        {incident.detail && <p className="text-[13px] text-muted">{incident.detail}</p>}
        {incident.errors.length > 0 && (
          <Banner status="warn" title={t("guard.incidents.errors")}>
            <ul className="list-disc pl-4 text-xs">
              {incident.errors.map((e) => (
                <li key={e}>{e}</li>
              ))}
            </ul>
          </Banner>
        )}
        <div>
          <Heading className="mb-1.5 text-xs font-medium text-muted">{t("guard.incidents.holds")}</Heading>
          {incident.holds.length === 0 ? (
            <p className="text-[13px] text-muted">{t("guard.incidents.noHolds")}</p>
          ) : (
            <ul className="flex flex-col gap-1.5">
              {incident.holds.map((h) => (
                <li key={h.snapshot} className="flex flex-wrap items-center gap-2 rounded-lg bg-sunken px-3 py-2">
                  <span className="min-w-0 flex-1 font-mono text-xs break-all">{h.snapshot}</span>
                  <Badge>{h.fresh ? t("guard.incidents.fresh") : t("guard.incidents.before")}</Badge>
                  {!h.fresh && canWrite && (
                    <Button size="sm" onClick={() => onRestore(h.snapshot)}>
                      {t("guard.incidents.restore")}
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
        <div>
          <Heading className="mb-1.5 text-xs font-medium text-muted">{t("guard.incidents.evidence", { count: incident.files.length })}</Heading>
          {incident.files.length === 0 ? (
            <p className="text-[13px] text-muted">{t("guard.incidents.noFiles")}</p>
          ) : (
            <>
              {/* Focusable, so the list scrolls from the keyboard too. */}
              <ul tabIndex={0} aria-label={t("guard.incidents.evidence", { count: incident.files.length })} className="max-h-48 overflow-auto rounded-lg bg-sunken p-3 font-mono text-xs leading-5 outline-none focus-visible:ring-2 focus-visible:ring-ring">                {files.map((f) => (
                  <li key={f} className="break-all">
                    {f}
                  </li>
                ))}
              </ul>
              {incident.files.length > 10 && (
                <Button size="sm" variant="ghost" className="mt-1" onClick={() => setAll(!all)}>
                  {all ? t("guard.incidents.fewer") : t("guard.incidents.all", { count: incident.files.length })}
                </Button>
              )}
            </>
          )}
        </div>
      </div>
    </Card>
  );
}

export function Incidents({ onRestore }: { onRestore: (snapshot: string) => void }) {
  const { t } = useTranslation();
  const state = useGuard();
  const canWrite = useCan("guard.write");
  const [releasing, setReleasing] = useState<GuardIncident | null>(null);
  return (
    <AppSection title={t("guard.incidents.title")} description={t("guard.incidents.lead")}>
      <Loaded query={state}>
        {(s) => {
          if (!s.host) return <Banner status="warn" title={t("guard.status.noHost")}>{t("guard.status.noHostLead", { error: s.host_error })}</Banner>;
          const list = [...s.host.incidents].sort((a, b) => Number(b.active) - Number(a.active) || b.opened.localeCompare(a.opened));
          if (list.length === 0)
            return (
              <Card>
                <EmptyState icon={ShieldCheck} title={t("guard.incidents.none")} action={<span className="text-xs text-subtle">{t("guard.incidents.noneHint")}</span>}>
                  {t("guard.incidents.noneLead")}
                </EmptyState>
              </Card>
            );
          return list.map((i) => <IncidentCard key={i.id} incident={i} canWrite={canWrite} onRelease={() => setReleasing(i)} onRestore={onRestore} />);
        }}
      </Loaded>
      <Dialog open={releasing !== null} onOpenChange={(o) => !o && setReleasing(null)}>
        {releasing && <ReleaseDialog incident={releasing} onClose={() => setReleasing(null)} />}
      </Dialog>
    </AppSection>
  );
}
