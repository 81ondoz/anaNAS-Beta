// SPDX-License-Identifier: AGPL-3.0-only

// Invariant 11: a backend with an empty database never applies over a host that already has anaNAS
// shares, exports or accounts without the user restoring or confirming. While GET /system/adoption says `needed`,
// Shares, Users & Groups and the Storage app show this banner; a write refused with 409 `adoption_required`
// refreshes that state (api/client.ts), so the banner explains every such refusal.
import { LifeBuoy } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useAdoption, write } from "@/api/client";
import { Button } from "@/ui/button";
import { Banner } from "@/ui/feedback";
import { ConfirmDialog, toast } from "@/ui/overlay";

import { reportError, useCan } from "./centres";
import { setAppIntent, openApp } from "./registry";

function Names({ label, names }: { label: string; names: string[] }) {
  if (names.length === 0) return null;
  return (
    <li>
      <span className="font-medium">{label}</span> <span className="font-mono text-xs">{names.join(", ")}</span>
    </li>
  );
}

/**
 * What the host has of anaNAS, and the two ways forward: restore the configuration backup, or adopt the host.
 * Placed first in the content of an app with sections; nothing is drawn while no adoption is needed.
 */
export function AdoptionBanner() {
  const { t } = useTranslation();
  const adoption = useAdoption(useCan("system.audit"));
  const admin = useCan("system.write");
  const [adopting, setAdopting] = useState(false);
  const a = adoption.data;
  if (!a?.needed) return null;
  const host = a.host;

  const restore = () => {
    setAppIntent("system", "restore");
    openApp("system");
  };

  const adopt = async () => {
    try {
      // `system.write` and a fresh confirmation: request() asks for the password or code and sends again.
      await write("/system/adoption", { body: { confirm: "adopt" } }, ["adoption", "assistant", "shares", "nfs", "users", "groups"]);
      toast({ tone: "ok", title: t("adoption.done") });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  return (
    <div className="px-4 pt-4 @2xl:px-5 @2xl:pt-5">
      <Banner
        status="warn"
        title={t("adoption.title")}
        action={
          admin ? (
            <>
              <Button size="sm" onClick={restore}>
                <LifeBuoy />
                {t("adoption.restore")}
              </Button>
              <Button size="sm" variant="primary" onClick={() => setAdopting(true)}>
                {t("adoption.adopt")}
              </Button>
            </>
          ) : undefined
        }
      >
        <p>{t("adoption.body")}</p>
        <ul aria-label={t("adoption.found")} className="mt-1.5 flex flex-col gap-0.5">
          <Names label={t("adoption.shares")} names={host.shares} />
          <Names label={t("adoption.exports")} names={host.exports} />
          <Names label={t("adoption.users")} names={host.users} />
          <Names label={t("adoption.groups")} names={host.groups} />
        </ul>
        <p className="mt-1.5">{admin ? t("adoption.choose") : t("adoption.askAdmin")}</p>
      </Banner>
      <ConfirmDialog open={adopting} onOpenChange={setAdopting} title={t("adoption.confirmTitle")} confirmLabel={t("adoption.adopt")} danger onConfirm={adopt}>
        <p>{t("adoption.confirmBody")}</p>
        <ul className="list-disc pl-5 text-[13px]">
          <li>{t("adoption.confirmShares")}</li>
          <li>{t("adoption.confirmAccounts")}</li>
          <li>{t("adoption.confirmIds", { uid: host.high_uid, gid: host.high_gid })}</li>
        </ul>
        <p className="text-[13px] text-muted">{t("adoption.confirmRestore")}</p>
      </ConfirmDialog>
    </div>
  );
}
