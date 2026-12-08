// SPDX-License-Identifier: AGPL-3.0-only

// The two screens before the desktop: the first run (create the administrator with its authenticator and
// recovery codes) and the sign-in. Passwords, the TOTP secret and the recovery codes live only in component
// state: nothing here is written to the browser storage.
import { useQuery } from "@tanstack/react-query";
import { Check, Copy, Download, Fingerprint, KeyRound, Moon, Smartphone, Sun } from "lucide-react";
import qrcode from "qrcode-generator";
import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { api, ApiError, login, queryClient, signIn, type Approval } from "@/api/client";
import { edition } from "@/ext/edition";
import { languages, type Language } from "@/i18n";
import { errorMessage } from "@/lib/format";
import { Button, IconButton } from "@/ui/button";
import { Badge, Banner } from "@/ui/feedback";
import { Checkbox, Field, Input, OtpInput, PasswordInput, Segmented } from "@/ui/form";
import { Stepper } from "@/ui/layout";
import { toast } from "@/ui/overlay";
import { useTheme } from "@/ui/theme";
import { Logo } from "@/ui/app";

import { getPasskey, passkeysSupported, type GetOptions } from "./credentials";

export function AuthShell({ title, subtitle, children }: { title: string; subtitle: string; children: ReactNode }) {
  const { t, i18n } = useTranslation();
  const { resolved, setChoice } = useTheme();
  return (
    <div className="flex min-h-dvh flex-col items-center justify-center gap-6 p-4" style={{ background: "var(--backdrop)" }}>
      <main className="w-full max-w-md rounded-xl border border-border bg-raised p-6 shadow-lg sm:p-8">
        <div className="mb-6 flex items-center gap-3">
          <Logo size={40} />
          <div className="min-w-0">
            <h1 className="text-lg font-semibold tracking-tight text-fg">{title}</h1>
            <p className="text-[13px] text-muted">{subtitle}</p>
          </div>
        </div>
        {children}
      </main>
      <footer className="flex items-center gap-2">
        <Segmented<Language>
          label={t("language.label")}
          value={i18n.language as Language}
          onValueChange={(lng) => void i18n.changeLanguage(lng)}
          options={languages.map((l) => ({ value: l.code, label: l.name }))}
          className="shadow-sm"
        />
        <IconButton
          label={resolved === "dark" ? t("theme.light") : t("theme.dark")}
          variant="secondary"
          onClick={() => setChoice(resolved === "dark" ? "ana-light" : "ana-dark")}
        >
          {resolved === "dark" ? <Sun /> : <Moon />}
        </IconButton>
      </footer>
    </div>
  );
}

/** The otpauth:// URI as a QR code, drawn here: the secret is never sent to another service. */
export function QrCode({ value, label }: { value: string; label: string }) {
  const { path, size } = useMemo(() => {
    const qr = qrcode(0, "M");
    qr.addData(value);
    qr.make();
    const n = qr.getModuleCount();
    let d = "";
    for (let r = 0; r < n; r++) for (let c = 0; c < n; c++) if (qr.isDark(r, c)) d += `M${c + 4},${r + 4}h1v1h-1z`;
    return { path: d, size: n + 8 };
  }, [value]);
  return (
    // Always dark on white, whatever the theme: phone cameras need the contrast.
    <svg role="img" aria-label={label} viewBox={`0 0 ${size} ${size}`} className="size-44 shrink-0 rounded-lg border border-border" shapeRendering="crispEdges">
      <rect width={size} height={size} fill="#fff" />
      <path d={path} fill="#000" />
    </svg>
  );
}

async function copy(text: string, done: string) {
  await navigator.clipboard.writeText(text);
  toast({ tone: "ok", title: done });
}

/** What to add to the authenticator app: the QR code, and the key for those who cannot scan it. */
export function TotpSecret({ secret, uri }: { secret: string; uri: string }) {
  const { t } = useTranslation();
  return (
    <div className="flex flex-col items-center gap-4 sm:flex-row sm:items-start">
      <QrCode value={uri} label={t("setup.qrLabel")} />
      <div className="flex min-w-0 flex-col gap-2">
        <p className="text-xs text-muted">{t("setup.manual")}</p>
        <code className="rounded-md bg-sunken px-2.5 py-2 text-xs leading-5 break-all text-fg">{secret}</code>
        <Button size="sm" variant="ghost" className="self-start" onClick={() => void copy(secret, t("common.copied"))}>
          <Copy />
          {t("common.copy")}
        </Button>
      </div>
    </div>
  );
}

/** The recovery codes, on the only screen that ever shows them, with the ways to keep them. */
export function RecoveryCodes({ codes, username }: { codes: string[]; username: string }) {
  const { t } = useTranslation();
  const download = () => {
    const url = URL.createObjectURL(new Blob([`anaNAS — ${t("setup.codesTitle")} (${username})\n\n${codes.join("\n")}\n`], { type: "text/plain" }));
    const a = document.createElement("a");
    a.href = url;
    a.download = "ananas-recovery-codes.txt";
    a.click();
    URL.revokeObjectURL(url);
  };
  return (
    <>
      <Banner status="warn" title={t("setup.codesTitle")}>
        {t("setup.codesBody")}
      </Banner>
      <ul className="grid grid-cols-2 gap-x-6 gap-y-1.5 rounded-lg bg-sunken p-4 font-mono text-[13px] text-fg" aria-label={t("setup.codesTitle")}>
        {codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>
      <div className="flex gap-2">
        <Button onClick={() => void copy(codes.join("\n"), t("common.copied"))}>
          <Copy />
          {t("common.copy")}
        </Button>
        <Button onClick={download}>
          <Download />
          {t("common.download")}
        </Button>
      </div>
    </>
  );
}

export function Setup() {
  const { t } = useTranslation();
  const [step, setStep] = useState(0);
  const [token, setToken] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [repeat, setRepeat] = useState("");
  const [enrollment, setEnrollment] = useState<{ totp_secret: string; totp_uri: string } | null>(null);
  const [code, setCode] = useState("");
  const [codes, setCodes] = useState<string[]>([]);
  const [saved, setSaved] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const usernameOk = /^[a-z][a-z0-9._-]{1,31}$/.test(username);
  const mismatch = repeat !== "" && repeat !== password;

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(e as ApiError);
    } finally {
      setBusy(false);
    }
  };

  const start = (e: FormEvent) => {
    e.preventDefault();
    void run(async () => {
      setEnrollment(await api("/setup/start", { body: { setup_token: token.trim(), username, password } }));
      setStep(1);
    });
  };

  const confirm = (value: string) =>
    void run(async () => {
      try {
        const res = await api<{ recovery_codes: string[] }>("/setup/confirm", { body: { setup_token: token.trim(), code: value } });
        setCodes(res.recovery_codes);
        setStep(2);
      } finally {
        setCode("");
      }
    });

  // Allowed, not advised: the account is then protected by its password alone, and there are no recovery codes.
  const skip = () =>
    void run(async () => {
      await api("/setup/confirm", { body: { setup_token: token.trim(), without_totp: true } });
      toast({ tone: "warn", title: t("setup.skipped"), description: t("setup.skippedBody") });
      queryClient.setQueryData(["setup"], false);
    });

  return (
    <AuthShell title={t("setup.title")} subtitle={t("setup.subtitle")}>
      <Stepper label={t("setup.title")} steps={[t("setup.stepAccount"), t("setup.stepAuthenticator"), t("setup.stepCodes")]} current={step} className="mb-6" />

      {step === 0 && (
        <form onSubmit={start} className="flex flex-col gap-4">
          <Field label={t("setup.token")} hint={t("setup.tokenHint")} error={error?.code === "setup_token" ? errorMessage(error) : undefined}>
            <Input mono icon={KeyRound} value={token} onChange={(e) => setToken(e.target.value)} autoComplete="off" spellCheck={false} required autoFocus />
          </Field>
          <code className="-mt-2 block overflow-x-auto rounded-md bg-sunken px-3 py-2 text-xs whitespace-nowrap text-muted">
            pct exec &lt;vmid&gt; -- cat /var/lib/ananas/setup-token
          </code>
          <Field label={t("auth.username")} hint={t("setup.usernameHint")} error={username !== "" && !usernameOk ? t("setup.usernameInvalid") : undefined}>
            <Input value={username} onChange={(e) => setUsername(e.target.value.toLowerCase())} autoComplete="username" autoCapitalize="none" spellCheck={false} required />
          </Field>
          <Field label={t("auth.password")} hint={t("setup.passwordHint")} error={password !== "" && password.length < 10 ? t("setup.passwordShort") : undefined}>
            <PasswordInput value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" required maxLength={128} />
          </Field>
          <Field label={t("setup.repeat")} error={mismatch ? t("setup.mismatch") : undefined}>
            <PasswordInput value={repeat} onChange={(e) => setRepeat(e.target.value)} autoComplete="new-password" required maxLength={128} />
          </Field>
          {error && error.code !== "setup_token" && <Banner status="crit" title={errorMessage(error)} />}
          <Button type="submit" variant="primary" size="lg" loading={busy} disabled={!token.trim() || !usernameOk || password.length < 10 || repeat !== password}>
            {t("common.next")}
          </Button>
        </form>
      )}

      {step === 1 && enrollment && (
        <div className="flex flex-col gap-4">
          <p className="text-[13px] text-muted">
            <Badge tone="accent" className="mr-1.5 align-middle">
              {t("setup.recommended")}
            </Badge>
            {t("setup.scan")}
          </p>
          <TotpSecret secret={enrollment.totp_secret} uri={enrollment.totp_uri} />
          <Field label={t("auth.code")} hint={t("auth.codeHint")} error={error ? errorMessage(error) : undefined}>
            <OtpInput value={code} onChange={setCode} onComplete={confirm} disabled={busy} autoFocus />
          </Field>
          <div className="flex justify-between gap-2">
            <Button variant="ghost" onClick={() => setStep(0)} disabled={busy}>
              {t("common.back")}
            </Button>
            <Button variant="primary" loading={busy} disabled={code.length !== 6} onClick={() => confirm(code)}>
              {t("common.confirm")}
            </Button>
          </div>
          <div className="border-t border-border pt-3">
            <Button variant="link" size="sm" className="text-muted" onClick={skip} disabled={busy}>
              {t("setup.skip")}
            </Button>
            <p className="mt-1 text-xs text-subtle">{t("setup.skipHint")}</p>
          </div>
        </div>
      )}

      {step === 2 && (
        <div className="flex flex-col gap-4">
          <RecoveryCodes codes={codes} username={username} />
          <Checkbox label={t("setup.codesSaved")} checked={saved} onCheckedChange={(v) => setSaved(v === true)} />
          <Button variant="primary" size="lg" disabled={!saved} onClick={() => queryClient.setQueryData(["setup"], false)}>
            <Check />
            {t("setup.finish")}
          </Button>
        </div>
      )}
    </AuthShell>
  );
}

type Factor = "code" | "recovery" | "phone";

/** Passkeys answer only on the interface name: an address in the bar cannot have one, so nothing is asked. */
const byAddress = () => /^[\d.]+$|:/.test(location.hostname);

/**
 * The QR code of the sign-in approval: an enrolled phone opens it, and once it approves, the password
 * is sent with the approval in place of the code. The approval lives two minutes; a new one is a click away.
 */
function PhoneApproval({ onApproved }: { onApproved: (id: string) => void }) {
  const { t } = useTranslation();
  const [id, setId] = useState<string>();
  const [error, setError] = useState<string>();
  const ask = async () => {
    setError(undefined);
    try {
      setId((await api<Approval>("/auth/approvals", { method: "POST" })).id);
    } catch (e) {
      setError(errorMessage(e));
    }
  };
  // Asked once when the panel opens; StrictMode's second mount must not ask twice.
  const asked = useRef(false);
  useEffect(() => {
    if (!asked.current) void ask();
    asked.current = true;
  }, []);
  const state = useQuery({
    queryKey: ["approval", id],
    queryFn: () => api<Approval>(`/auth/approvals/${encodeURIComponent(id!)}`),
    enabled: !!id,
    refetchInterval: (q) => (q.state.data && q.state.data.state !== "pending" ? false : 2000),
  });
  const now = state.data?.state;
  const done = useRef<string>(undefined);
  useEffect(() => {
    if (now === "approved" && id && done.current !== id) {
      done.current = id;
      onApproved(id);
    }
  }, [now, id, onApproved]);

  const url = id ? `${location.origin}/approve/${id}` : "";
  return (
    <div className="flex flex-col gap-3 rounded-lg border border-border bg-sunken/50 p-3" aria-live="polite">
      {id && now !== "expired" && now !== "denied" ? (
        <div className="flex flex-col items-center gap-3 sm:flex-row sm:items-start">
          <QrCode value={url} label={t("auth.phoneQr")} />
          <div className="flex min-w-0 flex-col gap-2 text-[13px]">
            <p className="text-fg">{now === "approved" ? t("auth.phoneApproved") : t("auth.phoneScan")}</p>
            <p className="text-xs text-muted">{t("auth.phoneHint")}</p>
            <a href={url} target="_blank" rel="noreferrer" className="font-mono text-xs break-all text-accent-text underline-offset-2 hover:underline">
              {url}
            </a>
          </div>
        </div>
      ) : (
        !error && id && <Banner status={now === "denied" ? "crit" : "warn"} title={t(now === "denied" ? "auth.phoneDenied" : "auth.phoneExpired")} />
      )}
      {error && <Banner status="crit" title={error} />}
      {(now === "expired" || now === "denied" || error) && (
        <Button size="sm" className="self-start" onClick={() => void ask()}>
          {t("auth.phoneAgain")}
        </Button>
      )}
    </div>
  );
}

/** "Sign in with a passkey", when the browser reached the interface by its name and the server offers it. */
function PasskeySignIn({ onError }: { onError: (e: ApiError | null) => void }) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const options = useQuery({
    queryKey: ["passkey-options"],
    queryFn: () => api<GetOptions>("/auth/passkey/options", { method: "POST" }),
    enabled: passkeysSupported() && !byAddress(),
    retry: false,
    staleTime: 4 * 60_000, // a challenge lives five minutes
    refetchOnWindowFocus: false,
  });
  if (!options.data) return null; // 409 passkeys_unavailable: no name, or not reached by it
  const go = async () => {
    setBusy(true);
    onError(null);
    try {
      // A challenge is good once: the next attempt takes a new one.
      const o = Date.now() - options.dataUpdatedAt < 4 * 60_000 ? options.data : (await options.refetch()).data;
      if (!o) return;
      await signIn("/auth/passkey/login", await getPasskey(o));
    } catch (e) {
      onError(e as ApiError);
      void options.refetch();
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <Button size="lg" loading={busy} onClick={() => void go()}>
        <Fingerprint />
        {t("auth.passkey")}
      </Button>
      <div className="flex items-center gap-3 text-xs text-subtle" aria-hidden>
        <span className="h-px flex-1 bg-border" />
        {t("auth.or")}
        <span className="h-px flex-1 bg-border" />
      </div>
    </>
  );
}

export function Login() {
  const { t } = useTranslation();
  // An edition may say how other accounts are typed (Pro: a domain account as WORKGROUP\name).
  const Hint = edition.SignInHint;
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [factor, setFactor] = useState<Factor>("code");
  const [approved, setApproved] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | null>(null);

  const submit = async (value = code, approval = approved) => {
    if (!username || !password) return;
    setBusy(true);
    setError(null);
    try {
      await login(username, password, approval ? "" : value.trim(), approval);
    } catch (e) {
      setError(e as ApiError);
      setCode(""); // a code is good for one attempt
      if (approval) {
        // The server spent the approval whether the password was right or not: a new QR code is needed.
        setApproved(undefined);
        setFactor("code");
      }
    } finally {
      setBusy(false);
    }
  };

  const choose = (next: Factor) => {
    setFactor(next);
    setCode("");
    setApproved(undefined);
  };

  // The phone approved: sign in at once when the password is there, otherwise when the user submits.
  const latest = useRef({ username, password, submit });
  latest.current = { username, password, submit };
  const onApproved = useCallback((id: string) => {
    setApproved(id);
    if (latest.current.username && latest.current.password) void latest.current.submit("", id);
  }, []);

  return (
    <AuthShell title={t("auth.title")} subtitle={t("auth.subtitle")}>
      <div className="flex flex-col gap-4">
        <PasskeySignIn onError={setError} />
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <Field label={t("auth.username")} hint={Hint ? <Hint /> : undefined}>
            <Input value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="username" autoCapitalize="none" spellCheck={false} required autoFocus />
          </Field>
          <Field label={t("auth.password")}>
            <PasswordInput value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" required />
          </Field>
          {factor === "recovery" && (
            <Field label={t("auth.recoveryCode")} hint={t("auth.recoveryHint")}>
              <Input mono value={code} onChange={(e) => setCode(e.target.value)} autoComplete="off" spellCheck={false} placeholder="XXXX-XXXX-XXXX" />
            </Field>
          )}
          {factor === "code" && (
            <Field label={t("auth.code")} hint={t("auth.codeHintLogin")} aside={t("auth.codeAside")}>
              <OtpInput value={code} onChange={setCode} onComplete={(v) => void submit(v)} disabled={busy} />
            </Field>
          )}
          {factor === "phone" && <PhoneApproval onApproved={onApproved} />}
          <div className="-mt-2 flex flex-wrap gap-x-4 gap-y-1">
            {factor !== "code" && (
              <Button variant="link" size="sm" onClick={() => choose("code")}>
                {t("auth.useAuthenticator")}
              </Button>
            )}
            {factor !== "phone" && (
              <Button variant="link" size="sm" onClick={() => choose("phone")}>
                <Smartphone />
                {t("auth.usePhone")}
              </Button>
            )}
            {factor !== "recovery" && (
              <Button variant="link" size="sm" onClick={() => choose("recovery")}>
                {t("auth.useRecovery")}
              </Button>
            )}
          </div>
          {error && <Banner status={error.status === 429 ? "warn" : "crit"} title={errorMessage(error)} />}
          <Button type="submit" variant="primary" size="lg" loading={busy} disabled={!username || !password || (factor === "phone" && !approved)}>
            {t("auth.signIn")}
          </Button>
        </form>
      </div>
    </AuthShell>
  );
}
