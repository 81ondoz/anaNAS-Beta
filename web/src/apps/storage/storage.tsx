// SPDX-License-Identifier: AGPL-3.0-only

// The Storage app: pools, the disks under them and the datasets inside them.
import { Database, FolderTree, HardDrive } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { AdoptionBanner } from "@/shell/adoption";
import { useIntent } from "@/shell/registry";
import { AppSections } from "@/ui/app";

import { Datasets } from "./datasets";
import { Disks } from "./disks";
import { Pools } from "./pools";

type Section = "pools" | "disks" | "datasets";

export default function Storage() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("pools");
  // The setup assistant opens a dialog of a section: the section takes the intent once it is shown.
  useIntent("storage", ["create-pool", "new-dataset"], (i) => setSection(i === "create-pool" ? "pools" : "datasets"), false);
  useIntent("storage", ["disks"], () => setSection("disks"));
  return (
    <AppSections<Section>
      label={t("storage.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "pools", label: t("storage.pool.title"), icon: Database },
        { id: "disks", label: t("storage.disk.title"), icon: HardDrive },
        { id: "datasets", label: t("storage.dataset.title"), icon: FolderTree },
      ]}
    >
      <AdoptionBanner />
      {section === "pools" && <Pools />}
      {section === "disks" && <Disks />}
      {section === "datasets" && <Datasets />}
    </AppSections>
  );
}
