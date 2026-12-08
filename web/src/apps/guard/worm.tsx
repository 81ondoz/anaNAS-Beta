// SPDX-License-Identifier: AGPL-3.0-only

// Write-once shares and folders: a file can be changed during its grace period, then never
// again; new files can always be added. Removing a rule only stops new files being locked: the host never clears
// the immutable flag, so the dialogs say so before anything is saved.
import { FileLock, Plus, Trash2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useCan } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { Banner, Badge, EmptyState } from "@/ui/feedback";
import { Field, Input, Select } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, DialogContent } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { formatGrace, graceUnits, useGuard, type GraceUnit, type GuardState, type GuardWorm } from "./api";
import { useSaveRules } from "./rules";

const MIN = 60;
const MAX = 315360000;

/** A folder as the host expects it: relative to the share root, no leading or trailing slash, no `..`. */
const cleanFolder = (f: string) => f.trim().replace(/\\/g, "/").replace(/^\/+|\/+$/g, "");
const folderOk = (f: string) => f === "" || f.split("/").every((p) => p !== "" && p !== "." && p !== "..");

function AddDialog({ state, onClose }: { state: GuardState; onClose: () => void }) {
  const { t } = useTranslation();
  const { busy, error, save } = useSaveRules();
  const [share, setShare] = useState(state.shares[0]?.name ?? "");
  const [folder, setFolder] = useState("");
  const [value, setValue] = useState("1");
  const [unit, setUnit] = useState<GraceUnit>("hours");
  const [shown, setShown] = useState(false);

  const f = cleanFolder(folder);
  const tm = state.shares.find((s) => s.name === share)?.time_machine ?? false;
  const grace = Number(value) * graceUnits.find((u) => u.id === unit)!.seconds;
  const duplicate = state.rules.worm.some((w) => w.share === share && w.folder === f);
  const errors = {
    share: !share ? t("guard.worm.pickShare") : undefined,
    folder: !folderOk(f) ? t("guard.worm.badFolder") : tm && f === "" ? t("guard.worm.timeMachine") : duplicate ? t("guard.worm.duplicate") : undefined,
    grace: !Number.isInteger(Number(value)) || Number(value) < 1 || grace < MIN || grace > MAX ? t("guard.worm.badGrace") : undefined,
  };
  const invalid = Object.values(errors).some(Boolean);

  const submit = async () => {
    setShown(true);
    if (invalid) return;
    if (await save({ ...state.rules, worm: [...state.rules.worm, { share, folder: f, grace_seconds: grace }] })) onClose();
  };

  return (
    <DialogContent
      title={t("guard.worm.addTitle")}
      description={t("guard.worm.addLead")}
      footer={
        <>
          <Button onClick={onClose} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button variant="primary" loading={busy} onClick={() => void submit()}>
            {t("guard.worm.add")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("guard.share")} error={shown ? errors.share : undefined}>
          <Select value={share} onValueChange={setShare} options={state.shares.map((s) => ({ value: s.name, label: s.name }))} placeholder={t("guard.worm.pickShare")} />
        </Field>
        <Field label={t("guard.worm.folder")} hint={t("guard.worm.folderHelp")} error={shown ? errors.folder : undefined} aside={t("common.optional")}>
          <Input mono value={folder} onChange={(e) => setFolder(e.target.value)} placeholder="Contracts/2026" spellCheck={false} />
        </Field>
        <div className="grid grid-cols-[1fr_auto] items-end gap-2">
          <Field label={t("guard.worm.grace")} hint={t("guard.worm.graceHelp")} error={shown ? errors.grace : undefined}>
            <Input type="number" inputMode="numeric" min={1} value={value} onChange={(e) => setValue(e.target.value)} />
          </Field>
          <div className={shown && errors.grace ? "mb-6" : "mb-[1.375rem]"}>
            <Select label={t("guard.worm.unitLabel")} value={unit} onValueChange={setUnit} options={graceUnits.map((u) => ({ value: u.id, label: t(`guard.worm.units.${u.id}`) }))} />
          </div>
        </div>
        <Banner status="warn" title={t("guard.worm.forever")}>{t("guard.worm.foreverLead")}</Banner>
        {error && (
          <p role="alert" className="text-[13px] text-crit-text">
            {error}
          </p>
        )}
      </div>
    </DialogContent>
  );
}

function WormTable({ state }: { state: GuardState }) {
  const { t } = useTranslation();
  const canWrite = useCan("guard.write");
  const { save } = useSaveRules();
  const [adding, setAdding] = useState(false);
  const [removing, setRemoving] = useState<GuardWorm | null>(null);
  const rules = state.rules.worm;
  const add = (
    <Button variant="primary" onClick={() => setAdding(true)} disabled={state.shares.length === 0}>
      <Plus />
      {t("guard.worm.add")}
    </Button>
  );
  return (
    <>
      {rules.length === 0 ? (
        <Card>
          <EmptyState icon={FileLock} title={t("guard.worm.none")} action={canWrite ? add : <span />}>
            {state.shares.length === 0 ? t("guard.status.noShares") : t("guard.worm.noneLead")}
          </EmptyState>
        </Card>
      ) : (
        <>
          {canWrite && <div className="flex justify-end">{add}</div>}
          <Table aria-label={t("guard.worm.title")}>
            <thead>
              <tr>
                <Th>{t("guard.share")}</Th>
                <Th>{t("guard.worm.folder")}</Th>
                <Th>{t("guard.worm.grace")}</Th>
                {canWrite && <Th className="w-12"><span className="sr-only">{t("common.actions")}</span></Th>}
              </tr>
            </thead>
            <tbody>
              {rules.map((w) => (
                <Tr key={`${w.share}/${w.folder}`} data-worm={`${w.share}/${w.folder}`}>
                  <Td>{w.share}</Td>
                  <Td mono>{w.folder ? w.folder : <Badge>{t("guard.worm.whole")}</Badge>}</Td>
                  <Td>{formatGrace(w.grace_seconds)}</Td>
                  {canWrite && (
                    <Td>
                      <IconButton label={t("guard.worm.remove", { name: w.folder ? `${w.share}/${w.folder}` : w.share })} onClick={() => setRemoving(w)}>
                        <Trash2 />
                      </IconButton>
                    </Td>
                  )}
                </Tr>
              ))}
            </tbody>
          </Table>
        </>
      )}
      <Dialog open={adding} onOpenChange={setAdding}>
        {adding && <AddDialog state={state} onClose={() => setAdding(false)} />}
      </Dialog>
      <ConfirmDialog
        open={removing !== null}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t("guard.worm.removeTitle")}
        confirmLabel={t("guard.worm.removeConfirm")}
        onConfirm={async () => {
          const r = removing!;
          if (!(await save({ ...state.rules, worm: rules.filter((w) => !(w.share === r.share && w.folder === r.folder)) }))) throw new Error("not saved");
        }}
      >
        <p>{t("guard.worm.removeLead")}</p>
      </ConfirmDialog>
    </>
  );
}

export function Worm() {
  const { t } = useTranslation();
  const state = useGuard();
  return (
    <AppSection title={t("guard.worm.title")} description={t("guard.worm.lead")}>
      <Loaded query={state}>{(s) => <WormTable state={s} />}</Loaded>
    </AppSection>
  );
}
