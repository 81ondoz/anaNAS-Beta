// SPDX-License-Identifier: AGPL-3.0-only

// The setup assistant of after the first run, administrators are led from the disks to a working share,
// then a NAS user and the protection steps. Each step links into the app that does it (or, for the pool, draws the
// pool wizard and the disk wipe here). It stays beside the workspace while steps remain, can be folded away for the
// session, and closed for every administrator (PUT dismissed) — System → Setup brings it back.
import { CircleCheck, CircleDashed, HardDrive, Minimize2, Share2, ShieldCheck, UserPlus, Wand2, X } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { useAssistant, useDatasets, useFreeDisks, usePolicies, useSession, wipeable, write, type FreeDisk, type SetupAssistant } from "@/api/client";
import { useBackup } from "@/apps/cloudsync/api";
import { PoolWizard, type WizardTarget } from "@/apps/storage/pool-wizard";
import { WipeButton, WipeDialog } from "@/apps/storage/wipe";
import { formatBytes } from "@/lib/format";
import { shareable, useNasRoots } from "@/lib/roots";
import { Button, IconButton } from "@/ui/button";
import { Checklist } from "@/ui/checklist";
import { Badge, Banner } from "@/ui/feedback";
import { HeadingScope } from "@/ui/heading";
import type { AppId } from "@/ui/app";

import { AdoptionBanner } from "./adoption";
import { reportError, useCan } from "./centres";
import { setAppIntent, openApp } from "./registry";

type StepId = keyof SetupAssistant["steps"];
const order: StepId[] = ["pool", "share", "user", "protection"];
const icons = { pool: HardDrive, share: Share2, user: UserPlus, protection: ShieldCheck };

// Folded away for this browser session only; closing for good is PUT dismissed.
const FOLD = "ananas.assistant.folded";
const readFold = () => {
  try {
    return sessionStorage.getItem(FOLD) === "1";
  } catch {
    return false;
  }
};
const writeFold = (on: boolean) => {
  try {
    if (on) sessionStorage.setItem(FOLD, "1");
    else sessionStorage.removeItem(FOLD);
  } catch {
    // Storage refused: the fold lasts until the page is reloaded.
  }
};

/** Close (true) or reopen (false) the assistant for every administrator. */
export const setAssistantDismissed = (dismissed: boolean) => write("/setup/assistant", { method: "PUT", body: { dismissed } }, ["assistant"]);

function useOpen() {
  return (app: AppId, intent?: string) => {
    if (intent) setAppIntent(app, intent);
    openApp(app);
  };
}

function DiskLine({ disk, onWipe }: { disk: FreeDisk; onWipe: (d: FreeDisk) => void }) {
  const { t } = useTranslation();
  return (
    <li className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1 px-3 py-2 text-[13px]">
      <span className="min-w-0">
        <code className="text-xs">{disk.dev}</code> <span className="text-muted">· {[disk.model?.trim(), formatBytes(disk.size_bytes)].filter(Boolean).join(" · ")}</span>
      </span>
      {disk.free ? <Badge tone="accent">{t("storage.disk.free")}</Badge> : <WipeButton disk={disk} onWipe={onWipe} />}
    </li>
  );
}

function PoolStep({ state }: { state: SetupAssistant }) {
  const { t } = useTranslation();
  const disks = useFreeDisks();
  const open = useOpen();
  const [wizard, setWizard] = useState<WizardTarget | null>(null);
  const [wiping, setWiping] = useState<FreeDisk | null>(null);
  const nested = state.roots.filter((r) => r.includes("/"));

  if (state.steps.pool)
    return <p>{nested.length > 0 ? t("assistant.pool.nested", { root: nested.join(", "), count: nested.length }) : t("assistant.pool.ready", { pools: state.roots.join(", "), count: state.roots.length })}</p>;

  if (state.refusal === "no_storage")
    return (
      <Banner status="crit" title={t("assistant.pool.refusedTitle")}>
        <p>{t(state.system.root_fs === "lvm" ? "assistant.pool.refusedLvm" : "assistant.pool.refusedOther")}</p>
        <ul className="mt-1.5 list-disc pl-5">
          <li>{t("assistant.pool.addDisk")}</li>
          <li>{t("assistant.pool.reinstall")}</li>
        </ul>
      </Banner>
    );

  const usable = (disks.data ?? []).filter((d) => d.free || wipeable(d));
  return (
    <div className="flex flex-col gap-3">
      <p>{t("assistant.pool.lead", { free: state.disks.free, wipeable: state.disks.wipeable })}</p>
      {usable.length > 0 && (
        <ul aria-label={t("assistant.pool.disks")} className="flex flex-col divide-y divide-border rounded-lg border border-border">
          {usable.map((d) => (
            <DiskLine key={d.id} disk={d} onWipe={setWiping} />
          ))}
        </ul>
      )}
      {state.disks.free === 0 && state.disks.wipeable > 0 && <p className="text-xs text-muted">{t("assistant.pool.wipeFirst")}</p>}
      <div className="flex flex-wrap gap-2">
        <Button size="sm" variant="primary" disabled={state.disks.free === 0} onClick={() => setWizard({ mode: "create" })}>
          {t("assistant.pool.create")}
        </Button>
        <Button size="sm" variant="ghost" onClick={() => open("storage", "disks")}>
          {t("assistant.pool.openDisks")}
        </Button>
      </div>
      <PoolWizard target={wizard} onClose={() => setWizard(null)} />
      <WipeDialog disk={wiping} onClose={() => setWiping(null)} />
    </div>
  );
}

function ShareStep() {
  const { t } = useTranslation();
  const open = useOpen();
  const roots = useNasRoots();
  const datasets = useDatasets();
  const any = (datasets.data ?? []).some((d) => shareable(d, roots));
  return (
    <div className="flex flex-col gap-3">
      <p>{t(any ? "assistant.share.lead" : "assistant.share.leadDataset")}</p>
      <div className="flex flex-wrap gap-2">
        {!any && (
          <Button size="sm" variant="primary" onClick={() => open("storage", "new-dataset")}>
            {t("assistant.share.dataset")}
          </Button>
        )}
        <Button size="sm" variant={any ? "primary" : "secondary"} disabled={!any} onClick={() => open("shares", "new-share")}>
          {t("assistant.share.create")}
        </Button>
      </div>
    </div>
  );
}

function UserStep() {
  const { t } = useTranslation();
  const open = useOpen();
  return (
    <div className="flex flex-col gap-3">
      <p>{t("assistant.user.lead")}</p>
      <div>
        <Button size="sm" variant="primary" onClick={() => open("users", "new-user")}>
          {t("assistant.user.create")}
        </Button>
      </div>
    </div>
  );
}

function ProtectionStep() {
  const { t } = useTranslation();
  const open = useOpen();
  const policies = usePolicies();
  const canCloud = useCan("cloudsync.read");
  const backup = useBackup(canCloud);
  const hasPolicy = (policies.data?.length ?? 0) > 0;
  const hasPassphrase = backup.data?.configured ?? false;
  const item = (done: boolean, label: string, action: ReactNode) => (
    <li className="flex flex-wrap items-center justify-between gap-2">
      <span className="flex items-center gap-2">
        {done ? <CircleCheck className="size-4 text-ok-text" aria-hidden /> : <CircleDashed className="size-4 text-subtle" aria-hidden />}
        {label}
        <span className="sr-only">{t(done ? "assistant.done" : "assistant.todo")}</span>
      </span>
      {!done && action}
    </li>
  );
  return (
    <div className="flex flex-col gap-3">
      <p>{t("assistant.protection.lead")}</p>
      <ul className="flex flex-col gap-2">
        {item(
          hasPolicy,
          t("assistant.protection.policy"),
          <Button size="sm" onClick={() => open("snapshots", "new-policy")}>
            {t("assistant.protection.policyAction")}
          </Button>,
        )}
        {item(
          hasPassphrase,
          t("assistant.protection.passphrase"),
          <Button size="sm" disabled={!canCloud} onClick={() => open("cloudsync", "passphrase")}>
            {t("assistant.protection.passphraseAction")}
          </Button>,
        )}
      </ul>
    </div>
  );
}

const body: Record<StepId, (props: { state: SetupAssistant }) => ReactNode> = {
  pool: PoolStep,
  share: ShareStep,
  user: UserStep,
  protection: ProtectionStep,
};

/** Shown to administrators while the assistant is not closed and a step remains. */
export default function SetupAssistantPanel() {
  const { t } = useTranslation();
  const admin = useSession().data?.user.role === "admin";
  const assistant = useAssistant(admin);
  const [folded, setFolded] = useState(readFold);
  const [openStep, setOpenStep] = useState<StepId | null>(null);
  const s = assistant.data;
  if (!admin || !s || s.dismissed) return null;
  const done = order.filter((id) => s.steps[id]).length;
  if (done === order.length) return null;
  const current = order.find((id) => !s.steps[id])!;
  const shown = openStep ?? current;

  const fold = (on: boolean) => {
    writeFold(on);
    setFolded(on);
  };
  const close = () => void setAssistantDismissed(true).catch(reportError);

  if (folded)
    return (
      <div className="z-30 shrink-0 bg-surface">
        <Banner
          status="info"
          title={t("assistant.foldedTitle", { done, total: order.length })}
          className="items-center rounded-none py-2"
          action={
            <Button size="sm" onClick={() => fold(false)}>
              {t("assistant.show")}
            </Button>
          }
        />
      </div>
    );

  return (
    <aside
      aria-labelledby="setup-assistant-title"
      className="z-30 flex max-h-[45dvh] shrink-0 flex-col border-b border-border bg-surface md:max-h-none md:w-[22rem] md:border-b-0 md:border-l"
    >
      <header className="flex items-start gap-2 border-b border-border px-4 py-3">
        <Wand2 className="mt-0.5 size-4 shrink-0 text-accent-text" aria-hidden />
        <div className="min-w-0 flex-1">
          <h2 id="setup-assistant-title" className="text-sm font-semibold text-fg">
            {t("assistant.title")}
          </h2>
          <p className="text-xs text-muted">{t("assistant.progress", { done, total: order.length })}</p>
        </div>
        <IconButton label={t("assistant.fold")} size="icon-sm" onClick={() => fold(true)}>
          <Minimize2 />
        </IconButton>
        <IconButton label={t("assistant.close")} size="icon-sm" onClick={close}>
          <X />
        </IconButton>
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto">
        {s.adoption_needed && <AdoptionBanner />}
        <HeadingScope level={3}>
          <Checklist
            className="p-2"
            open={shown}
            onOpenChange={(id) => setOpenStep(id as StepId | null)}
            items={order.map((id) => {
              const Step = body[id];
              return {
                id,
                icon: icons[id],
                title: t(`assistant.${id}.title`),
                status: s.steps[id] ? "ok" : id === current ? "info" : "idle",
                statusLabel: t(s.steps[id] ? "assistant.done" : id === current ? "assistant.next" : "assistant.todo"),
                children: <Step state={s} />,
              };
            })}
          />
        </HeadingScope>
        <p className="px-4 pb-4 text-xs text-subtle">{t("assistant.closeHint")}</p>
      </div>
    </aside>
  );
}

/** System → Setup: brings the assistant back after it was closed. */
export function ReopenAssistant() {
  const { t } = useTranslation();
  const admin = useCan("system.write");
  const assistant = useAssistant(admin);
  const [busy, setBusy] = useState(false);
  const s = assistant.data;
  const done = s ? order.filter((id) => s.steps[id]).length : 0;
  return (
    <div className="flex flex-col gap-3">
      {s && <p className="text-[13px] text-muted">{t("assistant.progress", { done, total: order.length })}</p>}
      <div>
        <Button
          variant="primary"
          loading={busy}
          disabled={!admin || !s || (!s.dismissed && done < order.length)}
          onClick={async () => {
            setBusy(true);
            try {
              writeFold(false);
              await setAssistantDismissed(false);
            } catch (e) {
              reportError(e);
            } finally {
              setBusy(false);
            }
          }}
        >
          <Wand2 />
          {t("assistant.reopen")}
        </Button>
      </div>
      {s && !s.dismissed && done < order.length && <p className="text-xs text-subtle">{t("assistant.alreadyOpen")}</p>}
      {s && done === order.length && <p className="text-xs text-subtle">{t("assistant.allDone")}</p>}
    </div>
  );
}
