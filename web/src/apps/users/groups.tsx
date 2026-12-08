// SPDX-License-Identifier: AGPL-3.0-only

// NAS groups: a name for several users, to give them the same access to a share in one step.
import { Plus, Trash2, Users } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useGroups, write, type Group } from "@/api/client";
import { errorMessage } from "@/lib/format";
import { reportError, useIsAdmin } from "@/shell/centres";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormSpec } from "@/ui/described-form";
import { Badge, EmptyState } from "@/ui/feedback";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, toast } from "@/ui/overlay";
import { AppSection } from "@/ui/app";

import { nameProblem } from "./users";

/** The group, described once: its name is all there is to ask. */
function GroupDialog({ groups, onClose }: { groups: Group[]; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "name",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("users.group.name"),
        help: t("users.group.nameHelp"),
        example: "family",
        default: "",
        validate: (v) => {
          const name = String(v).toLowerCase();
          if (name === "") return t("users.nameNeeded");
          const problem = nameProblem(name, groups.map((g) => g.name));
          return problem && t(`users.${problem}`);
        },
      },
    ],
  };
  return (
    <FormDialog
      spec={spec}
      title={t("users.group.newTitle")}
      description={t("users.group.newLead")}
      submitLabel={t("users.group.createSubmit")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        const name = String(v.name).toLowerCase();
        try {
          await write("/groups", { body: { name } }, ["groups"]);
          toast({ tone: "ok", title: t("users.group.created"), description: name });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    />
  );
}

export function Groups() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const groups = useGroups();
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState<Group | null>(null);

  const remove = async () => {
    if (!deleting) return;
    try {
      await write(`/groups/${deleting.name}/delete`, { body: { confirm_name: deleting.name } }, ["groups", "users", "shares"]);
      toast({ tone: "ok", title: t("users.group.deleted"), description: deleting.name });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  const add = admin ? (
    <Button variant="primary" onClick={() => setCreating(true)}>
      <Plus />
      {t("users.group.new")}
    </Button>
  ) : null;

  return (
    <AppSection title={t("users.group.title")} description={t("users.group.lead")} action={groups.data?.length ? add : null}>
      <Loaded query={groups}>
        {(list) =>
          list.length === 0 ? (
            <Card flush>
              <EmptyState icon={Users} title={t("users.group.noneTitle")} action={add ?? <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>}>
                {t("users.group.noneBody")}
              </EmptyState>
            </Card>
          ) : (
            <Card flush>
              <Table>
                <thead>
                  <tr>
                    <Th>{t("users.group.name")}</Th>
                    <Th>{t("users.group.members")}</Th>
                    {admin && (
                      <Th>
                        <span className="sr-only">{t("common.actions")}</span>
                      </Th>
                    )}
                  </tr>
                </thead>
                <tbody>
                  {list.map((g) => (
                    <Tr key={g.name}>
                      <Td className="font-medium">{g.name}</Td>
                      <Td>
                        <span className="flex flex-wrap gap-1">
                          {g.members.length === 0 && <span className="text-subtle">{t("users.group.empty")}</span>}
                          {g.members.map((m) => (
                            <Badge key={m}>{m}</Badge>
                          ))}
                        </span>
                      </Td>
                      {admin && (
                        <Td className="w-0 pr-2">
                          <IconButton label={t("users.group.deleteOne", { name: g.name })} size="icon-sm" onClick={() => setDeleting(g)}>
                            <Trash2 />
                          </IconButton>
                        </Td>
                      )}
                    </Tr>
                  ))}
                </tbody>
              </Table>
            </Card>
          )
        }
      </Loaded>
      {groups.data && groups.data.length > 0 && <p className="text-xs text-muted">{t("users.group.membersHint")}</p>}

      <Dialog open={creating} onOpenChange={setCreating}>
        {creating && <GroupDialog groups={groups.data ?? []} onClose={() => setCreating(false)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("users.group.deleteTitle")}
        confirmLabel={t("users.group.deleteConfirm")}
        danger
        requireName={deleting?.name}
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{t("users.group.deleteBody", { name: deleting.name })}</p>
            <p className="text-[13px] text-muted">{t("users.group.deleteKept")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}
