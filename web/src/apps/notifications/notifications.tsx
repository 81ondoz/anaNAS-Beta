// SPDX-License-Identifier: AGPL-3.0-only

// The Notifications app: the channels a notification can leave by (e-mail, Telegram, ntfy, a webhook) and the
// rules that pick which events go out on which channels. Every item also lands in the notification
// centre of the top bar, with or without a channel.
import { useQuery } from "@tanstack/react-query";
import { BellRing, Pencil, Plus, Send, Trash2, Workflow } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, write } from "@/api/client";
import type { components } from "@/api/schema";
import { errorMessage, relativeTime } from "@/lib/format";
import { reportError } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec, type FormValues } from "@/ui/described-form";
import { Badge, Banner, EmptyState, StatusBadge } from "@/ui/feedback";
import { Switch } from "@/ui/form";
import { Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, toast, Tooltip } from "@/ui/overlay";
import { AppSection, AppSections } from "@/ui/app";

type Channel = components["schemas"]["NotifyChannel"];
type Rule = components["schemas"]["NotifyRule"];
type ChannelType = Channel["type"];

const KEYS = ["notify"];
const useChannels = () =>
  useQuery({
    queryKey: ["notify", "channels"],
    queryFn: async () => (await api<{ channels: Channel[] }>("/notifications/channels")).channels,
  });
const useRules = () =>
  useQuery({
    queryKey: ["notify", "rules"],
    queryFn: async () => (await api<{ rules: Rule[] }>("/notifications/rules")).rules,
  });
const notify = <T = void,>(path: string, body?: unknown, method?: string) => write<T>(`/notifications${path}`, { method, body: body ?? {} }, KEYS);

const TYPES: ChannelType[] = ["email", "telegram", "ntfy", "webhook"];
const SEVERITIES = ["info", "warning", "error"] as const;

/** An id from a name: lower case, digits and dashes, starting with a letter (the CloudID pattern). */
function slug(label: string, taken: string[]): string {
  const base =
    label
      .normalize("NFKD")
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^[^a-z]+|-+$/g, "")
      .slice(0, 28)
      .replace(/-+$/, "") || "item";
  let id = base;
  for (let n = 2; taken.includes(id); n++) id = `${base}-${n}`;
  return id;
}

const httpUrl = (v: string) => /^https?:\/\/[^\s/@]+(\/\S*)?$/.test(v);
const intIn = (v: string, lo: number, hi: number) => /^\d+$/.test(v) && Number(v) >= lo && Number(v) <= hi;
const list = (v: string) =>
  v
    .split(",")
    .map((s) => s.trim())
    .filter(Boolean);

// ---- Channels ----

function useChannelSpec(channel: Channel | undefined): FormSpec {
  const { t } = useTranslation();
  const type = (v: FormValues) => String(v.type) as ChannelType;
  const is =
    (...types: ChannelType[]) =>
    (v: FormValues) =>
      types.includes(type(v));
  const need = (msg: string) => (v: unknown) => (String(v).trim() === "" ? msg : undefined);
  const secretHelp = (key: string) => (channel?.has_secret ? `${t(key)} ${t("notify.channel.secretKept")}` : t(key));
  const secret = (when: ChannelType, label: string, help: string, level: FormField["level"], required: boolean): FormField => ({
    key: `secret_${when}`,
    level,
    kind: "password",
    step: "details",
    label: t(label),
    help: secretHelp(help),
    default: "",
    when: is(when),
    validate: (v) => (required && !channel?.has_secret && String(v) === "" ? t("notify.channel.secretNeeded") : String(v).length > 512 ? t("notify.channel.tooLong") : undefined),
  });
  return {
    steps: [
      {
        id: "kind",
        title: t("notify.channel.stepKind"),
        description: t("notify.channel.stepKindLead"),
      },
      { id: "details", title: t("notify.channel.stepDetails") },
    ],
    fields: [
      {
        key: "type",
        level: "basic",
        kind: "select",
        step: "kind",
        label: t("notify.channel.type"),
        help: t("notify.channel.typeHelp"),
        default: "email",
        options: TYPES.map((x) => ({ value: x, label: t(`notify.type.${x}`) })),
        when: () => !channel,
      },
      {
        key: "label",
        level: "basic",
        kind: "text",
        step: "kind",
        label: t("notify.channel.label"),
        help: t("notify.channel.labelHelp"),
        example: t("notify.channel.labelExample"),
        default: "",
        validate: (v) => (String(v).trim() === "" ? t("notify.channel.labelNeeded") : String(v).length > 64 ? t("notify.channel.tooLong") : undefined),
      },
      // E-mail
      {
        key: "host",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.email.host"),
        help: t("notify.email.hostHelp"),
        example: "smtp.example.com",
        default: "",
        when: is("email"),
        validate: need(t("notify.email.hostNeeded")),
      },
      {
        key: "security",
        level: "advanced",
        kind: "select",
        step: "details",
        label: t("notify.email.security"),
        help: t("notify.email.securityHelp"),
        default: "starttls",
        options: [
          { value: "starttls", label: t("notify.email.starttls") },
          { value: "tls", label: t("notify.email.tls") },
        ],
        when: is("email"),
      },
      {
        key: "port",
        level: "advanced",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.email.port"),
        help: t("notify.email.portHelp"),
        placeholder: t("notify.email.portDefault"),
        default: "",
        when: is("email"),
        validate: (v) => (String(v) === "" || intIn(String(v), 1, 65535) ? undefined : t("notify.email.portInvalid")),
      },
      {
        key: "username",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.email.username"),
        help: t("notify.email.usernameHelp"),
        example: "nas@example.com",
        default: "",
        when: is("email"),
      },
      secret("email", "notify.email.password", "notify.email.passwordHelp", "basic", false),
      {
        key: "from",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.email.from"),
        help: t("notify.email.fromHelp"),
        example: "nas@example.com",
        default: "",
        when: is("email"),
        validate: (v) => (/^\S+@\S+$/.test(String(v)) ? undefined : t("notify.email.addressInvalid")),
      },
      {
        key: "to",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.email.to"),
        help: t("notify.email.toHelp"),
        example: "me@example.com, family@example.com",
        default: "",
        when: is("email"),
        validate: (v) => (list(String(v)).length > 0 && list(String(v)).every((a) => /^\S+@\S+$/.test(a)) ? undefined : t("notify.email.addressInvalid")),
      },
      // Telegram
      secret("telegram", "notify.telegram.token", "notify.telegram.tokenHelp", "basic", true),
      {
        key: "chat_id",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.telegram.chat"),
        help: t("notify.telegram.chatHelp"),
        example: "123456789",
        default: "",
        when: is("telegram"),
        validate: need(t("notify.telegram.chatNeeded")),
      },
      {
        key: "api_url",
        level: "advanced",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.telegram.api"),
        help: t("notify.telegram.apiHelp"),
        default: "https://api.telegram.org",
        when: is("telegram"),
        validate: (v) => (httpUrl(String(v)) ? undefined : t("notify.channel.urlInvalid")),
      },
      // ntfy
      {
        key: "server_url",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.ntfy.server"),
        help: t("notify.ntfy.serverHelp"),
        default: "https://ntfy.sh",
        when: is("ntfy"),
        validate: (v) => (httpUrl(String(v)) ? undefined : t("notify.channel.urlInvalid")),
      },
      {
        key: "topic",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.ntfy.topic"),
        help: t("notify.ntfy.topicHelp"),
        example: "ananas-7f3k2q",
        default: "",
        when: is("ntfy"),
        validate: (v) => (/^[A-Za-z0-9_-]{1,64}$/.test(String(v)) ? undefined : t("notify.ntfy.topicInvalid")),
      },
      secret("ntfy", "notify.ntfy.token", "notify.ntfy.tokenHelp", "advanced", false),
      // Webhook
      {
        key: "url",
        level: "basic",
        kind: "text",
        step: "details",
        mono: true,
        label: t("notify.webhook.url"),
        help: t("notify.webhook.urlHelp"),
        example: "https://home.example.com/hooks/nas",
        default: "",
        when: is("webhook"),
        validate: (v) => (httpUrl(String(v)) ? undefined : t("notify.channel.urlInvalid")),
      },
      secret("webhook", "notify.webhook.key", "notify.webhook.keyHelp", "advanced", false),
      {
        key: "clear_secret",
        level: "advanced",
        kind: "switch",
        step: "details",
        label: t("notify.channel.clearSecret"),
        help: t("notify.channel.clearSecretHelp"),
        default: false,
        when: (v) => Boolean(channel?.has_secret) && !is("telegram")(v),
      },
      {
        key: "enabled",
        level: "advanced",
        kind: "switch",
        step: "details",
        label: t("notify.channel.enabled"),
        help: t("notify.channel.enabledHelp"),
        default: true,
      },
    ],
  };
}

const channelValues = (c: Channel): FormValues => ({
  type: c.type,
  label: c.label,
  enabled: c.enabled,
  host: c.config.host ?? "",
  port: c.config.port ? String(c.config.port) : "",
  security: c.config.security ?? "starttls",
  username: c.config.username ?? "",
  from: c.config.from ?? "",
  to: (c.config.to ?? []).join(", "),
  chat_id: c.config.chat_id ?? "",
  api_url: c.config.api_url || "https://api.telegram.org",
  server_url: c.config.server_url || "https://ntfy.sh",
  topic: c.config.topic ?? "",
  url: c.config.url ?? "",
});

function channelBody(v: FormValues, type: ChannelType) {
  const s = (k: string) => String(v[k]).trim();
  const config =
    type === "email"
      ? {
          host: s("host"),
          security: s("security") as "starttls" | "tls",
          username: s("username"),
          from: s("from"),
          to: list(s("to")),
          ...(s("port") ? { port: Number(s("port")) } : {}),
        }
      : type === "telegram"
        ? { chat_id: s("chat_id"), api_url: s("api_url") }
        : type === "ntfy"
          ? { server_url: s("server_url"), topic: s("topic") }
          : { url: s("url") };
  const secret = String(v[`secret_${type}`] ?? "");
  // Absent keeps the stored secret, "" removes it.
  return {
    label: s("label"),
    enabled: v.enabled === true,
    config,
    ...(secret ? { secret } : v.clear_secret === true ? { secret: "" } : {}),
  };
}

function ChannelDialog({ channel, taken, onClose }: { channel?: Channel; taken: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const spec = useChannelSpec(channel);
  const [error, setError] = useState<string>();
  return (
    <FormDialog
      spec={spec}
      title={channel ? t("notify.channel.editTitle", { name: channel.label }) : t("notify.channel.addTitle")}
      submitLabel={channel ? t("common.save") : t("notify.channel.add")}
      initial={formDefaults(spec, channel ? channelValues(channel) : {})}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const type = (channel?.type ?? v.type) as ChannelType;
        try {
          if (channel) await notify(`/channels/${channel.id}`, channelBody(v, type), "PUT");
          else
            await notify("/channels", {
              id: slug(String(v.label), taken),
              type,
              ...channelBody(v, type),
            });
          toast({
            tone: "ok",
            title: t("notify.channel.saved"),
            description: String(v.label),
          });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

function Channels() {
  const { t } = useTranslation();
  const channels = useChannels();
  const [open, setOpen] = useState<{ kind: "new" } | { kind: "edit" | "delete"; channel: Channel } | null>(null);
  const [testing, setTesting] = useState<string>();
  const close = () => setOpen(null);

  const test = async (c: Channel) => {
    setTesting(c.id);
    try {
      const r = await notify<{ sent: boolean; error: string }>(`/channels/${c.id}/test`);
      if (r.sent)
        toast({
          tone: "ok",
          title: t("notify.channel.testSent"),
          description: c.label,
        });
      else
        toast({
          tone: "crit",
          title: t("notify.channel.testFailed"),
          description: r.error,
        });
    } catch (e) {
      reportError(e);
    } finally {
      setTesting(undefined);
    }
  };

  return (
    <AppSection
      title={t("notify.channels")}
      description={t("notify.channelsLead")}
      action={
        <Button variant="primary" onClick={() => setOpen({ kind: "new" })}>
          <Plus />
          {t("notify.channel.add")}
        </Button>
      }
    >
      <Loaded query={channels}>
        {(list) =>
          list.length === 0 ? (
            <EmptyState icon={Send} title={t("notify.channel.none")} action={null}>
              {t("notify.channel.noneBody")}
            </EmptyState>
          ) : (
            <Table>
              <thead>
                <tr>
                  <Th>{t("notify.channel.label")}</Th>
                  <Th>{t("notify.channel.type")}</Th>
                  <Th>{t("notify.channel.lastSent")}</Th>
                  <Th className="w-0">
                    <span className="sr-only">{t("common.actions")}</span>
                  </Th>
                </tr>
              </thead>
              <tbody>
                {list.map((c) => (
                  <Tr key={c.id} data-channel={c.id}>
                    <Td>
                      <span className="flex flex-wrap items-center gap-2">
                        <span className="font-medium text-fg">{c.label}</span>
                        {!c.enabled && <StatusBadge status="idle">{t("notify.off")}</StatusBadge>}
                      </span>
                      {c.last_error && <span className="block text-xs text-crit-text">{c.last_error}</span>}
                    </Td>
                    <Td>{t(`notify.type.${c.type}`)}</Td>
                    <Td>{c.last_sent > 0 ? relativeTime(c.last_sent) : t("notify.never")}</Td>
                    <Td>
                      <span className="flex justify-end gap-1">
                        <Button size="sm" loading={testing === c.id} onClick={() => void test(c)}>
                          <Send />
                          {t("notify.channel.test")}
                        </Button>
                        <Tooltip content={t("common.edit")}>
                          <IconButton
                            label={t("notify.channel.editTitle", {
                              name: c.label,
                            })}
                            size="icon-sm"
                            onClick={() => setOpen({ kind: "edit", channel: c })}
                          >
                            <Pencil />
                          </IconButton>
                        </Tooltip>
                        <Tooltip content={t("common.delete")}>
                          <IconButton
                            label={t("notify.channel.deleteTitle", {
                              name: c.label,
                            })}
                            size="icon-sm"
                            onClick={() => setOpen({ kind: "delete", channel: c })}
                          >
                            <Trash2 />
                          </IconButton>
                        </Tooltip>
                      </span>
                    </Td>
                  </Tr>
                ))}
              </tbody>
            </Table>
          )
        }
      </Loaded>
      <Dialog open={open?.kind === "new" || open?.kind === "edit"} onOpenChange={(o) => !o && close()}>
        {(open?.kind === "new" || open?.kind === "edit") && (
          <ChannelDialog channel={open.kind === "edit" ? open.channel : undefined} taken={channels.data?.map((c) => c.id) ?? []} onClose={close} />
        )}
      </Dialog>
      <ConfirmDialog
        open={open?.kind === "delete"}
        onOpenChange={(o) => !o && close()}
        danger
        title={open?.kind === "delete" ? t("notify.channel.deleteTitle", { name: open.channel.label }) : ""}
        confirmLabel={t("common.delete")}
        onConfirm={async () => {
          if (open?.kind !== "delete") return;
          await notify(`/channels/${open.channel.id}`, undefined, "DELETE").catch(reportError);
          close();
        }}
      >
        {t("notify.channel.deleteBody")}
      </ConfirmDialog>
    </AppSection>
  );
}

// ---- Rules ----

function useRuleSpec(channels: Channel[]): FormSpec {
  const { t } = useTranslation();
  return {
    fields: [
      {
        key: "pattern",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("notify.rule.pattern"),
        help: t("notify.rule.patternHelp"),
        example: "storage.pool.",
        default: "",
        validate: (v) => (/^(\*|[a-z][a-z0-9_]*(\.[a-z0-9_]+)*\.?)$/.test(String(v)) && String(v).length <= 64 ? undefined : t("notify.rule.patternInvalid")),
      },
      {
        key: "min_severity",
        level: "basic",
        kind: "select",
        label: t("notify.rule.severity"),
        help: t("notify.rule.severityHelp"),
        default: "warning",
        options: SEVERITIES.map((s) => ({
          value: s,
          label: t(`notify.severity.${s}`),
        })),
      },
      ...channels.map((c): FormField => ({
        key: `ch:${c.id}`,
        level: "basic",
        kind: "switch",
        label: t("notify.rule.sendTo", { name: c.label }),
        help: t(`notify.type.${c.type}`),
        default: false,
      })),
      {
        key: "rate_minutes",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("notify.rule.rate"),
        help: t("notify.rule.rateHelp"),
        default: "0",
        validate: (v) => (intIn(String(v), 0, 1440) ? undefined : t("notify.rule.rateInvalid")),
      },
      {
        key: "enabled",
        level: "advanced",
        kind: "switch",
        label: t("notify.rule.enabled"),
        help: t("notify.rule.enabledHelp"),
        default: true,
      },
    ],
  };
}

function RuleDialog({ rule, channels, taken, onClose }: { rule?: Rule; channels: Channel[]; taken: string[]; onClose: () => void }) {
  const { t } = useTranslation();
  const spec = useRuleSpec(channels);
  const [error, setError] = useState<string>();
  const initial: FormValues = rule
    ? {
        pattern: rule.pattern,
        min_severity: rule.min_severity,
        rate_minutes: String(rule.rate_minutes),
        enabled: rule.enabled,
        ...Object.fromEntries(rule.channels.map((c) => [`ch:${c}`, true])),
      }
    : {};
  return (
    <FormDialog
      spec={spec}
      title={rule ? t("notify.rule.editTitle", { pattern: rule.pattern }) : t("notify.rule.addTitle")}
      submitLabel={rule ? t("common.save") : t("notify.rule.add")}
      initial={formDefaults(spec, initial)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const body = {
          id: rule?.id ?? slug(String(v.pattern).replace("*", "all"), taken),
          pattern: String(v.pattern),
          min_severity: v.min_severity as Rule["min_severity"],
          // A channel deleted since stays out; one the form does not know is kept as it was.
          channels: [...channels.filter((c) => v[`ch:${c.id}`] === true).map((c) => c.id), ...(rule?.channels.filter((id) => !channels.some((c) => c.id === id)) ?? [])],
          rate_minutes: Number(v.rate_minutes),
          enabled: v.enabled === true,
        };
        try {
          if (rule) await notify(`/rules/${rule.id}`, body, "PUT");
          else await notify("/rules", body);
          toast({
            tone: "ok",
            title: t("notify.rule.saved"),
            description: body.pattern,
          });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {channels.length === 0 && <Banner status="info" title={t("notify.rule.noChannel")} />}
    </FormDialog>
  );
}

function Rules() {
  const { t } = useTranslation();
  const rules = useRules();
  const channels = useChannels();
  const [open, setOpen] = useState<{ kind: "new" } | { kind: "edit" | "delete"; rule: Rule } | null>(null);
  const close = () => setOpen(null);
  const name = (id: string) => channels.data?.find((c) => c.id === id)?.label ?? id;
  const toggle = (r: Rule, enabled: boolean) => void notify(`/rules/${r.id}`, { ...r, enabled }, "PUT").catch(reportError);

  return (
    <AppSection
      title={t("notify.rules")}
      description={t("notify.rulesLead")}
      action={
        <Button variant="primary" onClick={() => setOpen({ kind: "new" })} disabled={!channels.data}>
          <Plus />
          {t("notify.rule.add")}
        </Button>
      }
    >
      {channels.data?.length === 0 && <Banner status="info" title={t("notify.rule.centreOnly")} />}
      <Loaded query={rules}>
        {(list) => (
          <Table>
            <thead>
              <tr>
                <Th>{t("notify.rule.pattern")}</Th>
                <Th>{t("notify.rule.severity")}</Th>
                <Th>{t("notify.rule.channels")}</Th>
                <Th>{t("notify.rule.enabled")}</Th>
                <Th className="w-0">
                  <span className="sr-only">{t("common.actions")}</span>
                </Th>
              </tr>
            </thead>
            <tbody>
              {list.map((r) => (
                <Tr key={r.id} data-rule={r.id}>
                  <Td>
                    <code className="text-[13px] text-fg">{r.pattern}</code>
                    <span className="block text-xs text-muted">{t(`notify.catalogue.${r.id}`, { defaultValue: "" })}</span>
                  </Td>
                  <Td>
                    {t("notify.rule.atLeast", {
                      severity: t(`notify.severity.${r.min_severity}`),
                    })}
                  </Td>
                  <Td>
                    <span className="flex flex-wrap gap-1">
                      {r.channels.length === 0 ? <span className="text-xs text-muted">{t("notify.rule.centre")}</span> : r.channels.map((c) => <Badge key={c}>{name(c)}</Badge>)}
                      {r.rate_minutes > 0 && (
                        <span className="text-xs text-muted">
                          {t("notify.rule.rateShort", {
                            count: r.rate_minutes,
                          })}
                        </span>
                      )}
                    </span>
                  </Td>
                  <Td>
                    <Switch
                      label={t("notify.rule.toggle", { pattern: r.pattern })}
                      className="justify-start [&>label]:sr-only"
                      checked={r.enabled}
                      onCheckedChange={(on) => toggle(r, on)}
                    />
                  </Td>
                  <Td>
                    <span className="flex justify-end gap-1">
                      <Tooltip content={t("common.edit")}>
                        <IconButton
                          label={t("notify.rule.editTitle", {
                            pattern: r.pattern,
                          })}
                          size="icon-sm"
                          onClick={() => setOpen({ kind: "edit", rule: r })}
                        >
                          <Pencil />
                        </IconButton>
                      </Tooltip>
                      <Tooltip content={t("common.delete")}>
                        <IconButton
                          label={t("notify.rule.deleteTitle", {
                            pattern: r.pattern,
                          })}
                          size="icon-sm"
                          onClick={() => setOpen({ kind: "delete", rule: r })}
                        >
                          <Trash2 />
                        </IconButton>
                      </Tooltip>
                    </span>
                  </Td>
                </Tr>
              ))}
            </tbody>
          </Table>
        )}
      </Loaded>
      <Dialog open={open?.kind === "new" || open?.kind === "edit"} onOpenChange={(o) => !o && close()}>
        {(open?.kind === "new" || open?.kind === "edit") && channels.data && (
          <RuleDialog rule={open.kind === "edit" ? open.rule : undefined} channels={channels.data} taken={rules.data?.map((r) => r.id) ?? []} onClose={close} />
        )}
      </Dialog>
      <ConfirmDialog
        open={open?.kind === "delete"}
        onOpenChange={(o) => !o && close()}
        danger
        title={open?.kind === "delete" ? t("notify.rule.deleteTitle", { pattern: open.rule.pattern }) : ""}
        confirmLabel={t("common.delete")}
        onConfirm={async () => {
          if (open?.kind !== "delete") return;
          await notify(`/rules/${open.rule.id}`, undefined, "DELETE").catch(reportError);
          close();
        }}
      >
        {t("notify.rule.deleteBody")}
      </ConfirmDialog>
    </AppSection>
  );
}

type Section = "channels" | "rules";

export default function Notifications() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("channels");
  return (
    <AppSections
      label={t("notify.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "channels", label: t("notify.channels"), icon: BellRing },
        { id: "rules", label: t("notify.rules"), icon: Workflow },
      ]}
    >
      {section === "channels" ? <Channels /> : <Rules />}
    </AppSections>
  );
}
