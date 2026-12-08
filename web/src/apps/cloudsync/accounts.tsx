// SPDX-License-Identifier: AGPL-3.0-only

// The cloud accounts: one card each, and the sign-in dialogs. OneDrive and Google Drive sign in in the browser
// and the user pastes the address it lands on; iCloud asks a 2FA code; WebDAV takes an address and a password.
// Every credential goes to the host and is never read back (invariant 2).
import { Cloud, CloudCog, ExternalLink, KeyRound, MoreHorizontal, Plus, Server, Trash2, Wifi } from "lucide-react";
import { useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import { ApiError } from "@/api/client";
import { errorMessage, formatBytes, relativeTime } from "@/lib/format";
import { reportError } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, Banner, EmptyState, StatusBadge, type Status } from "@/ui/feedback";
import { Switch } from "@/ui/form";
import { Card } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { cloud, idOk, slug, startOAuth, useRemotes, type Credentials, type Remote, type SignIn } from "./api";

type Kind = Remote["type"];
const kindIcon: Record<Kind, typeof Cloud> = { onedrive: Cloud, drive: Cloud, iclouddrive: CloudCog, webdav: Server };
const DAY = 86_400_000;

/** Where a sign-in is: the account form, the address to paste, or the iCloud question. */
type Flow =
  | { step: "form"; remote?: Remote }
  | { step: "oauth"; id: string; type: "onedrive" | "drive"; label: string; recovery: boolean; reauth: boolean; authUrl: string; prefix: string }
  | { step: "code"; id: string; question: string };

function stateOf(r: Remote, t: TFunction): { status: Status; text: string } {
  if (r.state === "missing") return { status: "crit", text: t("cloudsync.accounts.state.missing") };
  if (r.state === "pending_code") return { status: "warn", text: t("cloudsync.accounts.state.pending_code") };
  if (r.session_expires_at) {
    const left = new Date(r.session_expires_at).getTime() - Date.now();
    if (left <= 0) return { status: "crit", text: t("cloudsync.accounts.state.expired") };
    if (left < 7 * DAY) return { status: "warn", text: t("cloudsync.accounts.state.expiring", { when: relativeTime(r.session_expires_at) }) };
  }
  return { status: "ok", text: t("cloudsync.accounts.state.ready") };
}

/** The account form: the kind and name of a new account, then what that kind needs to sign in. */
function useAccountSpec(remote: Remote | undefined, taken: string[]): FormSpec {
  const { t } = useTranslation();
  const is = (...k: Kind[]) => (v: FormValues) => k.includes((remote?.type ?? v.type) as Kind);
  const required = (v: unknown) => (String(v).trim() === "" ? t("cloudsync.form.required") : undefined);
  const fields: FormSpec["fields"] = [];
  if (!remote) {
    fields.push(
      {
        key: "type",
        level: "basic",
        kind: "select",
        label: t("cloudsync.form.type"),
        help: t("cloudsync.form.typeHelp"),
        default: "onedrive",
        options: (["onedrive", "iclouddrive", "drive", "webdav"] as const).map((k) => ({ value: k, label: t(`cloudsync.type.${k}`) })),
      },
      {
        key: "label",
        level: "basic",
        kind: "text",
        label: t("cloudsync.form.label"),
        help: t("cloudsync.form.labelHelp"),
        example: t("cloudsync.form.labelExample"),
        default: "",
        validate: (v) => required(v) ?? (String(v).length > 64 ? t("cloudsync.form.tooLong") : undefined),
      },
    );
  }
  fields.push(
    { key: "apple_id", level: "basic", kind: "text", label: t("cloudsync.form.appleId"), help: t("cloudsync.form.appleIdHelp"), example: "name@icloud.com", default: "", when: is("iclouddrive"), validate: required },
    { key: "url", level: "basic", kind: "text", mono: true, label: t("cloudsync.form.url"), help: t("cloudsync.form.urlHelp"), example: "https://cloud.example.com/remote.php/dav/files/me", default: "", when: is("webdav"), validate: (v) => (/^https?:\/\/\S+$/.test(String(v)) ? undefined : t("cloudsync.form.urlInvalid")) },
    { key: "user", level: "basic", kind: "text", label: t("cloudsync.form.user"), help: t("cloudsync.form.userHelp"), default: "", when: is("webdav"), validate: required },
    { key: "password", level: "basic", kind: "password", label: t("cloudsync.form.password"), help: t("cloudsync.form.passwordHelp"), default: "", when: is("iclouddrive", "webdav"), validate: required },
  );
  if (!remote) {
    fields.push(
      {
        key: "service",
        level: "basic",
        kind: "select",
        label: t("cloudsync.form.service"),
        help: t("cloudsync.form.serviceHelp"),
        default: "drive",
        options: [
          { value: "drive", label: t("cloudsync.service.drive") },
          { value: "photos", label: t("cloudsync.service.photos") },
        ],
        when: is("iclouddrive"),
      },
      {
        key: "vendor",
        level: "advanced",
        kind: "select",
        label: t("cloudsync.form.vendor"),
        help: t("cloudsync.form.vendorHelp"),
        default: "other",
        options: (["nextcloud", "owncloud", "rclone", "other"] as const).map((k) => ({ value: k, label: t(`cloudsync.vendor.${k}`) })),
        when: is("webdav"),
      },
      {
        key: "id",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("cloudsync.form.id"),
        help: t("cloudsync.form.idHelp"),
        placeholder: t("cloudsync.form.idAuto"),
        default: "",
        validate: (v, all) => {
          const id = String(v) || slug(String(all.label));
          return !idOk(id) ? t("cloudsync.form.idInvalid") : taken.includes(id) ? t("cloudsync.form.idTaken") : undefined;
        },
      },
      { key: "recovery", level: "advanced", kind: "switch", label: t("cloudsync.form.recovery"), help: t("cloudsync.form.recoveryHelp"), default: false },
    );
  }
  return { fields };
}

function AccountForm({ remote, taken, onFlow, onClose }: { remote?: Remote; taken: string[]; onFlow: (f: Flow) => void; onClose: () => void }) {
  const { t } = useTranslation();
  const spec = useAccountSpec(remote, taken);
  const [error, setError] = useState<string>();
  return (
    <FormDialog
      spec={spec}
      title={remote ? t("cloudsync.accounts.reauthTitle", { name: remote.label }) : t("cloudsync.accounts.addTitle")}
      description={remote ? t("cloudsync.accounts.reauthLead") : t("cloudsync.accounts.addLead")}
      submitLabel={t("cloudsync.accounts.signIn")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const type = (remote?.type ?? v.type) as Kind;
        const id = remote?.id ?? (String(v.id) || slug(String(v.label)));
        const label = remote?.label ?? String(v.label).trim();
        const recovery = remote?.recovery ?? v.recovery === true;
        try {
          if (type === "onedrive" || type === "drive") {
            const o = await startOAuth(id, type);
            onFlow({ step: "oauth", id, type, label, recovery, reauth: !!remote, authUrl: o.auth_url, prefix: o.redirect_prefix });
            return;
          }
          const creds: Credentials =
            type === "iclouddrive"
              ? { apple_id: String(v.apple_id).trim(), password: String(v.password), ...(remote ? {} : { service: v.service as "drive" | "photos" }) }
              : { url: String(v.url).trim(), user: String(v.user).trim(), password: String(v.password), ...(remote ? {} : { vendor: v.vendor as Credentials["vendor"] }) };
          const r = remote ? await cloud<SignIn>(`/remotes/${id}/reauth`, creds) : await cloud<SignIn>("/remotes", { id, type, label, recovery, ...creds });
          if (r.state === "pending_code") onFlow({ step: "code", id, question: r.question ?? "" });
          else {
            toast({ tone: "ok", title: t("cloudsync.accounts.signedIn"), description: label });
            onClose();
          }
        } catch (e) {
          setError(e instanceof ApiError && e.code === "forbidden" ? t("cloudsync.accounts.refused") : errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

/** OneDrive and Google Drive: open the provider's page, sign in, and paste the address the browser lands on. */
function OAuthPaste({ flow, onClose }: { flow: Extract<Flow, { step: "oauth" }>; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "redirect_url",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("cloudsync.oauth.address"),
        help: t("cloudsync.oauth.addressHelp", { prefix: flow.prefix }),
        placeholder: `${flow.prefix}…`,
        default: "",
        validate: (v) => (String(v).trim().startsWith(flow.prefix) ? undefined : t("cloudsync.oauth.addressInvalid", { prefix: flow.prefix })),
      },
    ],
  };
  return (
    <FormDialog
      spec={spec}
      title={t("cloudsync.oauth.title", { type: t(`cloudsync.type.${flow.type}`) })}
      submitLabel={t("cloudsync.oauth.finish")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const redirect_url = String(v.redirect_url).trim();
        try {
          if (flow.reauth) await cloud(`/remotes/${flow.id}/reauth`, { redirect_url });
          else await cloud("/remotes", { id: flow.id, type: flow.type, label: flow.label, recovery: flow.recovery, redirect_url });
          toast({ tone: "ok", title: t("cloudsync.accounts.signedIn"), description: flow.label });
          onClose();
        } catch (e) {
          setError(e instanceof ApiError && e.code === "forbidden" ? t("cloudsync.accounts.refused") : errorMessage(e));
          throw e;
        }
      }}
    >
      <ol className="flex list-decimal flex-col gap-1.5 pl-5 text-[13px] text-muted">
        <li>{t("cloudsync.oauth.step1")}</li>
        <li>{t("cloudsync.oauth.step2")}</li>
        <li>{t("cloudsync.oauth.step3")}</li>
      </ol>
      <Button asChild variant="primary" className="self-start">
        <a href={flow.authUrl} target="_blank" rel="noopener noreferrer">
          <ExternalLink />
          {t("cloudsync.oauth.open")}
        </a>
      </Button>
    </FormDialog>
  );
}

/** iCloud: the 2FA code, or a text message instead; the answer may be another question (which phone). */
function CodeForm({ flow, onFlow, onClose }: { flow: Extract<Flow, { step: "code" }>; onFlow: (f: Flow) => void; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "code",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("cloudsync.code.code"),
        help: t("cloudsync.code.codeHelp"),
        example: "123456",
        default: "",
        validate: (v) => (/^[0-9+ ]{1,16}$/.test(String(v).trim()) ? undefined : t("cloudsync.code.invalid")),
      },
    ],
  };
  const answer = async (code: string) => {
    setError(undefined);
    try {
      const r = await cloud<SignIn>(`/remotes/${flow.id}/code`, { code });
      if (r.state === "pending_code") onFlow({ step: "code", id: flow.id, question: r.question ?? "" });
      else {
        toast({ tone: "ok", title: t("cloudsync.accounts.signedIn") });
        onClose();
      }
    } catch (e) {
      setError(errorMessage(e));
      throw e;
    }
  };
  return (
    <FormDialog
      key={flow.question}
      spec={spec}
      title={t("cloudsync.code.title")}
      submitLabel={t("cloudsync.code.submit")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={(v) => answer(String(v.code).trim())}
    >
      {flow.question && <Banner status="info" title={flow.question} />}
      <p className="text-[13px] text-muted">{t("cloudsync.code.lead")}</p>
      <Button size="sm" variant="ghost" className="self-start" onClick={() => void answer("sms").catch(() => undefined)}>
        {t("cloudsync.code.sms")}
      </Button>
    </FormDialog>
  );
}

function AccountCard({ remote, onReauth, onCode, onDelete }: { remote: Remote; onReauth: () => void; onCode: () => void; onDelete: () => void }) {
  const { t } = useTranslation();
  const Icon = kindIcon[remote.type];
  const state = stateOf(remote, t);
  const [testing, setTesting] = useState(false);

  const test = async () => {
    setTesting(true);
    try {
      const r = await cloud<{ ok: boolean; message?: string; used_bytes?: number | null; total_bytes?: number | null }>(`/remotes/${remote.id}/test`);
      if (!r.ok) toast({ tone: "crit", title: t("cloudsync.accounts.testFailed"), description: r.message });
      else
        toast({
          tone: "ok",
          title: t("cloudsync.accounts.testOk"),
          description: r.used_bytes != null ? t("cloudsync.accounts.used", { used: formatBytes(r.used_bytes), total: r.total_bytes != null ? formatBytes(r.total_bytes) : "?" }) : undefined,
        });
    } catch (e) {
      reportError(e);
    } finally {
      setTesting(false);
    }
  };

  return (
    <Card
      title={
        <span className="flex min-w-0 items-center gap-2">
          <Icon className="size-4 shrink-0 text-muted" aria-hidden />
          <span className="truncate">{remote.label}</span>
        </span>
      }
      aside={
        <Menu>
          <MenuTrigger asChild>
            <IconButton label={t("cloudsync.accounts.actions", { name: remote.label })} size="icon-sm">
              <MoreHorizontal />
            </IconButton>
          </MenuTrigger>
          <MenuContent>
            <MenuItem icon={Wifi} onSelect={() => void test()} disabled={testing}>
              {t("cloudsync.accounts.test")}
            </MenuItem>
            <MenuItem icon={KeyRound} onSelect={onReauth}>
              {t("cloudsync.accounts.reauth")}
            </MenuItem>
            <MenuSeparator />
            <MenuItem icon={Trash2} danger onSelect={onDelete}>
              {t("cloudsync.accounts.delete")}
            </MenuItem>
          </MenuContent>
        </Menu>
      }
    >
      <div className="flex flex-col gap-3" data-remote={remote.id}>
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-[13px] text-muted">
            {t(`cloudsync.type.${remote.type}`)}
            {remote.service ? ` · ${t(`cloudsync.service.${remote.service}`, { defaultValue: remote.service })}` : ""}
          </span>
          <StatusBadge status={state.status}>{state.text}</StatusBadge>
          {remote.type === "drive" && <Badge>{t("cloudsync.accounts.notVerified")}</Badge>}
        </div>
        {remote.type === "drive" && <p className="text-xs text-subtle">{t("cloudsync.accounts.notVerifiedHelp")}</p>}
        {remote.session_expires_at && <p className="text-xs text-muted">{t("cloudsync.accounts.session", { when: new Date(remote.session_expires_at).toLocaleDateString() })}</p>}
        {remote.state === "pending_code" && (
          <Button size="sm" variant="primary" className="self-start" onClick={onCode}>
            {t("cloudsync.code.enter")}
          </Button>
        )}
        {(remote.state === "missing" || state.status === "crit") && (
          <Button size="sm" variant="primary" className="self-start" onClick={onReauth}>
            {t("cloudsync.accounts.reauth")}
          </Button>
        )}
        <Switch
          label={t("cloudsync.form.recovery")}
          description={t("cloudsync.accounts.recoveryShort")}
          checked={remote.recovery}
          onCheckedChange={(recovery) => void cloud(`/remotes/${remote.id}`, { recovery }, "PATCH").catch(reportError)}
        />
      </div>
    </Card>
  );
}

export function Accounts() {
  const { t } = useTranslation();
  const remotes = useRemotes();
  const [flow, setFlow] = useState<Flow | null>(null);
  const [deleting, setDeleting] = useState<Remote | null>(null);
  const close = () => setFlow(null);

  return (
    <AppSection
      title={t("cloudsync.accounts.title")}
      description={t("cloudsync.accounts.lead")}
      action={
        <Button variant="primary" onClick={() => setFlow({ step: "form" })}>
          <Plus />
          {t("cloudsync.accounts.add")}
        </Button>
      }
    >
      <Loaded query={remotes}>
        {(list) =>
          list.length === 0 ? (
            <EmptyState
              icon={Cloud}
              title={t("cloudsync.accounts.empty")}
              action={
                <Button variant="primary" onClick={() => setFlow({ step: "form" })}>
                  {t("cloudsync.accounts.add")}
                </Button>
              }
            >
              {t("cloudsync.accounts.emptyLead")}
            </EmptyState>
          ) : (
            <div className="grid gap-3 @2xl:grid-cols-2">
              {list.map((r) => (
                <AccountCard
                  key={r.id}
                  remote={r}
                  onReauth={() => setFlow({ step: "form", remote: r })}
                  onCode={() => setFlow({ step: "code", id: r.id, question: "" })}
                  onDelete={() => setDeleting(r)}
                />
              ))}
            </div>
          )
        }
      </Loaded>

      <Dialog open={flow !== null} onOpenChange={(open) => !open && close()}>
        {flow?.step === "form" && <AccountForm remote={flow.remote} taken={(remotes.data ?? []).map((r) => r.id)} onFlow={setFlow} onClose={close} />}
        {flow?.step === "oauth" && <OAuthPaste flow={flow} onClose={close} />}
        {flow?.step === "code" && <CodeForm flow={flow} onFlow={setFlow} onClose={close} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("cloudsync.accounts.deleteTitle", { name: deleting?.label })}
        confirmLabel={t("cloudsync.accounts.delete")}
        danger
        onConfirm={async () => {
          try {
            await cloud(`/remotes/${deleting!.id}`, undefined, "DELETE");
            toast({ tone: "ok", title: t("cloudsync.accounts.deleted"), description: deleting!.label });
            setDeleting(null);
          } catch (e) {
            toast({ tone: "crit", title: e instanceof ApiError && e.code === "busy" ? t("cloudsync.accounts.inUse") : errorMessage(e) });
          }
        }}
      >
        <p>{t("cloudsync.accounts.deleteLead")}</p>
      </ConfirmDialog>
    </AppSection>
  );
}
