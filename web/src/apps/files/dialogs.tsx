// SPDX-License-Identifier: AGPL-3.0-only

// The actions of the Files app that ask something before they run, each described once as a FormSpec:
// guided mode asks only the essential (a name, a folder) with a suggestion; advanced mode also offers the rest
// (replace existing files, another destination). Overwriting asks for a fresh confirmation on the server.
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "@/api/client";
import { errorMessage } from "@/lib/format";
import { FormDialog, formDefaults, type FormField, type FormSpec, type FormValues } from "@/ui/described-form";
import { toast } from "@/ui/overlay";

import { filesAction, join, nameOf, parentOf, startJob } from "./api";

export type ActionKind = "mkdir" | "rename" | "move" | "copy" | "restore" | "compress" | "extract";

export interface ActionTarget {
  kind: ActionKind;
  share: string;
  /** The folder on screen. */
  dir: string;
  /** Paths the action works on (none for a new folder). */
  paths: string[];
  /** For a restore from the bin or a snapshot: where each path came from. */
  original?: string;
  /** Whether the restore copies (snapshot, read-only) or moves (recycle bin). */
  from?: "snapshot" | "recycle";
}

const badName = (v: string) => v === "" || v === "." || v === ".." || v.includes("/") || v.includes("\0") || v.length > 255;
const badFolder = (v: string) => v.startsWith("/") || v.length > 4096 || (v !== "" && v.split("/").some((c) => c === "" || c === "." || c === ".."));

function stem(name: string) {
  const dot = name.lastIndexOf(".");
  return dot > 0 ? name.slice(0, dot) : name;
}

function copyName(name: string) {
  const dot = name.lastIndexOf(".");
  return dot > 0 ? `${name.slice(0, dot)} (copy)${name.slice(dot)}` : `${name} (copy)`;
}

/** The fields of each action. Labels and help come from the translation; defaults from what is selected. */
function useSpec(target: ActionTarget): FormSpec {
  const { t } = useTranslation();
  const first = target.paths[0] ?? "";
  const nameField = (dflt: string, help: string, example?: string): FormField => ({
    key: "name",
    level: "basic",
    kind: "text",
    mono: true,
    label: t("files.form.name"),
    help,
    example,
    default: dflt,
    validate: (v) => (badName(String(v).trim()) ? t("files.form.nameInvalid") : undefined),
  });
  const folderField = (level: FormField["level"], dflt: string, help: string): FormField => ({
    key: "folder",
    level,
    kind: "text",
    mono: true,
    label: t("files.form.folder"),
    help,
    example: "Documents/2026",
    placeholder: t("files.form.root"),
    default: dflt,
    validate: (v) => (badFolder(String(v)) ? t("files.form.folderInvalid") : undefined),
  });
  const overwrite: FormField = { key: "overwrite", level: "advanced", kind: "switch", label: t("files.form.overwrite"), help: t("files.form.overwriteHelp"), default: false };

  switch (target.kind) {
    case "mkdir":
      return { fields: [nameField("", t("files.form.mkdirHelp"), t("files.form.mkdirExample"))] };
    case "rename":
      return { fields: [nameField(nameOf(first), t("files.form.renameHelp"))] };
    case "move":
      return { fields: [folderField("basic", target.dir, t("files.form.moveHelp")), overwrite] };
    case "copy":
      return {
        fields: [
          folderField("basic", target.dir, t("files.form.copyHelp")),
          {
            ...nameField(copyName(nameOf(first)), t("files.form.copyNameHelp")),
            validate: (v, all) =>
              badName(String(v).trim()) ? t("files.form.nameInvalid") : all.folder === target.dir && v === nameOf(first) ? t("files.form.sameName") : undefined,
          },
          overwrite,
        ],
      };
    case "restore":
      return {
        fields: [
          {
            key: "dst",
            level: "basic",
            kind: "text",
            mono: true,
            label: t("files.form.restoreTo"),
            help: t(target.from === "snapshot" ? "files.form.restoreSnapshotHelp" : "files.form.restoreBinHelp"),
            default: target.original ?? "",
            validate: (v) => (v === "" || badFolder(String(v)) ? t("files.form.folderInvalid") : undefined),
          },
          overwrite,
        ],
      };
    case "compress":
      return {
        fields: [
          nameField(`${target.paths.length === 1 ? stem(nameOf(first)) : nameOf(target.dir) || t("files.form.archive")}.zip`, t("files.form.compressHelp")),
          folderField("advanced", target.dir, t("files.form.compressFolderHelp")),
        ],
      };
    case "extract":
      return { fields: [folderField("basic", join(target.dir, stem(nameOf(first))), t("files.form.extractHelp"))] };
  }
}

/** What each action does with the values. Jobs report to the job centre; `onJob` follows them to the end. */
async function run(target: ActionTarget, v: FormValues, onJob: (id: string) => void) {
  const { share, dir, paths } = target;
  const name = String(v.name ?? "").trim();
  const folder = String(v.folder ?? "");
  const overwrite = v.overwrite === true;
  switch (target.kind) {
    case "mkdir":
      return void (await filesAction(share, "mkdir", { path: join(dir, name) }));
    case "rename":
      return void (await filesAction(share, "move", { src: paths[0], dst: join(parentOf(paths[0]!), name) }));
    case "move":
      // One request per item: a refusal stops there and says which one.
      for (const p of paths) await filesAction(share, "move", { src: p, dst: join(folder, nameOf(p)), ...(overwrite ? { overwrite } : {}) });
      return;
    case "copy":
      return onJob((await startJob(share, "copy", { src: paths[0], dst: join(folder, name), ...(overwrite ? { overwrite } : {}) })).id);
    case "restore": {
      const body = { src: paths[0], dst: String(v.dst), ...(overwrite ? { overwrite } : {}) };
      if (target.from === "recycle") return void (await filesAction(share, "move", body));
      return onJob((await startJob(share, "copy", body)).id);
    }
    case "compress":
      return onJob((await startJob(share, "archive", { paths, dst: join(folder, name) })).id);
    case "extract":
      return onJob((await startJob(share, "extract", { path: paths[0], dst: folder })).id);
  }
}

export function ActionDialog({ target, onClose, onJob }: { target: ActionTarget; onClose: () => void; onJob: (id: string) => void }) {
  const { t } = useTranslation();
  const spec = useSpec(target);
  const [error, setError] = useState<string>();
  const count = target.paths.length;
  const subject = count === 1 ? nameOf(target.paths[0]!) : t("files.items", { count });

  return (
    <FormDialog
      spec={spec}
      title={t(`files.action.${target.kind}Title`, { name: subject })}
      description={target.kind === "mkdir" ? undefined : <code className="text-xs">{subject}</code>}
      submitLabel={t(`files.action.${target.kind}`)}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (values) => {
        setError(undefined);
        try {
          await run(target, values, onJob);
          toast({ tone: "ok", title: t(`files.done.${target.kind}`), description: subject });
          onClose();
        } catch (e) {
          setError(e instanceof ApiError && e.code === "already_exists" ? t("files.exists") : errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

