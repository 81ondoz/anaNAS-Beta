// SPDX-License-Identifier: AGPL-3.0-only

// Lock dates: before the date the agent refuses to destroy or roll back the dataset and the
// ones below it, to destroy any of their snapshots and to release their held snapshots. A date can only be moved
// later, so the dialog offers only later days and says that it cannot be undone.
import { CalendarClock } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";
import { useCan } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Banner, EmptyState, StatusBadge } from "@/ui/feedback";
import { Field, Input } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Dialog, DialogContent, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { day, lockDataset, useGuard, type GuardDataset } from "./api";

const isoDay = (d: Date) => d.toISOString().slice(0, 10);

/** The first day that may be chosen: tomorrow, or the day after the date in force. */
function firstDay(ds: GuardDataset): string {
  const tomorrow = new Date(Date.now() + 86400_000);
  const after = ds.lock_until ? new Date(new Date(ds.lock_until).getTime() + 86400_000) : tomorrow;
  return isoDay(after > tomorrow ? after : tomorrow);
}

const lastDay = () => {
  const d = new Date();
  d.setUTCFullYear(d.getUTCFullYear() + 100);
  d.setUTCDate(d.getUTCDate() - 1);
  return isoDay(d);
};

function LockDialog({ dataset, onClose }: { dataset: GuardDataset; onClose: () => void }) {
  const { t } = useTranslation();
  const min = firstDay(dataset);
  const max = lastDay();
  const [value, setValue] = useState(min);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const valid = /^\d{4}-\d{2}-\d{2}$/.test(value) && value >= min && value <= max;

  const submit = async () => {
    setBusy(true);
    setError(undefined);
    try {
      // The end of the chosen day in UTC: the lock holds for the whole of it.
      const r = await lockDataset(dataset.name, `${value}T23:59:59Z`);
      toast({ tone: "ok", title: t("guard.locks.done", { name: r.dataset, date: day(r.lock_until) }) });
      onClose();
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <DialogContent
      title={dataset.lock_until ? t("guard.locks.extendTitle", { name: dataset.name }) : t("guard.locks.setTitle", { name: dataset.name })}
      description={t("guard.locks.dialogLead")}
      footer={
        <>
          <Button onClick={onClose} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button variant="danger" loading={busy} disabled={!valid || typed !== dataset.name} onClick={() => void submit()}>
            {t("guard.locks.confirm")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4 text-sm">
        {dataset.lock_until && <p className="text-[13px] text-muted">{t("guard.locks.current", { date: day(dataset.lock_until) })}</p>}
        <Field label={t("guard.locks.until")} hint={t("guard.locks.untilHelp", { min: day(`${min}T00:00:00Z`) })} error={value && !valid ? t("guard.locks.badDate") : undefined}>
          <Input type="date" min={min} max={max} value={value} onChange={(e) => setValue(e.target.value)} />
        </Field>
        <Banner status="warn" title={t("guard.locks.noUndo")}>{t("guard.locks.noUndoLead")}</Banner>
        <Field label={t("confirm.typeName", { name: dataset.name })}>
          <Input mono value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} placeholder={dataset.name} />
        </Field>
        {error && (
          <p role="alert" className="text-[13px] text-crit-text">
            {error}
          </p>
        )}
      </div>
    </DialogContent>
  );
}

export function Locks() {
  const { t } = useTranslation();
  const state = useGuard();
  const canWrite = useCan("guard.write");
  const [editing, setEditing] = useState<GuardDataset | null>(null);
  return (
    <AppSection title={t("guard.locks.title")} description={t("guard.locks.lead")}>
      <Loaded query={state}>
        {(s) => {
          const list = s.datasets.filter((d) => !d.root);
          if (list.length === 0)
            return (
              <Card>
                <EmptyState icon={CalendarClock} title={t("guard.locks.none")} action={<span />}>
                  {t("guard.locks.noneLead")}
                </EmptyState>
              </Card>
            );
          return (
            <Table aria-label={t("guard.locks.title")}>
              <thead>
                <tr>
                  <Th>{t("guard.locks.dataset")}</Th>
                  <Th>{t("guard.locks.shares")}</Th>
                  <Th>{t("guard.locks.until")}</Th>
                  {canWrite && <Th className="w-40"><span className="sr-only">{t("common.actions")}</span></Th>}
                </tr>
              </thead>
              <tbody>
                {list.map((d) => {
                  const locked = !!d.lock_until && new Date(d.lock_until).getTime() > Date.now();
                  return (
                    <Tr key={d.name} data-dataset={d.name}>
                      <Td mono>{d.name}</Td>
                      <Td>{d.shares.length ? d.shares.join(", ") : "—"}</Td>
                      <Td>{locked ? <StatusBadge status="info">{t("guard.locks.lockedUntil", { date: day(d.lock_until!) })}</StatusBadge> : <span className="text-muted">{t("guard.locks.notLocked")}</span>}</Td>
                      {canWrite && (
                        <Td className="text-right">
                          <Button size="sm" onClick={() => setEditing(d)}>
                            {locked ? t("guard.locks.extend") : t("guard.locks.set")}
                          </Button>
                        </Td>
                      )}
                    </Tr>
                  );
                })}
              </tbody>
            </Table>
          );
        }}
      </Loaded>
      <Dialog open={editing !== null} onOpenChange={(o) => !o && setEditing(null)}>
        {editing && <LockDialog dataset={editing} onClose={() => setEditing(null)} />}
      </Dialog>
    </AppSection>
  );
}
