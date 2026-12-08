// SPDX-License-Identifier: AGPL-3.0-only

// The Cloud app: the cloud accounts, the sync tasks between datasets and those accounts, and the
// configuration backup with its recovery destinations.
import { ArrowLeftRight, Cloud, LifeBuoy } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import type { Job } from "@/api/client";
import { errorMessage, formatBytes, relativeTime } from "@/lib/format";
import { JobDialog, reportError } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec } from "@/ui/described-form";
import { Banner, StatusBadge } from "@/ui/feedback";
import { Card, DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Dialog, toast } from "@/ui/overlay";
import { AppSection, AppSections } from "@/ui/app";

import { Accounts } from "./accounts";
import { cloud, useBackup, useRemotes } from "./api";
import { Tasks } from "./tasks";

function PassphraseDialog({ onClose }: { onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "passphrase",
        level: "basic",
        kind: "password",
        label: t("cloudsync.backup.passphrase"),
        help: t("cloudsync.backup.passphraseHelp"),
        default: "",
        validate: (v) => (String(v).length < 12 || String(v).length > 1024 ? t("cloudsync.backup.passphraseShort") : undefined),
      },
      { key: "repeat", level: "basic", kind: "password", label: t("cloudsync.backup.repeat"), help: t("cloudsync.backup.repeatHelp"), default: "", validate: (v, all) => (v !== all.passphrase ? t("cloudsync.backup.mismatch") : undefined) },
    ],
  };
  return (
    <FormDialog
      spec={spec}
      title={t("cloudsync.backup.passphraseTitle")}
      submitLabel={t("cloudsync.backup.savePassphrase")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          await cloud("/backup/passphrase", { passphrase: v.passphrase }, "PUT");
          toast({ tone: "ok", title: t("cloudsync.backup.passphraseSaved") });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      <Banner status="warn" title={t("cloudsync.backup.passphraseWarn")} />
    </FormDialog>
  );
}

function Recovery() {
  const { t } = useTranslation();
  const backup = useBackup();
  const remotes = useRemotes();
  const [passphrase, setPassphrase] = useState(false);
  useIntent("cloudsync", ["passphrase"], () => setPassphrase(true));
  const [busy, setBusy] = useState(false);
  const [log, setLog] = useState<string | null>(null);
  const label = (id: string) => remotes.data?.find((r) => r.id === id)?.label ?? id;

  const runNow = async () => {
    setBusy(true);
    try {
      const r = await cloud<{ name: string; job?: Job }>("/backup/run");
      toast({ tone: "ok", title: t("cloudsync.backup.written"), description: r.name });
      if (r.job) setLog(r.job.id);
    } catch (e) {
      reportError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <AppSection
      title={t("cloudsync.backup.title")}
      description={t("cloudsync.backup.lead")}
      action={
        <>
          <Button onClick={() => setPassphrase(true)}>{t("cloudsync.backup.setPassphrase")}</Button>
          <Button variant="primary" loading={busy} disabled={!backup.data?.configured} onClick={() => void runNow()}>
            {t("cloudsync.backup.runNow")}
          </Button>
        </>
      }
    >
      <Loaded query={backup}>
        {(b) => (
          <>
            {!b.configured && <Banner status="warn" title={t("cloudsync.backup.noPassphrase")} />}
            {b.last_error && <Banner status="crit" title={t("cloudsync.backup.lastFailed")}>{b.last_error}</Banner>}
            <Card title={t("cloudsync.backup.state")}>
              <DetailList
                items={[
                  { label: t("cloudsync.backup.last"), value: b.last_at > 0 ? `${b.last_name} · ${relativeTime(b.last_at)}` : t("cloudsync.tasks.never") },
                  { label: t("cloudsync.backup.uploaded"), value: b.last_upload || t("cloudsync.tasks.never") },
                  {
                    label: t("cloudsync.backup.destinations"),
                    value: b.recovery_remotes.length ? b.recovery_remotes.map(label).join(", ") : t("cloudsync.backup.noDestination"),
                  },
                ]}
              />
            </Card>
            {b.backups.length > 0 && (
              <Table>
                <thead>
                  <tr>
                    <Th>{t("cloudsync.backup.name")}</Th>
                    <Th numeric>{t("cloudsync.backup.size")}</Th>
                    <Th>{t("cloudsync.backup.copies")}</Th>
                  </tr>
                </thead>
                <tbody>
                  {b.backups.map((x) => (
                    <Tr key={x.name}>
                      <Td mono>
                        {x.name}
                        <span className="block font-sans text-xs text-subtle">{relativeTime(x.time)}</span>
                      </Td>
                      <Td numeric>{formatBytes(x.size)}</Td>
                      <Td>
                        <span className="flex flex-wrap gap-1">
                          {x.copies.map((c) => (
                            <StatusBadge key={c} status="ok">
                              {c}
                            </StatusBadge>
                          ))}
                        </span>
                      </Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            )}
          </>
        )}
      </Loaded>
      <Dialog open={passphrase} onOpenChange={setPassphrase}>
        {passphrase && <PassphraseDialog onClose={() => setPassphrase(false)} />}
      </Dialog>
      <JobDialog id={log} onClose={() => setLog(null)} />
    </AppSection>
  );
}

type Section = "tasks" | "accounts" | "recovery";

export default function CloudSync() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("tasks");
  useIntent("cloudsync", ["passphrase"], () => setSection("recovery"), false);
  return (
    <AppSections
      label={t("cloudsync.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "tasks", label: t("cloudsync.tasks.title"), icon: ArrowLeftRight },
        { id: "accounts", label: t("cloudsync.accounts.title"), icon: Cloud },
        { id: "recovery", label: t("cloudsync.backup.title"), icon: LifeBuoy },
      ]}
    >
      {section === "tasks" ? <Tasks /> : section === "accounts" ? <Accounts /> : <Recovery />}
    </AppSections>
  );
}
