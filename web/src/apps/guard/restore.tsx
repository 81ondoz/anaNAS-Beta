// SPDX-License-Identifier: AGPL-3.0-only

// The guided restore: pick a snapshot (usually the one an incident holds from before the first
// suspicious change), see what changed in the share since, choose what to bring back, and start the job. It runs
// with the caller's linked NAS account (invariant 7); files the ransomware added are left for the Files app.
import { RotateCcw } from "lucide-react";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";
import { JobDialog, reportError, useCan } from "@/shell/centres";
import { Button } from "@/ui/button";
import { Banner, Badge, EmptyState, Skeleton, StatusBadge, type Status } from "@/ui/feedback";
import { Checkbox, Field, Input, Select } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { ConfirmDialog } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { restore, restorePoints, useChanges, useGuard, when, type GuardChange } from "./api";

const changeTone: Record<GuardChange["change"], Status> = { modified: "warn", removed: "crit", renamed: "warn", added: "idle" };
/** What the snapshot has: an added path did not exist then, so there is nothing to bring back. */
const restorable = (c: GuardChange) => c.change !== "added";
const OTHER = "__other";

function Changes({ snapshot }: { snapshot: string }) {
  const { t } = useTranslation();
  const canWrite = useCan("guard.write");
  const changes = useChanges(snapshot);
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [confirm, setConfirm] = useState(false);
  const [job, setJob] = useState<string | null>(null);
  const list = useMemo(() => changes.data?.changes ?? [], [changes.data]);
  const candidates = list.filter(restorable).map((c) => c.path);
  const all = candidates.length > 0 && candidates.every((p) => picked.has(p));

  if (changes.isPending) return <Skeleton className="h-40" />;
  if (changes.isError) return <Banner status="crit" title={t("guard.restore.failed")}>{errorMessage(changes.error)}</Banner>;
  const c = changes.data;

  const toggle = (p: string, on: boolean) => {
    const next = new Set(picked);
    if (on) next.add(p);
    else next.delete(p);
    setPicked(next);
  };

  return (
    <>
      <Card
        title={c.share ? t("guard.restore.changesIn", { share: c.share }) : t("guard.restore.changesOf", { dataset: c.dataset })}
        aside={<span className="text-xs text-muted">{t("guard.restore.count", { count: list.length })}</span>}
        flush
      >
        {c.truncated && <Banner className="mx-4 mb-3" status="warn" title={t("guard.restore.truncated")} />}
        {list.length === 0 ? (
          <p className="px-4 pb-4 text-[13px] text-muted">{t("guard.restore.noChanges")}</p>
        ) : (
          <Table aria-label={t("guard.restore.changes")}>
            <thead>
              <tr>
                <Th className="w-10">
                  <Checkbox label={<span className="sr-only">{t("guard.restore.all")}</span>} checked={all} disabled={!canWrite || candidates.length === 0} onCheckedChange={(v) => setPicked(v === true ? new Set(candidates) : new Set())} />
                </Th>
                <Th>{t("guard.restore.path")}</Th>
                <Th>{t("guard.restore.change")}</Th>
              </tr>
            </thead>
            <tbody>
              {list.map((x) => (
                <Tr key={`${x.change}:${x.path}`} selected={picked.has(x.path)}>
                  <Td>
                    {restorable(x) && (
                      <Checkbox label={<span className="sr-only">{x.path}</span>} disabled={!canWrite} checked={picked.has(x.path)} onCheckedChange={(v) => toggle(x.path, v === true)} />
                    )}
                  </Td>
                  <Td mono className="break-all">
                    {x.path}
                    {x.type === "directory" && "/"}
                    {x.new_path && <span className="block font-sans text-xs text-muted">{t("guard.restore.now", { path: x.new_path })}</span>}
                  </Td>
                  <Td>
                    <span className="flex flex-wrap items-center gap-1.5">
                      <StatusBadge status={changeTone[x.change]}>{t(`guard.restore.kind.${x.change}`)}</StatusBadge>
                      {x.type !== "file" && <Badge>{t(`guard.restore.type.${x.type}`)}</Badge>}
                    </span>
                  </Td>
                </Tr>
              ))}
            </tbody>
          </Table>
        )}
      </Card>
      {list.some((x) => x.change === "added") && <Banner status="info" title={t("guard.restore.added")}>{t("guard.restore.addedLead")}</Banner>}
      {canWrite && (
        <div className="flex items-center justify-end gap-3">
          <span className="text-[13px] text-muted">{t("guard.restore.picked", { count: picked.size })}</span>
          <Button variant="primary" disabled={picked.size === 0 || picked.size > 1000} onClick={() => setConfirm(true)}>
            <RotateCcw />
            {t("guard.restore.start")}
          </Button>
        </div>
      )}
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        danger
        title={t("guard.restore.confirmTitle", { count: picked.size })}
        confirmLabel={t("guard.restore.confirm")}
        onConfirm={async () => {
          try {
            const j = await restore(c.snapshot, [...picked]);
            setPicked(new Set());
            setJob(j.id);
          } catch (e) {
            reportError(e);
            throw e;
          }
        }}
      >
        <p>{t("guard.restore.confirmLead", { snapshot: c.snapshot })}</p>
        <p className="text-muted">{t("guard.restore.confirmAccount")}</p>
      </ConfirmDialog>
      <JobDialog id={job} onClose={() => setJob(null)} />
    </>
  );
}

export function Restore({ initial }: { initial: string | null }) {
  const { t } = useTranslation();
  const state = useGuard();
  const points = restorePoints(state.data?.host?.incidents ?? []);
  // Until the user picks one, the choice follows the held snapshots as they load.
  const [picked, setChoice] = useState<string | null>(initial);
  const choice = picked ?? points.find((p) => !p.fresh)?.snapshot ?? OTHER;
  const [other, setOther] = useState("");
  const [shown, setShown] = useState<string | null>(initial);
  const target = choice === OTHER ? other.trim() : choice;
  const valid = /^[^@\s]+@[^@\s]+$/.test(target);

  const options = [
    ...points.map((p) => ({
      value: p.snapshot,
      label: `${p.snapshot} · ${p.fresh ? t("guard.incidents.fresh") : t("guard.incidents.before")} · ${when(p.incident.opened)}`,
    })),
    { value: OTHER, label: t("guard.restore.other") },
  ];
  // The same snapshot may be held by two incidents: offer it once.
  const unique = options.filter((o, i) => options.findIndex((x) => x.value === o.value) === i);

  return (
    <AppSection title={t("guard.restore.title")} description={t("guard.restore.lead")}>
      <Card title={t("guard.restore.from")}>
        <div className="flex flex-col gap-4">
          <Field label={t("guard.restore.snapshot")} hint={points.length ? t("guard.restore.snapshotHelp") : t("guard.restore.noPoints")}>
            <Select value={choice} onValueChange={setChoice} options={unique} />
          </Field>
          {choice === OTHER && (
            <Field label={t("guard.restore.otherLabel")} hint={t("guard.restore.otherHelp")} error={other && !valid ? t("guard.restore.badSnapshot") : undefined}>
              <Input mono value={other} onChange={(e) => setOther(e.target.value)} placeholder="tank/docs@daily-2026-11-24" spellCheck={false} />
            </Field>
          )}
          <div className="flex justify-end">
            <Button variant="primary" disabled={!valid} onClick={() => setShown(target)}>
              {t("guard.restore.show")}
            </Button>
          </div>
        </div>
      </Card>
      {shown ? (
        <Changes key={shown} snapshot={shown} />
      ) : (
        <Card>
          <EmptyState icon={RotateCcw} title={t("guard.restore.pick")} action={<span />}>
            {t("guard.restore.pickLead")}
          </EmptyState>
        </Card>
      )}
    </AppSection>
  );
}
