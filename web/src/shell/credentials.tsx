// SPDX-License-Identifier: AGPL-3.0-only

// The two device credentials of the account panel: passkeys, a whole sign-in on the interface name,
// and the phones that approve a sign-in through the QR code. Adding or removing either needs a fresh
// confirmation, which request() asks for when the server wants one.
import { useQuery } from "@tanstack/react-query";
import { Fingerprint, Plus, Smartphone, Trash2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, useSession, write, type ApprovalDevice, type Passkey } from "@/api/client";
import { createPasskey, enrolDevice, forgetDevice, localDevices, onInterfaceName, passkeysSupported, type CreateOptions } from "@/auth/credentials";
import { errorMessage, relativeTime } from "@/lib/format";
import { useCan } from "@/shell/centres";
import { setAppIntent, openApp } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { Badge, Banner } from "@/ui/feedback";
import { Field, Input, OtpInput } from "@/ui/form";
import { Heading } from "@/ui/heading";
import { ConfirmDialog, toast } from "@/ui/overlay";

const ALGORITHMS: Record<number, string> = { [-7]: "ES256", [-8]: "EdDSA", [-257]: "RS256" };

/** One credential: its name, when it was made and last used, and Remove. */
function Row({ name, badge, created, used, onRemove }: { name: string; badge?: string; created: string; used: string | null; onRemove: () => void }) {
  const { t } = useTranslation();
  return (
    <li className="flex items-center gap-3 py-2">
      <div className="min-w-0 flex-1">
        <p className="flex items-center gap-2 truncate text-[13px] font-medium text-fg">
          {name}
          {badge && <Badge>{badge}</Badge>}
        </p>
        <p className="text-xs text-muted">{t("credentials.dates", { created: relativeTime(created), used: used ? relativeTime(used) : t("system.never") })}</p>
      </div>
      <IconButton label={t("credentials.remove", { name })} size="icon-sm" onClick={onRemove}>
        <Trash2 />
      </IconButton>
    </li>
  );
}

function Remove({ what, name, path, keys, onDone, onClose }: { what: string; name: string; path: string; keys: string[]; onDone?: () => Promise<unknown>; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  return (
    <ConfirmDialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("credentials.removeTitle", { name })}
      confirmLabel={t("credentials.removeConfirm")}
      danger
      onConfirm={async () => {
        try {
          await write(path, { method: "DELETE" }, keys);
          await onDone?.();
          toast({ tone: "ok", title: t("credentials.removed", { name }) });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      <p>{what}</p>
      {error && <Banner status="crit" title={error} className="mt-3" />}
    </ConfirmDialog>
  );
}

export function Passkeys({ onLeave }: { onLeave: () => void }) {
  const { t } = useTranslation();
  const canCert = useCan("network.write");
  const list = useQuery({ queryKey: ["passkeys"], queryFn: () => api<{ passkeys: Passkey[]; rp_id: string }>("/me/passkeys") });
  const [options, setOptions] = useState<CreateOptions | null>(null);
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [removing, setRemoving] = useState<Passkey | null>(null);

  const rpId = list.data?.rp_id ?? "";
  const usable = passkeysSupported() && onInterfaceName(rpId);

  // Two clicks on purpose: the options (and the fresh confirmation) first, then the browser's own dialog straight
  // from a click, since some browsers (Safari) refuse a passkey that is not created in answer to one.
  const begin = async () => {
    setBusy(true);
    setError(undefined);
    try {
      setOptions(await api<CreateOptions>("/me/passkeys/options", { method: "POST" }));
      setName(t("credentials.passkeyDefault"));
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const create = async () => {
    if (!options) return;
    setBusy(true);
    setError(undefined);
    try {
      await write("/me/passkeys", { body: await createPasskey(options, name.trim()) }, ["passkeys"]);
      toast({ tone: "ok", title: t("credentials.passkeyAdded") });
      setOptions(null);
    } catch (e) {
      setError(errorMessage(e));
      setOptions(null); // the challenge is spent
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="flex flex-col gap-3" aria-labelledby="passkeys-title">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Heading id="passkeys-title" className="flex items-center gap-2 text-sm font-semibold text-fg">
          <Fingerprint className="size-4 text-muted" />
          {t("credentials.passkeys")}
        </Heading>
        {usable && !options && (
          <Button size="sm" loading={busy} onClick={() => void begin()}>
            <Plus />
            {t("credentials.addPasskey")}
          </Button>
        )}
      </div>
      <p className="text-[13px] text-muted">{t("credentials.passkeysLead")}</p>
      {!usable && list.data && (
        <Banner
          status="info"
          title={t(rpId ? "credentials.wrongName" : "credentials.noName", { name: rpId })}
          action={
            canCert ? (
              <Button
                size="sm"
                onClick={() => {
                  setAppIntent("system", "certificate");
                  openApp("system");
                  onLeave();
                }}
              >
                {t("credentials.openCertificate")}
              </Button>
            ) : rpId ? (
              <Button size="sm" asChild>
                <a href={`https://${rpId}${location.port ? `:${location.port}` : ""}/`}>{t("credentials.goToName", { name: rpId })}</a>
              </Button>
            ) : undefined
          }
        >
          {t(passkeysSupported() ? "credentials.needName" : "credentials.unsupported")}
        </Banner>
      )}
      {options && (
        <form
          className="flex flex-col gap-3 rounded-lg border border-border bg-sunken/50 p-3"
          onSubmit={(e) => {
            e.preventDefault();
            void create();
          }}
        >
          <Field label={t("credentials.passkeyName")} hint={t("credentials.passkeyNameHint")}>
            <Input value={name} onChange={(e) => setName(e.target.value)} maxLength={64} autoFocus />
          </Field>
          <div className="flex justify-end gap-2">
            <Button onClick={() => setOptions(null)} disabled={busy}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" variant="primary" loading={busy} disabled={!name.trim()}>
              <Fingerprint />
              {t("credentials.createPasskey")}
            </Button>
          </div>
        </form>
      )}
      {error && <Banner status="crit" title={error} />}
      {list.error && <Banner status="crit" title={errorMessage(list.error)} />}
      {(list.data?.passkeys.length ?? 0) > 0 && (
        <ul className="divide-y divide-border" aria-label={t("credentials.passkeys")}>
          {list.data!.passkeys.map((p) => (
            <Row key={p.id} name={p.name} badge={ALGORITHMS[p.algorithm]} created={p.created_at} used={p.last_used_at} onRemove={() => setRemoving(p)} />
          ))}
        </ul>
      )}
      {removing && (
        <Remove what={t("credentials.removePasskeyBody")} name={removing.name} path={`/me/passkeys/${removing.id}`} keys={["passkeys"]} onClose={() => setRemoving(null)} />
      )}
    </section>
  );
}

export function Phones() {
  const { t } = useTranslation();
  const user = useSession().data?.user;
  const list = useQuery({ queryKey: ["devices"], queryFn: async () => (await api<{ devices: ApprovalDevice[] }>("/me/devices")).devices });
  const local = useQuery({ queryKey: ["local-devices"], queryFn: localDevices });
  const [enrolling, setEnrolling] = useState(false);
  const [name, setName] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [removing, setRemoving] = useState<ApprovalDevice | null>(null);

  if (!user?.totp_enabled) return null; // a phone is enrolled with a TOTP code, and goes with the second factor
  const here = new Set((local.data ?? []).map((d) => d.id));

  const enrol = async (value = code) => {
    if (!name.trim() || value.length !== 6) return;
    setBusy(true);
    setError(undefined);
    try {
      await enrolDevice(name.trim(), value, user.username);
      await local.refetch();
      toast({ tone: "ok", title: t("credentials.phoneAdded") });
      setEnrolling(false);
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setCode(""); // a code is good for one attempt
      setBusy(false);
    }
  };

  return (
    <section className="flex flex-col gap-3" aria-labelledby="phones-title">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Heading id="phones-title" className="flex items-center gap-2 text-sm font-semibold text-fg">
          <Smartphone className="size-4 text-muted" />
          {t("credentials.phones")}
        </Heading>
        {!enrolling && (
          <Button
            size="sm"
            onClick={() => {
              setEnrolling(true);
              setName(t("credentials.phoneDefault"));
              setError(undefined);
            }}
          >
            <Plus />
            {t("credentials.addPhone")}
          </Button>
        )}
      </div>
      <p className="text-[13px] text-muted">{t("credentials.phonesLead")}</p>
      {enrolling && (
        <form
          className="flex flex-col gap-3 rounded-lg border border-border bg-sunken/50 p-3"
          onSubmit={(e) => {
            e.preventDefault();
            void enrol();
          }}
        >
          <Banner status="info" title={t("credentials.origin", { origin: location.origin })}>
            {t("credentials.originBody")}
          </Banner>
          <Field label={t("credentials.phoneName")} hint={t("credentials.phoneNameHint")}>
            <Input value={name} onChange={(e) => setName(e.target.value)} maxLength={64} autoFocus />
          </Field>
          <Field label={t("auth.code")} hint={t("credentials.phoneCodeHint")}>
            <OtpInput value={code} onChange={setCode} onComplete={(v) => void enrol(v)} disabled={busy} />
          </Field>
          <div className="flex justify-end gap-2">
            <Button onClick={() => setEnrolling(false)} disabled={busy}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" variant="primary" loading={busy} disabled={!name.trim() || code.length !== 6}>
              <Smartphone />
              {t("credentials.enrolPhone")}
            </Button>
          </div>
        </form>
      )}
      {error && <Banner status="crit" title={error} />}
      {list.error && <Banner status="crit" title={errorMessage(list.error)} />}
      {(list.data?.length ?? 0) > 0 && (
        <ul className="divide-y divide-border" aria-label={t("credentials.phones")}>
          {list.data!.map((d) => (
            <Row
              key={d.id}
              name={d.name}
              badge={here.has(d.id) ? t("credentials.thisBrowser") : undefined}
              created={d.created_at}
              used={d.last_used_at}
              onRemove={() => setRemoving(d)}
            />
          ))}
        </ul>
      )}
      {removing && (
        <Remove
          what={t("credentials.removePhoneBody")}
          name={removing.name}
          path={`/me/devices/${removing.id}`}
          keys={["devices"]}
          onDone={async () => {
            if (here.has(removing.id)) await forgetDevice(removing.id);
            await local.refetch();
          }}
          onClose={() => setRemoving(null)}
        />
      )}
    </section>
  );
}
