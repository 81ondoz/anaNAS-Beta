// SPDX-License-Identifier: AGPL-3.0-only

// The page the QR code of the sign-in opens on an enrolled phone: no session, only the phone key kept
// in this browser. It shows who asks (address, browser, time) and signs Approve or Deny with that key.
import { useQuery } from "@tanstack/react-query";
import { useParams } from "@tanstack/react-router";
import { Check, X } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { api, ApiError, type Approval } from "@/api/client";
import { clockTime, errorMessage, relativeTime } from "@/lib/format";
import { Button } from "@/ui/button";
import { Banner, Spinner } from "@/ui/feedback";
import { Select } from "@/ui/form";
import { DetailList } from "@/ui/layout";

import { AuthShell } from "./auth";
import { localDevices, signApproval } from "./credentials";

export function ApprovePage() {
  const { t } = useTranslation();
  const { id = "" } = useParams({ strict: false }) as { id?: string };
  const [answered, setAnswered] = useState<"approved" | "denied">();
  const approval = useQuery({
    queryKey: ["approval", id],
    queryFn: () => api<Approval>(`/auth/approvals/${encodeURIComponent(id)}`),
    refetchInterval: (q) => (answered || q.state.data?.state !== "pending" ? false : 5000),
  });
  const devices = useQuery({ queryKey: ["local-devices"], queryFn: localDevices });
  const [chosen, setChosen] = useState("");
  const [busy, setBusy] = useState<boolean | null>(null);
  const [error, setError] = useState<string>();

  const list = devices.data ?? [];
  const device = list.find((d) => String(d.id) === chosen) ?? list[0];
  const a = approval.data;

  const answer = async (approve: boolean) => {
    if (!device) return;
    setBusy(approve);
    setError(undefined);
    try {
      await api(`/auth/approvals/${encodeURIComponent(id)}`, { body: await signApproval(device, id, approve) });
      setAnswered(approve ? "approved" : "denied");
    } catch (e) {
      setError(e instanceof ApiError && e.code === "invalid_credentials" ? t("approve.unknownPhone") : errorMessage(e));
      void approval.refetch();
    } finally {
      setBusy(null);
    }
  };

  let body;
  if (approval.isPending || devices.isPending) body = <Spinner className="size-6 self-center" label={t("common.loading")} />;
  else if (answered) body = <Banner status={answered === "approved" ? "ok" : "warn"} title={t(`approve.${answered}`)}>{t(`approve.${answered}Body`)}</Banner>;
  else if (!a || a.state !== "pending") body = <Banner status="warn" title={t(`approve.state.${a?.state ?? "expired"}`)}>{t("approve.closedBody")}</Banner>;
  else if (!device)
    body = (
      <Banner status="info" title={t("approve.noKey")}>
        {t("approve.noKeyBody", { origin: location.origin })}
      </Banner>
    );
  else
    body = (
      <>
        <p className="text-[13px] text-muted">{t("approve.lead")}</p>
        <DetailList
          items={[
            { label: t("approve.remote"), value: a.remote, mono: true },
            { label: t("approve.browser"), value: <span title={a.user_agent}>{a.user_agent}</span> },
            { label: t("approve.asked"), value: `${clockTime(a.created_at)} (${relativeTime(a.created_at)})` },
            { label: t("approve.expires"), value: clockTime(a.expires_at) },
          ]}
        />
        {list.length > 1 && (
          <Select label={t("approve.phone")} value={String(device.id)} onValueChange={setChosen} options={list.map((d) => ({ value: String(d.id), label: `${d.name} (${d.username})` }))} />
        )}
        {error && <Banner status="crit" title={error} />}
        <div className="flex justify-end gap-2">
          <Button variant="danger-outline" loading={busy === false} disabled={busy !== null} onClick={() => void answer(false)}>
            <X />
            {t("approve.deny")}
          </Button>
          <Button variant="primary" loading={busy === true} disabled={busy !== null} onClick={() => void answer(true)}>
            <Check />
            {t("approve.approve")}
          </Button>
        </div>
      </>
    );

  return (
    <AuthShell title={t("approve.title")} subtitle={device ? t("approve.as", { name: device.name, user: device.username }) : t("auth.subtitle")}>
      <div className="flex flex-col gap-4">{body}</div>
    </AuthShell>
  );
}
