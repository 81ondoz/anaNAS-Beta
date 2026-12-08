// SPDX-License-Identifier: AGPL-3.0-only

// The Shares app: the datasets reachable from the network (SMB and NFS) and who is connected right now.
import { MonitorSmartphone, Network, Share2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { AdoptionBanner } from "@/shell/adoption";
import { useCan } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { AppSections } from "@/ui/app";

import { NfsExports } from "./nfs";
import { Sessions } from "./sessions";
import { SmbShares } from "./smb";

type Section = "smb" | "nfs" | "sessions";

export default function Shares() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("smb");
  // Who is connected, and from where, is for administrators (`shares.sessions`,).
  const canSessions = useCan("shares.sessions");
  useIntent("shares", ["new-share"], () => setSection("smb"), false);
  return (
    <AppSections<Section>
      label={t("shares.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "smb", label: t("shares.smb.title"), icon: Share2 },
        { id: "nfs", label: t("shares.nfs.title"), icon: Network },
        ...(canSessions ? [{ id: "sessions" as const, label: t("shares.sessions.title"), icon: MonitorSmartphone }] : []),
      ]}
    >
      <AdoptionBanner />
      {section === "smb" && <SmbShares />}
      {section === "nfs" && <NfsExports />}
      {section === "sessions" && canSessions && <Sessions />}
    </AppSections>
  );
}
