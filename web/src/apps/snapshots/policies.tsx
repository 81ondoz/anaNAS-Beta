// SPDX-License-Identifier: AGPL-3.0-only

// Schedules: how many hourly, daily, weekly and monthly snapshots anaNAS keeps of a dataset. The scheduler takes
// them and deletes the ones beyond the count; it never touches a snapshot it did not take.
import { CalendarClock, MoreHorizontal, Pencil, Plus, Trash2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, useDatasets, usePolicies, write, type Dataset, type Policy } from "@/api/client";
import i18n from "@/i18n";
import { errorMessage } from "@/lib/format";
import { reportError, useIsAdmin } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, EmptyState, StatusBadge } from "@/ui/feedback";
import { Switch } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

const classes = ["hourly", "daily", "weekly", "monthly"] as const;
type Class = (typeof classes)[number];
const limits: Record<Class, number> = { hourly: 720, daily: 366, weekly: 104, monthly: 120 };

/** "Keeps 24 hourly, 7 daily and 4 weekly snapshots of tank/media and the datasets inside it." */
function useSummary() {
  const { t } = useTranslation();
  return (p: Policy) => {
    const parts = classes.filter((c) => p[c] > 0).map((c) => t(`snapshots.policy.part.${c}`, { count: p[c] }));
    if (parts.length === 0) return t("snapshots.policy.keepsNothing");
    const list = new Intl.ListFormat(i18n.language, { type: "conjunction" }).format(parts);
    return t(p.recursive ? "snapshots.policy.keepsRecursive" : "snapshots.policy.keeps", { list, dataset: p.dataset });
  };
}

const save = (p: Policy) => write("/snapshots/policies", { method: "PUT", body: p }, ["policies", "assistant"]);

/** The server refuses a schedule that overlaps a recursive one above or below it; say that, not "invalid values". */
function reportSaveError(e: unknown) {
  if (e instanceof ApiError && e.code === "invalid_params") toast({ tone: "crit", title: i18n.t("snapshots.policy.refused"), description: i18n.t("snapshots.policy.refusedBody") });
  else reportError(e);
}

const policyOf = (dataset: string, v: FormValues): Policy => ({
  dataset,
  recursive: v.recursive === true,
  enabled: v.enabled === true,
  hourly: Number(v.hourly) || 0,
  daily: Number(v.daily) || 0,
  weekly: Number(v.weekly) || 0,
  monthly: Number(v.monthly) || 0,
});

/** The schedule, described once: the dataset, then how many of each kind; the switches are advanced. */
function PolicyDialog({ policy, datasets, taken, onClose }: { policy?: Policy; datasets: Dataset[]; taken: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const summary = useSummary();
  const free = datasets.filter((d) => !taken.includes(d.name));
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    steps: policy ? undefined : [{ id: "dataset", title: t("snapshots.policy.stepDataset") }, { id: "keep", title: t("snapshots.policy.stepKeep"), description: t("snapshots.policy.keepHint") }],
    fields: [
      ...(policy
        ? []
        : [
            {
              key: "dataset",
              level: "basic" as const,
              kind: "select" as const,
              step: "dataset",
              mono: true,
              label: t("snapshots.dataset"),
              help: free.length === 0 ? t("snapshots.policy.allTaken") : t("snapshots.policy.datasetHelp"),
              default: free[0]?.name ?? "",
              options: free.map((d) => ({ value: d.name, label: d.name })),
              validate: (v: unknown) => (v === "" ? t("snapshots.policy.allTaken") : undefined),
            },
          ]),
      ...classes.map((c) => ({
        key: c,
        level: "basic" as const,
        kind: "text" as const,
        step: "keep",
        label: t(`snapshots.class.${c}`),
        help: t(`snapshots.policy.classHelp.${c}`),
        example: String({ hourly: 24, daily: 7, weekly: 4, monthly: 6 }[c]),
        default: String(policy?.[c] ?? { hourly: 24, daily: 7, weekly: 4, monthly: 6 }[c]),
        validate: (v: unknown) => (/^\d+$/.test(String(v)) && Number(v) <= limits[c] ? undefined : t("snapshots.policy.range", { max: limits[c] })),
      })),
      { key: "recursive", level: "advanced", kind: "switch", label: t("snapshots.policy.recursive"), help: t("snapshots.policy.recursiveHint"), default: policy?.recursive ?? true },
      { key: "enabled", level: "advanced", kind: "switch", label: t("snapshots.policy.enabled"), help: t("snapshots.policy.enabledHint"), default: policy?.enabled ?? true },
    ],
    summary: (v) =>
      classes.every((c) => /^\d+$/.test(String(v[c]))) && (policy || v.dataset !== "") ? (
        <p className="rounded-lg bg-sunken p-3.5 text-[13px] text-fg" aria-live="polite">
          {summary(policyOf(policy?.dataset ?? String(v.dataset), v))} {t(v.enabled === true ? "snapshots.policy.manualSafe" : "snapshots.policy.paused")}
        </p>
      ) : null,
  };
  const [start] = useState(() => formDefaults(spec));

  return (
    <FormDialog
      spec={spec}
      title={policy ? t("snapshots.policy.editTitle") : t("snapshots.policy.newTitle")}
      description={policy ? <code>{policy.dataset}</code> : t("snapshots.policy.dialogLead")}
      submitLabel={t("snapshots.policy.save")}
      initial={start}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const next = policyOf(policy?.dataset ?? String(v.dataset), v);
        try {
          await save(next);
          toast({ tone: "ok", title: t("snapshots.policy.saved"), description: next.dataset });
          onClose();
        } catch (e) {
          setError(e instanceof ApiError && e.code === "invalid_params" ? t("snapshots.policy.refusedBody") : errorMessage(e));
          throw e;
        }
      }}
    >
      {policy && <p className="text-[13px] text-muted">{t("snapshots.policy.dialogLead")}</p>}
    </FormDialog>
  );
}

export function Policies() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const policies = usePolicies();
  const datasets = useDatasets().data ?? [];
  const summary = useSummary();
  const [editing, setEditing] = useState<Policy | "new" | null>(null);
  useIntent("snapshots", ["new-policy"], () => setEditing("new"));
  const [deleting, setDeleting] = useState<Policy | null>(null);

  const remove = async () => {
    if (!deleting) return;
    try {
      await write(`/snapshots/policies?dataset=${encodeURIComponent(deleting.dataset)}`, { method: "DELETE" }, ["policies"]);
      toast({ tone: "ok", title: t("snapshots.policy.deleted"), description: deleting.dataset });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  const add = admin ? (
    <Button variant="primary" onClick={() => setEditing("new")}>
      <Plus />
      {t("snapshots.policy.add")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("snapshots.policy.title")} description={t("snapshots.policy.lead")} action={policies.data?.length ? add : null}>
      <Loaded query={policies}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={CalendarClock} title={t("snapshots.policy.none")} action={add ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                {t("snapshots.policy.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <Card flush>
              <Table>
                <thead>
                  <tr>
                    <Th>{t("snapshots.dataset")}</Th>
                    {classes.map((c) => (
                      <Th key={c} numeric>
                        {t(`snapshots.class.${c}`)}
                      </Th>
                    ))}
                    <Th>{t("snapshots.policy.state")}</Th>
                    {admin && (
                      <Th>
                        <span className="sr-only">{t("common.actions")}</span>
                      </Th>
                    )}
                  </tr>
                </thead>
                <tbody>
                  {list.map((p) => (
                    <Tr key={p.dataset} title={summary(p)}>
                      <Td>
                        <span className="flex items-center gap-2">
                          <code className="text-xs">{p.dataset}</code>
                          {p.recursive && <Badge>{t("snapshots.policy.recursiveBadge")}</Badge>}
                        </span>
                      </Td>
                      {classes.map((c) => (
                        <Td key={c} numeric className={p[c] ? undefined : "text-subtle"}>
                          {p[c] || "—"}
                        </Td>
                      ))}
                      <Td>
                        {admin ? (
                          <Switch
                            className="w-fit items-center gap-2"
                            label={<span className="text-[13px] text-muted">{t(p.enabled ? "snapshots.policy.on" : "snapshots.policy.off")}</span>}
                            aria-label={t("snapshots.policy.toggle", { dataset: p.dataset })}
                            checked={p.enabled}
                            onCheckedChange={(enabled) => void save({ ...p, enabled }).catch(reportSaveError)}
                          />
                        ) : (
                          <StatusBadge status={p.enabled ? "ok" : "idle"}>{t(p.enabled ? "snapshots.policy.on" : "snapshots.policy.off")}</StatusBadge>
                        )}
                      </Td>
                      {admin && (
                        <Td className="w-0 pr-2">
                          <Menu>
                            <MenuTrigger asChild>
                              <IconButton label={t("snapshots.policy.actions", { dataset: p.dataset })} size="icon-sm">
                                <MoreHorizontal />
                              </IconButton>
                            </MenuTrigger>
                            <MenuContent>
                              <MenuItem icon={Pencil} onSelect={() => setEditing(p)}>
                                {t("snapshots.policy.edit")}
                              </MenuItem>
                              <MenuSeparator />
                              <MenuItem icon={Trash2} danger onSelect={() => setDeleting(p)}>
                                {t("snapshots.policy.delete")}
                              </MenuItem>
                            </MenuContent>
                          </Menu>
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

      <Dialog open={editing !== null} onOpenChange={(open) => !open && setEditing(null)}>
        {editing && <PolicyDialog policy={editing === "new" ? undefined : editing} datasets={datasets} taken={policies.data?.map((p) => p.dataset) ?? []} onClose={() => setEditing(null)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("snapshots.policy.deleteTitle")}
        confirmLabel={t("snapshots.policy.deleteConfirm")}
        danger
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{t("snapshots.policy.deleteBody", { dataset: deleting.dataset })}</p>
            <p className="text-[13px] text-muted">{t("snapshots.policy.deleteKept")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
