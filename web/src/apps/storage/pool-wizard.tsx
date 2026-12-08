// SPDX-License-Identifier: AGPL-3.0-only

// The pool wizard. Three jobs, one shape: create a pool from free disks; attach a disk to make a mirror; replace
// a disk. Disks are named only by their /dev/disk/by-id link, which survives a reboot.
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useFreeDisks, usePools, write, type FreeDisk } from "@/api/client";
import { errorMessage, formatBytes } from "@/lib/format";
import { reportError } from "@/shell/centres";
import { Button } from "@/ui/button";
import { cn } from "@/ui/cn";
import { FormDialog, formDefaults, type FormSpec, type FormValues } from "@/ui/described-form";
import { Banner, type Status } from "@/ui/feedback";
import { Checkbox, RadioCards } from "@/ui/form";
import { Heading } from "@/ui/heading";
import { DetailList, Stepper } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Dialog, DialogContent, toast } from "@/ui/overlay";
import { DiskBay, VdevGroup } from "@/ui/vdev";

import { WipeButton, WipeDialog } from "./wipe";

export type WizardTarget = { mode: "create" } | { mode: "attach" | "replace"; pool: string; device: string };

/** Pool → the disk data is being copied onto, so the pool card can mark it while the resilver runs. */
export const resilverTargets = new Map<string, string>();

export const layouts = ["single", "mirror", "raidz1", "raidz2", "raidz3"] as const;
export type Layout = (typeof layouts)[number];

const parity: Record<Layout, number> = { single: 0, mirror: 0, raidz1: 1, raidz2: 2, raidz3: 3 };
const minDisks: Record<Layout, number> = { single: 1, mirror: 2, raidz1: 3, raidz2: 4, raidz3: 5 };

/** What a layout gives with these disks. ZFS sizes every disk of a group as the smallest one. */
export function layoutFacts(layout: Layout, sizes: number[]): { fits: boolean; usable: number; survives: number } {
  const n = sizes.length;
  const smallest = n ? Math.min(...sizes) : 0;
  const fits = layout === "single" ? n === 1 : n >= minDisks[layout];
  if (layout === "single") return { fits, usable: smallest, survives: 0 };
  if (layout === "mirror") return { fits, usable: smallest, survives: Math.max(0, n - 1) };
  return { fits, usable: Math.max(0, n - parity[layout]) * smallest, survives: parity[layout] };
}

if (import.meta.env.DEV) {
  const f = (l: Layout, s: number[]) => JSON.stringify(layoutFacts(l, s));
  console.assert(f("mirror", [4, 3]) === '{"fits":true,"usable":3,"survives":1}', "mirror");
  console.assert(f("raidz2", [4, 4, 4, 4, 2]) === '{"fits":true,"usable":6,"survives":2}', "raidz2");
  console.assert(!layoutFacts("single", [1, 1]).fits && !layoutFacts("raidz1", [1, 1]).fits, "fits");
}

const defaultLayout = (n: number): Layout => (n <= 1 ? "single" : n === 2 ? "mirror" : n <= 4 ? "raidz1" : "raidz2");

const poolName = /^[A-Za-z][A-Za-z0-9_.:-]{0,254}$/;

function diskTitle(d: FreeDisk, unknown: string) {
  return `${d.model?.trim() || unknown} · ${formatBytes(d.size_bytes)}`;
}

/** The disks that cannot be chosen, each with the reason, so nobody wonders where a disk went. */
function Unavailable({ disks }: { disks: FreeDisk[] }) {
  const { t } = useTranslation();
  const [wiping, setWiping] = useState<FreeDisk | null>(null);
  if (disks.length === 0) return null;
  return (
    <div>
      <Heading className="mb-1.5 text-xs font-medium text-muted">{t("storage.wizard.unavailable", { count: disks.length })}</Heading>
      <ul className="flex flex-col divide-y divide-border rounded-lg border border-border text-[13px]">
        {disks.map((d) => (
          <li key={d.id} className="flex flex-wrap items-baseline justify-between gap-x-3 px-3 py-2">
            <span className="min-w-0 truncate text-muted">
              <code className="text-xs">{d.dev}</code> · {diskTitle(d, t("storage.disk.unknownModel"))}
            </span>
            <span className="flex items-center gap-2 text-xs text-subtle">
              {t(`storage.disk.reason.${d.reason ?? "in_use"}`)}
              <WipeButton disk={d} onWipe={setWiping} />
            </span>
          </li>
        ))}
      </ul>
      <WipeDialog disk={wiping} onClose={() => setWiping(null)} />
    </div>
  );
}

function NoFreeDisk() {
  const { t } = useTranslation();
  return (
    <Banner status="info" title={t("storage.wizard.noFree")}>
      {t("storage.wizard.noFreeBody")}
    </Banner>
  );
}

function Outcome({ usable, survives }: { usable: number; survives: number }) {
  const { t } = useTranslation();
  return (
    <dl className="grid grid-cols-2 gap-3 rounded-lg bg-sunken p-3.5" aria-live="polite">
      <div>
        <dt className="text-xs text-muted">{t("storage.wizard.usable")}</dt>
        <dd className="tabular text-lg font-semibold tracking-tight text-fg">{t("storage.wizard.about", { size: formatBytes(usable) })}</dd>
      </div>
      <div>
        <dt className="text-xs text-muted">{t("storage.wizard.protection")}</dt>
        <dd className={cn("text-lg font-semibold tracking-tight", survives === 0 ? "text-warn-text" : "text-fg")}>{t("storage.wizard.survives", { count: survives })}</dd>
      </div>
    </dl>
  );
}

function Footer({ step, last, canNext, busy, submitLabel, onBack, onNext, onSubmit }: { step: number; last: number; canNext: boolean; busy: boolean; submitLabel: string; onBack: () => void; onNext: () => void; onSubmit: () => void }) {
  const { t } = useTranslation();
  return (
    <>
      <Button variant="ghost" className="mr-auto" disabled={step === 0 || busy} onClick={onBack}>
        {t("common.back")}
      </Button>
      {step < last ? (
        <Button variant="primary" disabled={!canNext} onClick={onNext}>
          {t("common.next")}
        </Button>
      ) : (
        <Button variant="primary" loading={busy} disabled={!canNext} onClick={onSubmit}>
          {submitLabel}
        </Button>
      )}
    </>
  );
}

const changed = ["pools", "free-disks", "disks", "datasets"];

/** The pool, described once: the disks, then the name and the layout; the outcome is shown as values change. */
function usePoolSpec(disks: FreeDisk[], existing: string[]): FormSpec {
  const { t } = useTranslation();
  const free = disks.filter((d) => d.free);
  const chosenOf = (v: FormValues) => free.filter((d) => (v.disks as string[]).includes(d.id));
  const layoutOf = (v: FormValues): Layout => {
    const sizes = chosenOf(v).map((d) => d.size_bytes);
    const choice = v.layout as Layout | "";
    return choice && layoutFacts(choice, sizes).fits ? choice : defaultLayout(sizes.length);
  };
  return {
    steps: [
      { id: "disks", title: t("storage.wizard.stepDisks"), description: t("storage.wizard.stepDisksLead") },
      { id: "layout", title: t("storage.wizard.stepLayout"), description: t("storage.wizard.stepLayoutLead") },
    ],
    fields: [
      {
        key: "disks",
        level: "basic",
        kind: "custom",
        step: "disks",
        label: t("storage.wizard.pickDisks"),
        help: t("storage.wizard.pickDisksHelp"),
        default: [],
        describe: (v) => t("storage.wizard.diskCount", { count: (v as string[]).length }),
        validate: (v) => ((v as string[]).length === 0 ? t("storage.wizard.pickOne") : undefined),
        render: (value, _all, set) => {
          const picked = value as string[];
          return (
            <div className="flex flex-col gap-2">
              {free.length === 0 && <NoFreeDisk />}
              {free.map((d) => (
                <Checkbox
                  key={d.id}
                  className={cn("rounded-lg border p-3 transition-colors duration-150", picked.includes(d.id) ? "border-accent bg-accent-soft" : "border-border bg-surface")}
                  label={diskTitle(d, t("storage.disk.unknownModel"))}
                  description={<code className="text-xs break-all">{d.id}</code>}
                  checked={picked.includes(d.id)}
                  onCheckedChange={(on) => set(on === true ? [...picked, d.id] : picked.filter((id) => id !== d.id))}
                />
              ))}
              <Unavailable disks={disks.filter((d) => !d.free)} />
            </div>
          );
        },
      },
      {
        key: "name",
        level: "basic",
        kind: "text",
        step: "layout",
        mono: true,
        label: t("storage.wizard.name"),
        help: t("storage.wizard.nameHint"),
        example: "tank",
        default: existing.includes("tank") ? "" : "tank",
        validate: (v) =>
          v === "" ? t("storage.wizard.nameNeeded") : !poolName.test(String(v)) ? t("storage.wizard.nameInvalid") : existing.includes(String(v)) ? t("storage.wizard.nameTaken") : undefined,
      },
      {
        key: "layout",
        level: "basic",
        kind: "custom",
        step: "layout",
        label: t("storage.wizard.layout"),
        help: t("storage.wizard.layoutHelp"),
        default: "",
        describe: (v) => (v === "" ? t("storage.wizard.layoutAuto") : t(`storage.layout.${v as Layout}`)),
        render: (_value, all, set) => {
          const sizes = chosenOf(all).map((d) => d.size_bytes);
          const n = sizes.length;
          return (
            <RadioCards<Layout>
              label={t("storage.wizard.layout")}
              value={layoutOf(all)}
              onValueChange={set}
              options={layouts.map((l) => {
                const f = layoutFacts(l, sizes);
                return {
                  value: l,
                  disabled: !f.fits,
                  label: t(`storage.layout.${l}`),
                  description: (
                    <>
                      {t(`storage.layoutBody.${l}`)}{" "}
                      <span className={f.fits ? "font-medium text-fg" : "text-warn-text"}>
                        {f.fits
                          ? `${t("storage.wizard.aboutUsable", { size: formatBytes(f.usable) })} · ${t("storage.wizard.survives", { count: f.survives })}`
                          : l === "single"
                            ? t("storage.wizard.needsOne", { count: n })
                            : t("storage.wizard.needs", { count: minDisks[l], have: n })}
                      </span>
                    </>
                  ),
                };
              })}
            />
          );
        },
      },
    ],
    summary: (v) => {
      const chosen = chosenOf(v);
      if (chosen.length === 0) return null;
      const layout = layoutOf(v);
      const facts = layoutFacts(layout, chosen.map((d) => d.size_bytes));
      return (
        <div className="flex flex-col gap-4">
          <Outcome usable={facts.usable} survives={facts.survives} />
          <VdevGroup
            label={t(`storage.layout.${layout}`)}
            caption={String(v.name)}
            note={t("storage.wizard.survives", { count: facts.survives })}
            status={facts.survives === 0 ? "warn" : "ok"}
            statusLabel={t("storage.wizard.new")}
          >
            {chosen.map((d) => (
              <DiskBay key={d.id} status="idle" statusLabel={t("storage.wizard.new")} name={<code className="text-xs">{d.id}</code>}>
                <span className="text-xs text-muted">{diskTitle(d, t("storage.disk.unknownModel"))}</span>
              </DiskBay>
            ))}
          </VdevGroup>
          {facts.survives === 0 && (
            <Banner status="warn" title={t("storage.wizard.singleWarn")}>
              {t("storage.wizard.singleWarnBody")}
            </Banner>
          )}
          <p className="text-[13px] text-muted">{t("storage.wizard.createNote")}</p>
        </div>
      );
    },
  };
}

function Create({ disks, onClose }: { disks: FreeDisk[]; onClose: () => void }) {
  const { t } = useTranslation();
  const existing = usePools().data?.map((p) => p.name) ?? [];
  const spec = usePoolSpec(disks, existing);
  const [error, setError] = useState<string>();
  const [initial] = useState(() => formDefaults(spec));

  return (
    <FormDialog
      spec={spec}
      size="lg"
      title={t("storage.wizard.createTitle")}
      description={t("storage.wizard.createLead")}
      submitLabel={t("storage.wizard.createSubmit")}
      initial={initial}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const chosen = disks.filter((d) => d.free && (v.disks as string[]).includes(d.id));
        const sizes = chosen.map((d) => d.size_bytes);
        const choice = v.layout as Layout | "";
        const layout = choice && layoutFacts(choice, sizes).fits ? choice : defaultLayout(sizes.length);
        const name = String(v.name);
        try {
          await write("/storage/pools", { body: { name, layout, disks: chosen.map((d) => d.id) } }, [...changed, "assistant"]);
          toast({ tone: "ok", title: t("storage.wizard.created", { name }), description: t("storage.wizard.createdBody") });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

function AddDisk({ target, disks, onClose }: { target: Exclude<WizardTarget, { mode: "create" }>; disks: FreeDisk[]; onClose: () => void }) {
  const { t } = useTranslation();
  const [step, setStep] = useState(0);
  const [disk, setDisk] = useState("");
  const [busy, setBusy] = useState(false);
  const free = disks.filter((d) => d.free);
  const chosen = free.find((d) => d.id === disk);
  const k = `storage.wizard.${target.mode}` as const;
  const bay = (id: string, status: Status, label: string, detail?: string) => (
    <DiskBay status={status} statusLabel={label} name={<code className="text-xs">{id}</code>}>
      <span className="text-xs text-muted">{detail ? `${label} · ${detail}` : label}</span>
    </DiskBay>
  );

  const submit = async () => {
    setBusy(true);
    try {
      await write(`/storage/pools/${target.pool}/${target.mode}`, { body: { device: target.device, disk } }, changed);
      resilverTargets.set(target.pool, disk);
      toast({ tone: "info", title: t(`${k}.started`, { pool: target.pool }), description: t("storage.wizard.resilverBody") });
      onClose();
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <DialogContent
      size="lg"
      title={t(`${k}.title`, { pool: target.pool })}
      description={t(`${k}.lead`)}
      footer={<Footer step={step} last={1} canNext={Boolean(chosen)} busy={busy} submitLabel={t(`${k}.submit`)} onBack={() => setStep(0)} onNext={() => setStep(1)} onSubmit={submit} />}
    >
      <div className="flex flex-col gap-5">
        <Stepper label={t(`${k}.title`, { pool: target.pool })} steps={[t("storage.wizard.stepDisk"), t("storage.wizard.stepReview")]} current={step} />

        {step === 0 && (
          <div className="flex flex-col gap-4">
            {free.length === 0 ? (
              <NoFreeDisk />
            ) : (
              <RadioCards
                label={t("storage.wizard.pickDisk")}
                value={disk}
                onValueChange={setDisk}
                options={free.map((d) => ({ value: d.id, label: diskTitle(d, t("storage.disk.unknownModel")), description: <code className="text-xs break-all">{d.id}</code> }))}
              />
            )}
            <Unavailable disks={disks.filter((d) => !d.free)} />
          </div>
        )}

        {step === 1 && chosen && (
          <div className="flex flex-col gap-4">
            <VdevGroup
              label={t(target.mode === "attach" ? "storage.layout.mirror" : "storage.vdev.replacing")}
              caption={target.pool}
              status="info"
              statusLabel={t("storage.wizard.afterwards")}
            >
              {bay(target.device, target.mode === "attach" ? "ok" : "idle", t(target.mode === "attach" ? "storage.wizard.stays" : "storage.wizard.leaves"))}
              {bay(chosen.id, "info", t("storage.wizard.new"), diskTitle(chosen, t("storage.disk.unknownModel")))}
            </VdevGroup>
            <DetailList
              items={[
                { label: t("storage.wizard.pool"), value: target.pool, mono: true },
                { label: t(`${k}.device`), value: target.device, mono: true },
                { label: t("storage.wizard.newDisk"), value: chosen.id, mono: true },
              ]}
            />
            <Banner status="info" title={t(`${k}.what`)}>
              {t("storage.wizard.resilverNote")}
            </Banner>
          </div>
        )}
      </div>
    </DialogContent>
  );
}

export function PoolWizard({ target, onClose }: { target: WizardTarget | null; onClose: () => void }) {
  const { t } = useTranslation();
  const disks = useFreeDisks();
  return (
    <Dialog open={target !== null} onOpenChange={(open) => !open && onClose()}>
      {target &&
        (disks.data ? (
          target.mode === "create" ? (
            <Create disks={disks.data} onClose={onClose} />
          ) : (
            <AddDisk target={target} disks={disks.data} onClose={onClose} />
          )
        ) : (
          <DialogContent size="lg" title={t("storage.wizard.loading")}>
            <Loaded query={disks}>{() => null}</Loaded>
          </DialogContent>
        ))}
    </Dialog>
  );
}
