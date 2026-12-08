// SPDX-License-Identifier: AGPL-3.0-only

// System → Certificate: the interface name, how its certificate is made (the anaNAS interface CA, ACME
// DNS-01, or a pair in api.yaml), the certificate in use, and the CA to install on the devices that should trust it.
import { useQuery } from "@tanstack/react-query";
import { Download, Pencil, RefreshCw } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, write, type Certificate as Cert } from "@/api/client";
import { errorMessage, relativeTime } from "@/lib/format";
import { reportError, useCan } from "@/shell/centres";
import { Button } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec, type FormValues } from "@/ui/described-form";
import { Banner, StatusBadge, type Status } from "@/ui/feedback";
import { Card, DetailList } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { Dialog, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";
import { Heading } from "@/ui/heading";

const KEYS = ["certificate"];
const LETS_ENCRYPT = "https://acme-v02.api.letsencrypt.org/directory";
const DAY = 86_400_000;

const useCertificate = () =>
  useQuery({
    queryKey: KEYS,
    queryFn: () => api<Cert>("/network/certificate"),
    // An ACME issuance runs in the background: ask again until it ends.
    refetchInterval: (q) => (q.state.data?.acme_state.issuing ? 3000 : 60_000),
  });

const LABEL = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

/** A DNS name in lower case, or "" for "by address only". ACME needs a public name, so at least one dot. */
export function nameProblem(name: string, acme: boolean, t: (k: string) => string): string | undefined {
  if (name === "") return acme ? t("system.cert.nameNeeded") : undefined;
  if (name.length > 253 || !name.split(".").every((l) => LABEL.test(l))) return t("system.cert.nameInvalid");
  if (name === "localhost" || name.endsWith(".localhost") || /^[\d.]+$/.test(name)) return t("system.cert.nameLocal");
  if (acme && !name.includes(".")) return t("system.cert.namePublic");
  return undefined;
}

function useSpec(cert: Cert): FormSpec {
  const { t } = useTranslation();
  const acme = (v: FormValues) => v.mode === "acme";
  const provider = (p: string) => (v: FormValues) => acme(v) && v.provider === p;
  const required = (v: unknown) => (String(v).trim() === "" ? t("system.cert.required") : undefined);
  return {
    fields: [
      {
        key: "name",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.cert.name"),
        help: t("system.cert.nameHelp"),
        example: "nas.home.arpa",
        default: "",
        validate: (v, all) => nameProblem(String(v), all.mode === "acme", t),
      },
      ...(cert.mode === "file"
        ? []
        : [
            {
              key: "mode",
              level: "basic" as const,
              kind: "select" as const,
              label: t("system.cert.mode"),
              help: t("system.cert.modeHelp"),
              default: "self_signed",
              options: [
                { value: "self_signed", label: t("system.cert.modes.self_signed") },
                { value: "acme", label: t("system.cert.modes.acme") },
              ],
            },
          ]),
      {
        key: "provider",
        level: "basic",
        kind: "select",
        label: t("system.cert.provider"),
        help: t("system.cert.providerHelp"),
        default: "duckdns",
        options: [
          { value: "duckdns", label: "DuckDNS" },
          { value: "cloudflare", label: "Cloudflare" },
          { value: "acme-dns", label: "acme-dns" },
        ],
        when: acme,
      },
      { key: "zone_id", level: "basic", kind: "text", mono: true, label: t("system.cert.zone"), help: t("system.cert.zoneHelp"), default: "", validate: required, when: provider("cloudflare") },
      {
        key: "api_url",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("system.cert.apiUrl"),
        help: t("system.cert.apiUrlHelp"),
        example: "https://auth.acme-dns.io",
        default: "",
        validate: (v) => (/^https:\/\/\S+$/.test(String(v)) ? undefined : t("system.cert.https")),
        when: provider("acme-dns"),
      },
      { key: "username", level: "basic", kind: "text", mono: true, label: t("system.cert.username"), help: t("system.cert.usernameHelp"), default: "", validate: required, when: provider("acme-dns") },
      { key: "subdomain", level: "basic", kind: "text", mono: true, label: t("system.cert.subdomain"), help: t("system.cert.subdomainHelp"), default: "", validate: required, when: provider("acme-dns") },
      {
        key: "token",
        level: "basic",
        kind: "password",
        label: t("system.cert.token"),
        help: `${t("system.cert.tokenHelp")} ${cert.has_token ? t("system.cert.tokenStored") : ""}`.trim(),
        default: "",
        // A stored token is kept when the field stays empty; it is never shown again. The backend keeps it only for the
        // same provider and account: after a change of those it must be typed again.
        validate: (v, all) => {
          if (String(v) !== "") return undefined;
          if (!cert.has_token) return t("system.cert.required");
          return sameAccount(cert, all) ? undefined : t("system.cert.tokenAgain");
        },
        when: acme,
      },
      {
        key: "email",
        level: "basic",
        kind: "text",
        label: t("system.cert.email"),
        help: t("system.cert.emailHelp"),
        example: "admin@example.com",
        default: "",
        validate: (v) => (v === "" || /^[^\s@]+@[^\s@]+$/.test(String(v)) ? undefined : t("system.cert.emailInvalid")),
        when: acme,
      },
      {
        key: "directory",
        level: "advanced",
        kind: "text",
        mono: true,
        label: t("system.cert.directory"),
        help: t("system.cert.directoryHelp"),
        default: LETS_ENCRYPT,
        validate: (v) => (/^https:\/\/\S+$/.test(String(v)) ? undefined : t("system.cert.https")),
        when: acme,
      },
      {
        key: "accept_terms",
        level: "basic",
        kind: "switch",
        label: t("system.cert.terms"),
        help: t("system.cert.termsHelp"),
        default: false,
        validate: (v) => (v === true ? undefined : t("system.cert.termsNeeded")),
        when: acme,
      },
    ],
  };
}

/** Whether the form still names the provider and account the stored token was given for. */
function sameAccount(cert: Cert, v: FormValues) {
  const a = cert.acme;
  if (!a) return false;
  const s = (k: string) => String(v[k] ?? "").trim();
  const p = s("provider");
  if (p !== a.provider) return false;
  if (p === "cloudflare") return s("zone_id") === (a.zone_id ?? "");
  if (p === "acme-dns") return s("api_url") === (a.api_url ?? "") && s("username") === (a.username ?? "") && s("subdomain") === (a.subdomain ?? "");
  return true;
}

/** What PUT /network/certificate gets: only the members of the chosen provider, the token only when typed. */
function body(cert: Cert, v: FormValues) {
  const mode = cert.mode === "file" ? "file" : String(v.mode);
  if (mode !== "acme") return { mode, name: String(v.name) };
  const p = String(v.provider);
  const s = (k: string) => String(v[k]).trim();
  return {
    mode,
    name: String(v.name),
    acme: {
      provider: p,
      directory: s("directory"),
      ...(s("email") ? { email: s("email") } : {}),
      ...(p === "cloudflare" ? { zone_id: s("zone_id") } : {}),
      ...(p === "acme-dns" ? { api_url: s("api_url"), username: s("username"), subdomain: s("subdomain") } : {}),
    },
    ...(v.token ? { token: String(v.token) } : {}),
    accept_terms: v.accept_terms === true,
  };
}

function EditDialog({ cert, onClose }: { cert: Cert; onClose: () => void }) {
  const { t } = useTranslation();
  const spec = useSpec(cert);
  const [error, setError] = useState<string>();
  const a = cert.acme;
  const initial = formDefaults(spec, {
    name: cert.name,
    mode: cert.mode === "file" ? "self_signed" : cert.mode,
    ...(a ? { provider: a.provider, directory: a.directory || LETS_ENCRYPT, email: a.email ?? "", zone_id: a.zone_id ?? "", api_url: a.api_url ?? "", username: a.username ?? "", subdomain: a.subdomain ?? "" } : {}),
  });
  return (
    <FormDialog
      spec={spec}
      title={t("system.cert.edit")}
      submitLabel={t("common.save")}
      initial={initial}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          const next = await write<Cert>("/network/certificate", { method: "PUT", body: body(cert, v) }, KEYS);
          toast({ tone: "ok", title: t(next.acme_state.issuing ? "system.cert.issuing" : "system.saved") });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {cert.mode === "file" && <Banner status="info" title={t("system.cert.fileOnlyName")} />}
      {cert.ca_available && cert.name !== "" && <Banner status="warn" title={t("system.cert.newCa")} />}
    </FormDialog>
  );
}

function expiry(cert: Cert): { status: Status; days: number } {
  const days = Math.floor((Date.parse(cert.not_after) - Date.now()) / DAY);
  return { status: days < 0 ? "crit" : days < 30 ? "warn" : "ok", days };
}

function InUse({ cert }: { cert: Cert }) {
  const { t, i18n } = useTranslation();
  const date = (s: string) => new Date(s).toLocaleDateString(i18n.language, { year: "numeric", month: "short", day: "numeric" });
  const left = expiry(cert);
  return (
    <Card
      title={t("system.cert.inUse")}
      aside={<StatusBadge status={left.status}>{left.days < 0 ? t("system.cert.expired") : t("system.cert.daysLeft", { count: left.days })}</StatusBadge>}
    >
      <DetailList
        items={[
          { label: t("system.cert.mode"), value: t(`system.cert.modes.${cert.mode}`) },
          { label: t("system.cert.issuer"), value: cert.issuer },
          { label: t("system.cert.validFrom"), value: date(cert.not_before) },
          { label: t("system.cert.validUntil"), value: date(cert.not_after) },
        ]}
      />
      <Heading className="mt-4 mb-1.5 text-xs font-medium text-muted">{t("system.cert.names")}</Heading>
      <ul className="flex flex-wrap gap-1.5" aria-label={t("system.cert.names")}>
        {cert.names.map((n) => (
          <li key={n} className="rounded-md bg-sunken px-2 py-0.5 font-mono text-xs text-fg">
            {n}
          </li>
        ))}
      </ul>
      <Heading className="mt-4 mb-1.5 text-xs font-medium text-muted">{t("system.cert.fingerprint")}</Heading>
      <code className="block rounded-md bg-sunken px-2.5 py-2 font-mono text-xs leading-5 break-all text-fg">{cert.fingerprint_sha256.match(/.{2}/g)?.join(":")}</code>
      <p className="mt-1.5 text-xs text-muted">{t("system.cert.fingerprintHelp")}</p>
    </Card>
  );
}

const DEVICES = ["ios", "android", "windows", "macos"] as const;

function InstallCa({ cert }: { cert: Cert }) {
  const { t } = useTranslation();
  return (
    <Card title={t("system.cert.caTitle")}>
      <div className="flex flex-col gap-3 text-[13px] text-fg">
        <p className="text-muted">{t("system.cert.caLead")}</p>
        {/* A plain link, not a script download: on a phone the browser hands the file to the system installer. */}
        <Button variant="primary" className="self-start" asChild>
          <a href="/api/v1/network/certificate/ca" download="ananas-interface-ca.crt">
            <Download />
            {t("system.cert.caDownload")}
          </a>
        </Button>
        <ol className="flex flex-col gap-2">
          {DEVICES.map((d) => (
            <li key={d}>
              <span className="font-medium">{t(`system.cert.devices.${d}`)}</span> <span className="text-muted">{t(`system.cert.devices.${d}Steps`)}</span>
            </li>
          ))}
        </ol>
        {cert.name !== "" && <p className="text-xs text-muted">{t("system.cert.caScope", { name: cert.name })}</p>}
      </div>
    </Card>
  );
}

export function Certificate() {
  const { t } = useTranslation();
  const canWrite = useCan("network.write");
  const query = useCertificate();
  const [editing, setEditing] = useState(false);
  const [renewing, setRenewing] = useState(false);

  const renew = async () => {
    setRenewing(true);
    try {
      const next = await write<Cert>("/network/certificate/renew", {}, KEYS);
      toast({ tone: "ok", title: t(next.acme_state.issuing ? "system.cert.issuing" : "system.cert.renewed") });
    } catch (e) {
      reportError(e);
    } finally {
      setRenewing(false);
    }
  };

  return (
    <Loaded query={query}>
      {(cert) => (
        <AppSection
          title={t("system.cert.title")}
          description={t("system.cert.lead")}
          action={
            canWrite && (
              <>
                {cert.mode !== "file" && (
                  <Button loading={renewing} disabled={cert.acme_state.issuing} onClick={() => void renew()}>
                    <RefreshCw />
                    {t("system.cert.renew")}
                  </Button>
                )}
                <Button variant="primary" onClick={() => setEditing(true)}>
                  <Pencil />
                  {t("system.cert.edit")}
                </Button>
              </>
            )
          }
        >
          <Card title={t("system.cert.name")}>
            <div className="flex flex-col gap-2 text-[13px]">
              <p className={cert.name ? "font-mono text-fg" : "text-muted"}>{cert.name || t("system.cert.noName")}</p>
              <p className="text-muted">{t(cert.name ? "system.cert.nameBody" : "system.cert.noNameBody")}</p>
              {cert.mode === "file" && <Banner status="info" title={t("system.cert.fileMode")} />}
            </div>
          </Card>
          {cert.acme_state.issuing && <Banner status="info" title={t("system.cert.issuingNow")} />}
          {!cert.acme_state.issuing && cert.acme_state.error && (
            <Banner status="crit" title={t("system.cert.acmeFailed", { when: cert.acme_state.at ? relativeTime(cert.acme_state.at) : "" })}>
              {cert.acme_state.error}
            </Banner>
          )}
          <InUse cert={cert} />
          {cert.ca_available && <InstallCa cert={cert} />}
          <Dialog open={editing} onOpenChange={setEditing}>
            {editing && <EditDialog cert={cert} onClose={() => setEditing(false)} />}
          </Dialog>
        </AppSection>
      )}
    </Loaded>
  );
}
