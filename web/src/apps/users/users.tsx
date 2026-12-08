// SPDX-License-Identifier: AGPL-3.0-only

// The Users & Groups app: the people who may use the shares, and the groups that give several of them the same
// access at once.
import { HardDrive, KeyRound, MoreHorizontal, Plus, Trash2, User as UserIcon, Users as UsersIcon, UsersRound } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { useGroups, useUsers, write, type Group, type User } from "@/api/client";
import { errorMessage, relativeTime } from "@/lib/format";
import { AdoptionBanner } from "@/shell/adoption";
import { reportError, useIsAdmin } from "@/shell/centres";
import { useIntent } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { FormDialog, formDefaults, type FormField, type FormSpec } from "@/ui/described-form";
import { Badge, Banner, EmptyState, StatusBadge } from "@/ui/feedback";
import { Checkbox, Switch } from "@/ui/form";
import { Card, Table, Td, Th, Tr } from "@/ui/layout";
import { Loaded } from "@/ui/loaded";
import { ConfirmDialog, Dialog, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { AppSection, AppSections } from "@/ui/app";

import { Groups } from "./groups";

const nameOk = /^[a-z][a-z0-9_-]{1,30}$/;

/** Why a user or group name cannot be used, or undefined. Names ending in -rw and -ro belong to the shares. */
export function nameProblem(name: string, taken: string[]): "nameInvalid" | "nameReserved" | "nameTaken" | undefined {
  if (name === "") return undefined;
  if (!nameOk.test(name)) return "nameInvalid";
  if (/-r[wo]$/.test(name)) return "nameReserved";
  if (taken.includes(name)) return "nameTaken";
  return undefined;
}

function GroupBoxes({ groups, value, onChange }: { groups: Group[]; value: string[]; onChange: (next: string[]) => void }) {
  const { t } = useTranslation();
  return groups.length === 0 ? (
    <p className="text-[13px] text-muted">{t("users.noGroups")}</p>
  ) : (
    <div className="grid gap-2 sm:grid-cols-2">
      {groups.map((g) => (
        <Checkbox key={g.name} label={g.name} checked={value.includes(g.name)} onCheckedChange={(on) => onChange(on === true ? [...value, g.name] : value.filter((n) => n !== g.name))} />
      ))}
    </div>
  );
}

type Mode = { kind: "new" } | { kind: "groups" | "password"; user: User };

/** The user, described once: a new one is the name and password, then the groups; the other two forms reuse the fields. */
function useUserSpec(mode: Mode, users: User[], groups: Group[]): FormSpec {
  const { t } = useTranslation();
  const password: FormField[] = [
    {
      key: "password",
      level: "basic",
      kind: "password",
      step: "account",
      label: t("auth.password"),
      help: t("users.passwordHint"),
      default: "",
      validate: (v) => (String(v).length < 10 || String(v).length > 128 ? t("setup.passwordShort") : undefined),
    },
    {
      key: "repeat",
      level: "basic",
      kind: "password",
      step: "account",
      label: t("setup.repeat"),
      help: t("users.repeatHelp"),
      default: "",
      validate: (v, all) => (v !== all.password ? t("setup.mismatch") : undefined),
    },
  ];
  const member: FormField = {
    key: "groups",
    level: "basic",
    kind: "custom",
    step: "groups",
    label: t("users.groups"),
    help: t("users.groupsHelp"),
    default: mode.kind === "new" ? [] : mode.user.groups,
    describe: (v) => ((v as string[]).length ? (v as string[]).join(", ") : t("users.noGroup")),
    render: (value, _all, set) => <GroupBoxes groups={groups} value={value as string[]} onChange={set} />,
  };
  if (mode.kind === "password") return { fields: password };
  if (mode.kind === "groups") return { fields: [member] };
  return {
    steps: [
      { id: "account", title: t("users.stepAccount"), description: t("users.newLead") },
      { id: "groups", title: t("users.stepGroups"), description: t("users.stepGroupsLead") },
    ],
    fields: [
      {
        key: "username",
        level: "basic",
        kind: "text",
        step: "account",
        mono: true,
        label: t("auth.username"),
        help: t("users.nameHint"),
        example: "anna",
        default: "",
        validate: (v) => {
          const name = String(v).toLowerCase();
          if (name === "") return t("users.nameNeeded");
          const problem = nameProblem(name, users.map((u) => u.username));
          return problem && t(`users.${problem}`);
        },
      },
      ...password,
      member,
    ],
  };
}

/** Gives an interface user without one, an administrator too, a NAS account with its own SMB password. */
function LinkDialog({ user, onClose }: { user: User; onClose: () => void }) {
  const { t } = useTranslation();
  const [error, setError] = useState<string>();
  const spec: FormSpec = {
    fields: [
      {
        key: "password",
        level: "basic",
        kind: "password",
        label: t("users.link.password"),
        help: t("users.link.passwordHelp"),
        default: "",
        validate: (v) => (String(v).length < 10 || String(v).length > 128 ? t("users.link.weak") : undefined),
      },
      { key: "repeat", level: "basic", kind: "password", label: t("users.link.repeat"), help: t("users.link.repeatHelp"), default: "", validate: (v, all) => (v !== all.password ? t("users.link.mismatch") : undefined) },
    ],
  };
  return (
    <FormDialog
      spec={spec}
      title={t("users.link.title", { name: user.username })}
      submitLabel={t("users.link.submit")}
      initial={formDefaults(spec)}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        try {
          await write(`/users/${encodeURIComponent(user.username)}/nas`, { body: { password: v.password } }, ["users", "files"]);
          toast({ tone: "ok", title: t("users.link.done"), description: user.username });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      <p className="text-[13px] text-muted">{t("users.link.lead")}</p>
    </FormDialog>
  );
}

/** One dialog for the three forms: a new user, the groups of a user, a new password. */
function UserDialog({ mode, users, groups, onClose }: { mode: Mode; users: User[]; groups: Group[]; onClose: () => void }) {
  const { t } = useTranslation();
  const user = mode.kind === "new" ? undefined : mode.user;
  const spec = useUserSpec(mode, users, groups);
  const [initial] = useState(() => formDefaults(spec));
  const [error, setError] = useState<string>();

  return (
    <FormDialog
      spec={spec}
      title={t(`users.title.${mode.kind}`)}
      description={user ? <code>{user.username}</code> : undefined}
      submitLabel={t(`users.submit.${mode.kind}`)}
      initial={initial}
      error={error}
      onCancel={onClose}
      onSubmit={async (v) => {
        setError(undefined);
        // Lower case only: the name is the host account's name too.
        const username = String(v.username ?? "").toLowerCase();
        try {
          if (mode.kind === "new") await write("/users", { body: { username, password: v.password, groups: v.groups } }, ["users", "groups", "assistant"]);
          else if (mode.kind === "groups") await write(`/users/${mode.user.username}`, { method: "PATCH", body: { groups: v.groups } }, ["users", "groups"]);
          // A password reset needs a fresh confirmation: request() asks for it and sends again.
          else await write(`/users/${mode.user.username}/password`, { body: { password: v.password } }, ["users"]);
          toast({ tone: "ok", title: t(`users.done.${mode.kind}`), description: user?.username ?? username });
          onClose();
        } catch (e) {
          setError(errorMessage(e));
          throw e;
        }
      }}
    >
      {mode.kind === "password" && <p className="text-[13px] text-muted">{t("users.passwordNote")}</p>}
      {mode.kind === "groups" && <p className="text-[13px] text-muted">{t("users.groupsNote")}</p>}
    </FormDialog>
  );
}

function UserList() {
  const { t } = useTranslation();
  const admin = useIsAdmin();
  const users = useUsers();
  const groups = useGroups();
  const [mode, setMode] = useState<Mode | null>(null);
  const [deleting, setDeleting] = useState<User | null>(null);
  useIntent("users", ["new-user"], () => setMode({ kind: "new" }));
  const [linking, setLinking] = useState<User | null>(null);

  const setDisabled = (u: User, disabled: boolean) =>
    write(`/users/${encodeURIComponent(u.username)}`, { method: "PATCH", body: { disabled } }, ["users"]).then(
      () => toast({ tone: "ok", title: t(disabled ? "users.disabledDone" : "users.enabledDone"), description: u.username }),
      reportError,
    );

  const remove = async () => {
    if (!deleting) return;
    try {
      await write(`/users/${encodeURIComponent(deleting.username)}/delete`, { body: { confirm_name: deleting.username } }, ["users", "groups", "shares"]);
      toast({ tone: "ok", title: t("users.deleted"), description: deleting.username });
    } catch (e) {
      reportError(e);
      throw e;
    }
  };

  return (
    <AppSection
      title={t("users.title.list")}
      description={t("users.lead")}
      action={
        admin ? (
          <Button variant="primary" onClick={() => setMode({ kind: "new" })}>
            <Plus />
            {t("users.new")}
          </Button>
        ) : null
      }
    >
      <Loaded query={users}>
        {(list) => (
          <Card flush>
            <Table>
              <thead>
                <tr>
                  <Th>{t("auth.username")}</Th>
                  <Th>{t("users.groups")}</Th>
                  <Th>{t("users.state")}</Th>
                  <Th>{t("users.lastLogin")}</Th>
                  {admin && (
                    <Th>
                      <span className="sr-only">{t("common.actions")}</span>
                    </Th>
                  )}
                </tr>
              </thead>
              <tbody>
                {list.map((u) => {
                  const fixed = u.role === "admin";
                  // A domain user (Pro): its password and groups are the domain's, it has no NAS account
                  // here and keeps role user; it may only be disabled or deleted.
                  const domain = u.source === "domain";
                  return (
                    <Tr key={u.username}>
                      <Td>
                        <span className="flex items-center gap-2">
                          <UserIcon className="size-4 shrink-0 text-subtle" aria-hidden />
                          <span className="font-medium">{u.username}</span>
                          {fixed && <Badge tone="accent">{t("roles.admin")}</Badge>}
                          {domain && <Badge tone="accent">{t("users.domain.badge")}</Badge>}
                          {!u.nas && !domain && <Badge>{t("users.link.noAccount")}</Badge>}
                        </span>
                        {domain && u.account && <code className="mt-0.5 block text-xs text-subtle">{u.account}</code>}
                      </Td>
                      <Td>
                        <span className="flex flex-wrap gap-1">
                          {domain && <span className="text-subtle">{t("users.domain.groups")}</span>}
                          {!domain && u.groups.length === 0 && <span className="text-subtle">—</span>}
                          {u.groups.map((g) => (
                            <Badge key={g}>{g}</Badge>
                          ))}
                        </span>
                      </Td>
                      <Td>
                        {admin && !fixed ? (
                          <Switch
                            className="w-fit items-center gap-2"
                            label={<span className="text-[13px] text-muted">{t(u.disabled ? "users.disabled" : "users.enabled")}</span>}
                            aria-label={t("users.toggle", { name: u.username })}
                            checked={!u.disabled}
                            onCheckedChange={(on) => void setDisabled(u, !on)}
                          />
                        ) : (
                          <StatusBadge status={u.disabled ? "idle" : "ok"}>{t(u.disabled ? "users.disabled" : "users.enabled")}</StatusBadge>
                        )}
                      </Td>
                      <Td className="text-muted">{u.last_login_at ? relativeTime(u.last_login_at) : t("users.never")}</Td>
                      {admin && (
                        <Td className="w-0 pr-2">
                          <Menu>
                            <MenuTrigger asChild>
                              <IconButton label={t("shares.actions", { name: u.username })} size="icon-sm">
                                <MoreHorizontal />
                              </IconButton>
                            </MenuTrigger>
                            <MenuContent>
                              {!u.nas && !domain && (
                                <MenuItem icon={HardDrive} onSelect={() => setLinking(u)}>
                                  {t("users.link.action")}
                                </MenuItem>
                              )}
                              {u.nas && !domain && (
                                <MenuItem icon={UsersRound} onSelect={() => setMode({ kind: "groups", user: u })}>
                                  {t("users.menu.groups")}
                                </MenuItem>
                              )}
                              {!fixed && (
                                <>
                                  {!domain && (
                                    <>
                                      <MenuItem icon={KeyRound} onSelect={() => setMode({ kind: "password", user: u })}>
                                        {t("users.menu.password")}
                                      </MenuItem>
                                      <MenuSeparator />
                                    </>
                                  )}
                                  <MenuItem icon={Trash2} danger onSelect={() => setDeleting(u)}>
                                    {t("shares.delete")}
                                  </MenuItem>
                                </>
                              )}
                            </MenuContent>
                          </Menu>
                        </Td>
                      )}
                    </Tr>
                  );
                })}
              </tbody>
            </Table>
          </Card>
        )}
      </Loaded>
      {users.data?.some((u) => u.role === "admin") && (
        <Banner status="info" title={t("users.adminTitle")}>
          {t("users.adminBody")}
        </Banner>
      )}
      {users.data && !users.data.some((u) => u.nas) && (
        <Card flush>
          <EmptyState
            icon={UserIcon}
            title={t("users.noneTitle")}
            action={
              admin ? (
                <Button variant="primary" onClick={() => setMode({ kind: "new" })}>
                  <Plus />
                  {t("users.new")}
                </Button>
              ) : (
                <span className="text-xs text-subtle">{t("storage.adminOnly")}</span>
              )
            }
          >
            {t("users.noneBody")}
          </EmptyState>
        </Card>
      )}

      <Dialog open={mode !== null} onOpenChange={(open) => !open && setMode(null)}>
        {mode && users.data && <UserDialog mode={mode} users={users.data} groups={groups.data ?? []} onClose={() => setMode(null)} />}
      </Dialog>

      <Dialog open={linking !== null} onOpenChange={(open) => !open && setLinking(null)}>
        {linking && <LinkDialog user={linking} onClose={() => setLinking(null)} />}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(open) => !open && setDeleting(null)}
        title={t("users.deleteTitle")}
        confirmLabel={t("users.deleteConfirm")}
        danger
        requireName={deleting?.username}
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{t("users.deleteBody", { name: deleting.username })}</p>
            <p className="text-[13px] text-muted">{t(deleting.source === "domain" ? "users.domain.deleteKept" : "users.deleteKept")}</p>
          </>
        )}
      </ConfirmDialog>
    </AppSection>
  );
}

type Section = "users" | "groups";

export default function Users() {
  const { t } = useTranslation();
  const [section, setSection] = useState<Section>("users");
  useIntent("users", ["new-user"], () => setSection("users"), false);
  return (
    <AppSections<Section>
      label={t("users.sections")}
      value={section}
      onChange={setSection}
      sections={[
        { id: "users", label: t("users.title.list"), icon: UserIcon },
        { id: "groups", label: t("users.group.title"), icon: UsersIcon },
      ]}
    >
      <AdoptionBanner />
      {section === "users" && <UserList />}
      {section === "groups" && <Groups />}
    </AppSections>
  );
}
