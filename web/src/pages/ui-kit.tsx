// SPDX-License-Identifier: AGPL-3.0-only

/*
 * The browsable style guide. It shows every component of web/src/ui in both themes and both languages, and it
 * is the reference the apps are built from. Section titles and notes are for developers and stay in English;
 * everything that looks like product text goes through i18n, as it will in the apps.
 */
import {
  Bell,
  Camera,
  Copy,
  Cpu,
  Database,
  Download,
  FolderPlus,
  HardDrive,
  ListChecks,
  LogOut,
  MemoryStick,
  MoreHorizontal,
  Pencil,
  Plus,
  RefreshCw,
  Search,
  Settings,
  Share2,
  Trash2,
  User,
} from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { languages, type Language } from "@/i18n";
import { Button, IconButton } from "@/ui/button";
import { Checklist } from "@/ui/checklist";
import { cn } from "@/ui/cn";
import { Badge, Banner, EmptyState, Kbd, Progress, Skeleton, Spinner, StatusBadge, StatusDot, type Status } from "@/ui/feedback";
import { AdvancedForm, FormDialog, formDefaults, FormModeSwitch, GuidedForm, useFormMode, type FormSpec } from "@/ui/described-form";
import { Checkbox, Field, Input, OtpInput, PasswordInput, RadioCards, Segmented, Select, Switch, Textarea } from "@/ui/form";
import { HeadingScope } from "@/ui/heading";
import { Card, DetailList, Separator, Stat, Stepper, Table, Tabs, TabsContent, TabsList, TabsTrigger, Td, Th, Tr } from "@/ui/layout";
import {
  ConfirmDialog,
  Dialog,
  DialogClose,
  DialogContent,
  DialogTrigger,
  Menu,
  MenuContent,
  MenuItem,
  MenuLabel,
  MenuSeparator,
  MenuTrigger,
  Popover,
  PopoverContent,
  PopoverTrigger,
  toast,
  Tooltip,
} from "@/ui/overlay";
import { themeAttributes, themes, useTheme, type ThemeChoice, type ThemeId } from "@/ui/theme";
import { Timeline, TimelineDay, TimelineItem } from "@/ui/timeline";
import { DiskBay, VdevGroup } from "@/ui/vdev";
import { CapacityRing, Meter, Sparkline, TrendChart } from "@/ui/viz";
import { AppHeader, AppIcon, appIcons, AppSection, AppSections, Logo, Wordmark, type AppId } from "@/ui/app";

const sections = [
  ["workspace", "Workspace"],
  ["themes", "Themes"],
  ["colour", "Colour"],
  ["type", "Typography"],
  ["buttons", "Buttons"],
  ["forms", "Form controls"],
  ["described", "Described forms"],
  ["status", "Status and feedback"],
  ["overlays", "Dialogs, menus, toasts"],
  ["data", "Cards, tables, tabs"],
  ["viz", "Visualisations"],
  ["patterns", "Patterns"],
] as const;

const apps = Object.keys(appIcons) as AppId[];

// Deterministic sample series, so the page looks the same at every load.
const wave = (n: number, base: number, amp: number, period: number, phase = 0) =>
  Array.from({ length: n }, (_, i) => Math.max(0, base + amp * Math.sin((i + phase) / period) + (amp / 3) * Math.sin((i * 7 + phase) / 3)));

const cpuSeries = wave(40, 22, 14, 5);
const memSeries = wave(40, 61, 3, 9, 4);
const netRows = wave(48, 38, 30, 6).map((rx, i) => ({
  t: `${String(14 + Math.floor(i / 12)).padStart(2, "0")}:${String((i % 12) * 5).padStart(2, "0")}`,
  rx,
  tx: Math.max(0, 12 + 9 * Math.sin((i + 9) / 4)),
}));

function Section({ id, title, note, children }: { id: string; title: string; note?: string; children: ReactNode }) {
  return (
    <section id={id} className="scroll-mt-20">
      <h2 className="text-lg font-semibold tracking-tight text-fg">{title}</h2>
      {note && <p className="mt-1 max-w-2xl text-[13px] text-muted">{note}</p>}
      <div className="mt-5 flex flex-col gap-6">{children}</div>
    </section>
  );
}

function Demo({ title, children, className }: { title: string; children: ReactNode; className?: string }) {
  return (
    <div>
      <h3 className="mb-2.5 text-xs font-medium tracking-wide text-subtle uppercase">{title}</h3>
      <div className={cn("flex flex-wrap items-center gap-3", className)}>
        <HeadingScope level={4}>{children}</HeadingScope>
      </div>
    </div>
  );
}

function Swatch({ name, className, border }: { name: string; className: string; border?: boolean }) {
  return (
    <div className="flex w-[104px] flex-col gap-1.5">
      <div className={cn("h-12 rounded-md", className, border && "border border-border")} />
      <code className="text-[11px] text-muted">{name}</code>
    </div>
  );
}

/** A sample form described once and drawn by both renderers. */
function useSampleSpec(): FormSpec {
  const { t } = useTranslation();
  return {
    steps: [
      { id: "name", title: t("sample.form.stepName"), description: t("sample.form.stepNameLead") },
      { id: "options", title: t("sample.form.stepOptions") },
    ],
    fields: [
      {
        key: "name",
        level: "basic",
        kind: "text",
        mono: true,
        label: t("sample.form.name"),
        help: t("sample.form.nameHelp"),
        example: "Photos",
        default: "",
        validate: (v) => (/^[A-Za-z][A-Za-z0-9_-]{0,27}$/.test(String(v)) ? undefined : t("sample.form.nameInvalid")),
      },
      { key: "recycle", level: "basic", kind: "switch", step: "options", label: t("sample.form.recycle"), help: t("sample.form.recycleHelp"), default: true },
      // A custom field: a control the shared ones cannot be, here a list of people; its value is a list of strings.
      {
        key: "people",
        level: "basic",
        kind: "custom",
        step: "options",
        label: t("sample.form.people"),
        help: t("sample.form.peopleHelp"),
        default: ["anna"],
        describe: (v) => (v as string[]).join(", ") || t("form.empty"),
        render: (value, _all, set) => (
          <div className="flex flex-col gap-2">
            {["anna", "marco", "family"].map((n) => (
              <Checkbox
                key={n}
                label={n}
                checked={(value as string[]).includes(n)}
                onCheckedChange={(on) => set(on === true ? [...(value as string[]), n] : (value as string[]).filter((x) => x !== n))}
              />
            ))}
          </div>
        ),
      },
      { key: "comment", level: "advanced", kind: "text", label: t("sample.form.comment"), help: t("sample.form.commentHelp"), default: "" },
      { key: "tm", level: "advanced", kind: "switch", label: t("sample.form.tm"), help: t("sample.form.tmHelp"), default: false },
      {
        key: "tmMax",
        level: "advanced",
        kind: "select",
        label: t("sample.form.tmMax"),
        help: t("sample.form.tmMaxHelp"),
        default: "0",
        options: [
          { value: "0", label: t("sample.form.noLimit") },
          { value: "500", label: "500 GB" },
          { value: "1000", label: "1 TB" },
        ],
        when: (v) => v.tm === true,
      },
    ],
  };
}

function ChecklistDemo() {
  const [open, setOpen] = useState<string | null>("share");
  return (
    <Demo title="Setup steps" className="block">
      <Checklist
        className="max-w-sm"
        open={open}
        onOpenChange={setOpen}
        items={[
          { id: "pool", icon: HardDrive, title: "Storage for the NAS", status: "ok", statusLabel: "Done", children: <p>Pool tank is ready for the NAS.</p> },
          {
            id: "share",
            icon: Share2,
            title: "First shared folder",
            status: "info",
            statusLabel: "Next",
            children: (
              <Button size="sm" variant="primary">
                Create a shared folder
              </Button>
            ),
          },
          { id: "user", icon: User, title: "First NAS user", status: "idle", statusLabel: "To do", children: <p>Each person gets a user of their own.</p> },
        ]}
      />
    </Demo>
  );
}

function DescribedFormDemo() {
  const { t } = useTranslation();
  const spec = useSampleSpec();
  const [mode] = useFormMode();
  const [values, setValues] = useState(() => formDefaults(spec));
  const [step, setStep] = useState(0);
  const [dialog, setDialog] = useState(false);
  return (
    <>
      <Demo title="Mode switch (stored per user)">
        <FormModeSwitch />
      </Demo>
      <Demo title={mode === "guided" ? "Guided renderer, step by step" : "Advanced renderer, every field"} className="block">
        <div className="max-w-md">
          {mode === "guided" ? (
            <>
              <GuidedForm spec={spec} values={values} onChange={setValues} step={step} />
              <div className="mt-4 flex gap-2">
                <Button size="sm" disabled={step === 0} onClick={() => setStep(0)}>
                  {t("common.back")}
                </Button>
                <Button size="sm" disabled={step === 1} onClick={() => setStep(1)}>
                  {t("common.next")}
                </Button>
              </div>
            </>
          ) : (
            <AdvancedForm spec={spec} values={values} onChange={setValues} showErrors />
          )}
        </div>
      </Demo>
      <Demo title="The same description as a dialog">
        <Dialog open={dialog} onOpenChange={setDialog}>
          <DialogTrigger asChild>
            <Button variant="primary">{t("sample.createShare")}</Button>
          </DialogTrigger>
          {dialog && (
            <FormDialog
              spec={spec}
              title={t("sample.form.title")}
              submitLabel={t("sample.createShare")}
              initial={formDefaults(spec)}
              onCancel={() => setDialog(false)}
              onSubmit={async () => {
                toast({ tone: "ok", title: t("sample.form.done") });
                setDialog(false);
              }}
            />
          )}
        </Dialog>
      </Demo>
    </>
  );
}

/** The shell as the workspace draws it: top bar, navigation in groups, tabs, an app, the status bar. */
function WorkspacePreview() {
  const { t } = useTranslation();
  const nav: [string, AppId[]][] = [
    ["", ["overview"]],
    ["data", ["storage", "snapshots", "files"]],
    ["sharing", ["shares", "users"]],
    ["safety", ["backup", "cloudsync", "guard"]],
    ["system", ["notifications", "logs", "system"]],
  ];
  return (
    <div className="flex min-h-[620px] flex-col overflow-hidden rounded-lg border border-border bg-bg shadow-sm">
      <div className="flex h-14 shrink-0 items-center gap-3 border-b border-border bg-surface px-4">
        <Logo size={28} />
        <Wordmark className="hidden sm:block" />
        <button
          type="button"
          className="mx-auto flex h-10 w-full max-w-sm min-w-0 items-center gap-2.5 rounded-md border border-border bg-bg px-3 text-[13px] text-muted transition-colors duration-150 hover:border-border-strong"
        >
          <Search className="size-4 shrink-0" aria-hidden />
          <span className="min-w-0 flex-1 truncate text-left">{t("sample.searchPlaceholder")}</span>
          <span className="hidden gap-1 sm:flex">
            <Kbd>Ctrl</Kbd>
            <Kbd>K</Kbd>
          </span>
        </button>
        <IconButton label={t("jobs.titleCount", { count: 2 })} className="relative">
          <ListChecks />
          <span aria-hidden className="tabular absolute -top-0.5 -right-0.5 flex size-4 items-center justify-center rounded-full bg-info text-[10px] font-semibold text-white">
            2
          </span>
        </IconButton>
        <IconButton label={t("common.notifications")}>
          <Bell />
        </IconButton>
        <button type="button" className="flex size-9 items-center justify-center rounded-full bg-selected text-xs font-semibold text-fg ring-1 ring-border">
          <span aria-hidden>MA</span>
          <span className="sr-only">{t("sample.userMenu")}</span>
        </button>
      </div>
      <div className="flex min-h-0 flex-1">
        <div className="hidden w-56 shrink-0 flex-col gap-4 border-r border-border bg-surface p-3 md:flex">
          {nav.map(([group, list]) => (
            <div key={group} className="flex flex-col gap-0.5">
              {group && <span className="px-3 pb-1 text-[11px] font-medium tracking-[0.08em] text-muted uppercase">{t(`shell.groups.${group}`)}</span>}
              {list.map((app) => {
                const Icon = appIcons[app];
                const on = app === "storage";
                return (
                  <button
                    key={app}
                    type="button"
                    className={cn("flex h-10 items-center gap-3 rounded-md px-3 text-left text-sm", on ? "bg-selected font-semibold text-fg" : "text-muted hover:bg-hover hover:text-fg")}
                  >
                    <Icon className={cn("size-[18px]", on && "text-accent-text")} strokeWidth={1.8} aria-hidden />
                    {t(`apps.${app}`)}
                  </button>
                );
              })}
            </div>
          ))}
        </div>
        <div className="flex min-w-0 flex-1 flex-col">
          <div className="flex shrink-0 items-end gap-1 border-b border-border bg-surface px-4 pt-2">
            {(["overview", "storage"] as AppId[]).map((app) => (
              <span
                key={app}
                className={cn(
                  "-mb-px flex h-10 items-center gap-2 rounded-t-md border border-b-0 px-3 text-[13px]",
                  app === "storage" ? "border-border bg-bg font-semibold text-fg" : "border-transparent text-muted",
                )}
              >
                {t(`apps.${app}`)}
              </span>
            ))}
          </div>
          <div className="@container flex min-h-0 flex-1 flex-col">
            <AppHeader app="storage" title={t("apps.storage")} action={<Button variant="primary">{t("sample.createPool")}</Button>} />
            <div className="grid gap-3 px-4 pb-4 sm:grid-cols-2 @2xl:px-6 xl:grid-cols-3">
              <Card title="tank" level={2} aside={<StatusBadge status="ok" />} className="sm:row-span-2">
                <div className="flex flex-col items-center gap-3 py-1">
                  <CapacityRing fraction={0.35} label="tank: 35%" size={128} />
                  <p className="tabular text-[13px] text-muted">
                    <span className="font-medium text-fg">337 GB</span> {t("sample.of")} 952 GB
                  </p>
                </div>
              </Card>
              <Card title="CPU" level={2} aside={<Cpu className="size-4 text-subtle" aria-hidden />}>
                <div className="flex items-end justify-between gap-3">
                  <Stat label="20 threads" value="24" unit="%" />
                  <Sparkline values={cpuSeries} max={100} width={72} label="CPU" />
                </div>
              </Card>
              <Card title="Memory" level={2} aside={<MemoryStick className="size-4 text-subtle" aria-hidden />}>
                <div className="flex items-end justify-between gap-3">
                  <Stat label="31 GiB" value="62" unit="%" />
                  <Sparkline values={memSeries} max={100} width={72} color="var(--chart-2)" label="Memory" />
                </div>
              </Card>
              <Card title="Jobs" level={2} className="sm:col-span-2" aside={<StatusBadge status="info" live />}>
                <div className="flex flex-col gap-1.5">
                  <div className="flex items-baseline justify-between gap-3 text-[13px]">
                    <span className="truncate text-fg">Scrub tank</span>
                    <span className="tabular text-muted">42%</span>
                  </div>
                  <Progress value={42} label="Scrub tank" />
                </div>
              </Card>
            </div>
          </div>
        </div>
      </div>
      <div className="tabular flex h-11 shrink-0 items-center gap-4 border-t border-border bg-surface px-4 text-[13px]">
        <span className="flex items-center gap-2 font-semibold text-fg">
          <StatusDot status="ok" className="animate-pulse-soft" />
          {t("statusbar.normal")}
        </span>
        <span className="flex items-center gap-2">
          <span className="text-muted">{t("statusbar.cpu")}</span>
          <Sparkline values={cpuSeries} max={100} width={72} height={20} label={t("statusbar.cpuTrend")} />
          <b className="font-semibold text-fg">24 %</b>
        </span>
        <span className="flex items-center gap-2">
          <span className="text-muted">{t("statusbar.memory")}</span>
          <b className="font-semibold text-fg">62 %</b>
        </span>
        <span className="ml-auto hidden text-muted sm:block">{t("statusbar.idle")}</span>
      </div>
    </div>
  );
}

/** A theme in small: page, panel, text, accent, the status colours and a series. Drawn in the theme itself. */
function ThemeCard({ theme }: { theme: ThemeId }) {
  const { t } = useTranslation();
  const { choice, setChoice } = useTheme();
  return (
    <div {...themeAttributes(theme)} className="flex flex-col gap-3 rounded-lg border border-border bg-bg p-3 text-fg">
      <div className="flex flex-col gap-2 rounded-md border border-border bg-surface p-3 shadow-sm">
        <div className="flex items-center justify-between gap-2">
          <span className="text-sm font-semibold">{t(`theme.names.${theme}`)}</span>
          <StatusBadge status="ok" />
        </div>
        <p className="text-[13px] text-muted">{t("sample.themeText")}</p>
        <Sparkline values={cpuSeries} max={100} width={200} height={28} label="CPU" />
        <div className="flex flex-wrap gap-1.5">
          {(["ok", "warn", "crit", "info", "idle"] as Status[]).map((s) => (
            <StatusDot key={s} status={s} />
          ))}
        </div>
      </div>
      <Button variant={choice === theme ? "primary" : "secondary"} size="sm" onClick={() => setChoice(theme)}>
        {choice === theme ? t("common.selected") : t("sample.useTheme")}
      </Button>
    </div>
  );
}

export function UiKitPage() {
  const { t, i18n } = useTranslation();
  const { choice, setChoice } = useTheme();
  const [otp, setOtp] = useState("428");
  const [layout, setLayout] = useState<"mirror" | "raidz1" | "stripe">("mirror");
  const [range, setRange] = useState<"1h" | "24h" | "7d">("1h");
  const [compression, setCompression] = useState("lz4");
  const [destroyOpen, setDestroyOpen] = useState(false);
  const [blockedOpen, setBlockedOpen] = useState(false);
  const [step, setStep] = useState(1);
  const [bay, setBay] = useState("sda");
  const [appSection, setAppSection] = useState<"pools" | "disks" | "datasets">("pools");
  const steps = [t("sample.wizardSteps.disks"), t("sample.wizardSteps.layout"), t("sample.wizardSteps.options"), t("sample.wizardSteps.review")];
  const statuses: Status[] = ["ok", "warn", "crit", "info", "idle"];

  return (
    <div className="min-h-dvh bg-bg">
      <header className="sticky top-0 z-40 border-b border-border bg-surface">
        <div className="mx-auto flex h-14 max-w-[1400px] items-center gap-3 px-4 sm:px-6">
          <Logo />
          <div className="flex min-w-0 flex-1 items-baseline gap-2">
            <Wordmark className="text-[15px]" />
            <span className="truncate text-[13px] text-muted">UI kit</span>
          </div>
          <Segmented<Language>
            label={t("language.label")}
            value={i18n.language as Language}
            onValueChange={(lng) => void i18n.changeLanguage(lng)}
            options={languages.map((l) => ({ value: l.code, label: l.code.toUpperCase() }))}
          />
          <Select<ThemeChoice>
            label={t("theme.label")}
            value={choice}
            onValueChange={setChoice}
            options={[{ value: "system", label: t("theme.system") }, ...themes.map(({ id }) => ({ value: id, label: t(`theme.names.${id}`) }))]}
            className="w-48"
          />
        </div>
      </header>

      <div className="mx-auto flex max-w-[1400px] gap-10 px-4 py-8 sm:px-6">
        <nav aria-label="Sections" className="sticky top-22 hidden h-fit w-44 shrink-0 flex-col gap-0.5 lg:flex">
          {sections.map(([id, title]) => (
            <a key={id} href={`#${id}`} className="rounded-md px-2.5 py-1.5 text-[13px] text-muted transition-colors duration-150 hover:bg-hover hover:text-fg">
              {title}
            </a>
          ))}
        </nav>

        <main className="flex min-w-0 flex-1 flex-col gap-14">
          <Section
            id="workspace"
            title="Workspace"
            note="The shell: a top bar with search, jobs, notifications, theme and account; the navigation in groups; the tabs of the open apps; one app in view under its header; the status bar with the live figures."
          >
            <WorkspacePreview />
            <Demo title="App icons" className="gap-2">
              {apps.map((app) => (
                <AppIcon key={app} app={app} />
              ))}
            </Demo>
            <Demo title="Sizes">
              <AppIcon app="storage" size={48} />
              <AppIcon app="storage" size={36} />
              <AppIcon app="storage" size={24} />
              <Logo size={40} />
              <Logo size={28} />
              <Logo size={16} />
              <Logo size={28} className="text-fg" />
              <Wordmark />
            </Demo>
          </Section>

          <Section id="themes" title="Themes" note="Seven token sets on a light or a dark base. Status colours and chart series are fixed per base; e2e/themes.spec.ts checks the contrast of each.">
            <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
              {themes.map(({ id }) => (
                <ThemeCard key={id} theme={id} />
              ))}
            </div>
          </Section>

          <Section
            id="colour"
            title="Colour"
            note="Calm neutral surfaces, one indigo accent, and five status colours that mean the same thing everywhere. All values live in web/src/ui/tokens.css."
          >
            <Demo title="Surfaces and lines" className="items-start">
              <Swatch name="bg" className="bg-bg" border />
              <Swatch name="surface" className="bg-surface" border />
              <Swatch name="sunken" className="bg-sunken" border />
              <Swatch name="raised" className="bg-raised shadow-md" border />
              <Swatch name="border" className="bg-border" />
              <Swatch name="border-strong" className="bg-border-strong" />
            </Demo>
            <Demo title="Text and accent" className="items-start">
              <Swatch name="fg" className="bg-fg" />
              <Swatch name="muted" className="bg-muted" />
              <Swatch name="subtle" className="bg-subtle" />
              <Swatch name="accent" className="bg-accent" />
              <Swatch name="accent-soft" className="bg-accent-soft" border />
            </Demo>
            <Demo title="Status" className="items-start">
              {statuses.map((s) => (
                <div key={s} className="flex w-[104px] flex-col gap-1.5">
                  <div className="flex h-12 overflow-hidden rounded-md border border-border">
                    <div className="flex-1" style={{ background: `var(--${s})` }} />
                    <div className="flex-1" style={{ background: `var(--${s}-soft)` }} />
                  </div>
                  <code className="text-[11px] text-muted">{s}</code>
                </div>
              ))}
            </Demo>
            <Demo title="Elevation and radius">
              {(["shadow-xs", "shadow-sm", "shadow-md", "shadow-lg"] as const).map((s) => (
                <div key={s} className={cn("flex h-16 w-28 items-center justify-center rounded-lg border border-border bg-raised text-[11px] text-muted", s)}>
                  <code>{s}</code>
                </div>
              ))}
            </Demo>
          </Section>

          <Section id="type" title="Typography" note="Inter for the interface, JetBrains Mono for paths, commands and logs. Figures in tables and gauges are tabular. Both fonts are bundled: nothing is fetched from the Internet.">
            <Card>
              <div className="flex flex-col gap-3">
                <p className="text-2xl font-semibold tracking-tight text-fg">Storage at a glance — 28 px semibold</p>
                <p className="text-lg font-semibold tracking-tight text-fg">Section heading — 18 px semibold</p>
                <p className="text-[15px] font-semibold text-fg">Card or dialog title — 15 px semibold</p>
                <p className="text-sm text-fg">Body text, 14 px. The pool is healthy and the last scrub found no errors.</p>
                <p className="text-[13px] text-muted">Secondary text, 13 px muted. Last scrub six days ago.</p>
                <p className="text-xs text-subtle">Caption, 12 px subtle. Updated a moment ago.</p>
                <Separator />
                <p className="font-mono text-[13px] text-fg">/tank/media/photos/2026 · zfs snapshot tank/media@daily-2026-11-14</p>
                <p className="tabular text-sm text-fg">1,234,567.89 · 0123456789 · 952.4 GB · 37 °C</p>
              </div>
            </Card>
          </Section>

          <Section id="buttons" title="Buttons" note="One primary action per view. Destructive actions are red only where they are confirmed, outlined before that.">
            <Demo title="Variants">
              <Button variant="primary">{t("common.save")}</Button>
              <Button>{t("common.cancel")}</Button>
              <Button variant="ghost">{t("sample.learnMore")}</Button>
              <Button variant="danger-outline">
                <Trash2 />
                {t("sample.destroyConfirm")}
              </Button>
              <Button variant="danger">{t("sample.destroyConfirm")}</Button>
              <Button variant="link">{t("common.viewAll")}</Button>
            </Demo>
            <Demo title="Sizes, icons, states">
              <Button variant="primary" size="sm">
                <Plus />
                {t("sample.createShare")}
              </Button>
              <Button variant="primary">
                <Plus />
                {t("sample.createShare")}
              </Button>
              <Button variant="primary" size="lg">
                {t("common.next")}
              </Button>
              <Button variant="primary" loading>
                {t("common.save")}
              </Button>
              <Button disabled>{t("common.save")}</Button>
              <Tooltip content={t("common.retry")}>
                <IconButton label={t("common.retry")} variant="secondary">
                  <RefreshCw />
                </IconButton>
              </Tooltip>
              <Tooltip content={t("sample.preferences")}>
                <IconButton label={t("sample.preferences")}>
                  <Settings />
                </IconButton>
              </Tooltip>
            </Demo>
          </Section>

          <Section id="forms" title="Form controls" note="Every control has a visible label; hints explain, errors say how to fix.">
            <div className="grid gap-6 md:grid-cols-2">
              <Card>
                <div className="flex flex-col gap-4">
                  <Field label="Share name" hint="Lower-case letters, digits and dashes.">
                    <Input placeholder="media" defaultValue="family-photos" />
                  </Field>
                  <Field label="Path" aside={t("common.optional")}>
                    <Input mono icon={FolderPlus} defaultValue="/tank/media/photos" />
                  </Field>
                  <Field label="Quota">
                    <Input inputMode="numeric" defaultValue="250" suffix={<span className="pr-2">GB</span>} />
                  </Field>
                  <Field label="Password" error="Use at least 10 characters.">
                    <PasswordInput defaultValue="short" autoComplete="new-password" />
                  </Field>
                  <Field label="Compression">
                    <Select
                      value={compression}
                      onValueChange={setCompression}
                      options={[
                        { value: "lz4", label: "lz4 (fast, recommended)" },
                        { value: "zstd", label: "zstd (smaller, slower)" },
                        { value: "off", label: "Off" },
                      ]}
                    />
                  </Field>
                  <Field label="Comment" aside={t("common.optional")}>
                    <Textarea placeholder="What this share is for" />
                  </Field>
                </div>
              </Card>
              <div className="flex flex-col gap-6">
                <Card>
                  <div className="flex flex-col gap-4">
                    <Field label="Verification code" hint="The six digits shown by your authenticator app.">
                      <OtpInput value={otp} onChange={setOtp} />
                    </Field>
                    <Separator />
                    <Switch label="Network recycle bin" description="Deleted files are kept for 30 days." defaultChecked />
                    <Switch label="Time Machine" description="Let Macs back up to this share." />
                    <Separator />
                    <Checkbox label="Hide from network browsing" />
                    <Checkbox label="Allow guest access" description="Anyone on the network can read this share." defaultChecked />
                  </div>
                </Card>
                <Card>
                  <div className="flex flex-col gap-4">
                    <RadioCards
                      label="Pool layout"
                      value={layout}
                      onValueChange={setLayout}
                      options={[
                        { value: "mirror", label: t("sample.layoutMirror"), description: t("sample.layoutMirrorBody") },
                        { value: "raidz1", label: t("sample.layoutRaidz1"), description: t("sample.layoutRaidz1Body") },
                        { value: "stripe", label: t("sample.layoutStripe"), description: t("sample.layoutStripeBody") },
                      ]}
                    />
                    <Segmented
                      label="Range"
                      value={range}
                      onValueChange={setRange}
                      options={[
                        { value: "1h", label: "1 h" },
                        { value: "24h", label: "24 h" },
                        { value: "7d", label: "7 d" },
                      ]}
                    />
                  </div>
                </Card>
              </div>
            </div>
          </Section>

          <Section
            id="described"
            title="Described forms"
            note="One description per form: each field has a level, a default, a help text and an example. Guided mode asks only the basic fields step by step and suggests values; advanced mode shows every field with its default, a changed marker and reset. Values survive a change of mode."
          >
            <DescribedFormDemo />
          </Section>

          <Section id="checklist" title="Checklist" note="Steps that can be done in any order, one open at a time: the setup assistant. The next step is blue, done steps green.">
            <ChecklistDemo />
          </Section>

          <Section id="status" title="Status and feedback" note="A pool, a disk, a service or a job always shows the same badge. Problems come with the way out.">
            <Demo title="Status badges">
              {statuses.map((s) => (
                <StatusBadge key={s} status={s} />
              ))}
              <StatusBadge status="info" live>
                Resilvering 61%
              </StatusBadge>
              <StatusBadge status="warn">Degraded</StatusBadge>
            </Demo>
            <Demo title="Dots, labels, keys">
              <span className="inline-flex items-center gap-2 text-[13px] text-fg">
                <StatusDot status="ok" /> smbd
              </span>
              <span className="inline-flex items-center gap-2 text-[13px] text-fg">
                <StatusDot status="crit" /> nfs-server
              </span>
              <Badge>SMB</Badge>
              <Badge>NFS</Badge>
              <Badge tone="accent">admin</Badge>
              <span className="inline-flex gap-1">
                <Kbd>Ctrl</Kbd>
                <Kbd>K</Kbd>
              </span>
              <Spinner />
            </Demo>
            <Demo title="Progress" className="flex-col items-stretch">
              <Progress value={42} label="Scrub" />
              <Progress value={100} status="ok" label="Done" />
              <Progress value={73} status="crit" label="Failed" />
              <Progress label="Waiting" />
            </Demo>
            <Demo title="Banners" className="flex-col items-stretch">
              <Banner status="warn" title={t("sample.poolNoRedundancy")} action={<Button size="sm">{t("sample.addMirror")}</Button>}>
                {t("sample.poolNoRedundancyBody")}
              </Banner>
              <Banner status="crit" title={t("sample.agentDown")} action={<Button size="sm">{t("common.retry")}</Button>}>
                {t("sample.agentDownBody")}
              </Banner>
              <Banner status="info" title={t("sample.scrubRunning")}>
                {t("sample.scrubRunningBody")}
              </Banner>
              <Banner status="ok" title={t("sample.updateDone")}>
                {t("sample.updateDoneBody")}
              </Banner>
            </Demo>
            <Demo title="Loading">
              <div className="flex w-72 flex-col gap-2">
                <Skeleton className="h-4 w-2/5" />
                <Skeleton className="h-8 w-3/5" />
                <Skeleton className="h-3 w-full" />
              </div>
            </Demo>
          </Section>

          <Section id="overlays" title="Dialogs, menus, toasts" note="Destructive actions say what they will remove and ask for the name. Toasts confirm; they never carry the only copy of important information.">
            <Demo title="Dialogs">
              <Dialog>
                <DialogTrigger asChild>
                  <Button>
                    <Camera />
                    Dialog
                  </Button>
                </DialogTrigger>
                <DialogContent
                  title="Take a snapshot"
                  description="A snapshot keeps the current content of the dataset. It takes no space until files change."
                  footer={
                    <>
                      <DialogClose asChild>
                        <Button>{t("common.cancel")}</Button>
                      </DialogClose>
                      <DialogClose asChild>
                        <Button variant="primary">{t("common.confirm")}</Button>
                      </DialogClose>
                    </>
                  }
                >
                  <Field label="Name">
                    <Input mono defaultValue="manual-2026-11-14" />
                  </Field>
                </DialogContent>
              </Dialog>
              <Button variant="danger-outline" onClick={() => setDestroyOpen(true)}>
                <Trash2 />
                Confirm by name
              </Button>
              <ConfirmDialog
                open={destroyOpen}
                onOpenChange={setDestroyOpen}
                title={t("sample.destroyTitle")}
                confirmLabel={t("sample.destroyConfirm")}
                danger
                requireName="tank/media"
                onConfirm={() => toast({ tone: "ok", title: t("sample.updateDone") })}
              >
                <p>{t("sample.destroyBody")}</p>
                <Banner status="warn" title={t("sample.destroyImpact")} />
              </ConfirmDialog>
              <Button variant="danger-outline" onClick={() => setBlockedOpen(true)}>
                <Trash2 />
                Blocked confirmation
              </Button>
              <ConfirmDialog open={blockedOpen} onOpenChange={setBlockedOpen} title={t("sample.destroyTitle")} confirmLabel={t("sample.destroyConfirm")} danger requireName="tank/media" blocked onConfirm={() => undefined}>
                <Banner status="crit" title={t("storage.dataset.destroyBlocked")}>
                  {t("storage.dataset.destroyBlockedBody")}
                </Banner>
              </ConfirmDialog>
            </Demo>
            <Demo title="Menu, popover, tooltip">
              <Menu>
                <MenuTrigger asChild>
                  <Button>
                    <MoreHorizontal />
                    Menu
                  </Button>
                </MenuTrigger>
                <MenuContent align="start">
                  <MenuLabel>tank/media</MenuLabel>
                  <MenuItem icon={Pencil}>Edit</MenuItem>
                  <MenuItem icon={Camera} shortcut="S">
                    Take a snapshot
                  </MenuItem>
                  <MenuItem icon={Share2}>Share</MenuItem>
                  <MenuSeparator />
                  <MenuItem icon={Trash2} danger>
                    Destroy…
                  </MenuItem>
                </MenuContent>
              </Menu>
              <Popover>
                <PopoverTrigger asChild>
                  <Button>
                    <User />
                    Popover
                  </Button>
                </PopoverTrigger>
                <PopoverContent align="start" className="w-64 p-1">
                  <div className="flex items-center gap-3 px-3 py-2.5">
                    <span className="flex size-9 items-center justify-center rounded-full bg-accent text-xs font-semibold text-accent-fg">MA</span>
                    <div className="min-w-0">
                      <p className="truncate text-sm font-medium text-fg">marco</p>
                      <p className="text-xs text-muted">admin</p>
                    </div>
                  </div>
                  <Separator className="my-1" />
                  <button type="button" className="flex h-8 w-full items-center gap-2.5 rounded-sm px-2.5 text-sm text-fg hover:bg-hover">
                    <Settings className="size-4 text-muted" />
                    {t("sample.preferences")}
                  </button>
                  <button type="button" className="flex h-8 w-full items-center gap-2.5 rounded-sm px-2.5 text-sm text-fg hover:bg-hover">
                    <LogOut className="size-4 text-muted" />
                    {t("sample.signOut")}
                  </button>
                </PopoverContent>
              </Popover>
              <Tooltip content="Copies the path to the clipboard">
                <Button>
                  <Copy />
                  Tooltip
                </Button>
              </Tooltip>
            </Demo>
            <Demo title="Toasts">
              <Button
                onClick={() =>
                  toast({ tone: "ok", title: t("sample.snapshotCreated"), description: t("sample.snapshotCreatedBody"), action: { label: t("sample.open"), onClick: () => {} } })
                }
              >
                Success
              </Button>
              <Button onClick={() => toast({ tone: "crit", title: t("sample.jobFailed"), description: t("sample.jobFailedBody"), action: { label: t("sample.viewLog"), onClick: () => {} } })}>
                Failure
              </Button>
              <Button onClick={() => toast({ tone: "info", title: t("sample.scrubRunning"), description: t("sample.scrubRunningBody") })}>Information</Button>
            </Demo>
          </Section>

          <Section id="data" title="Cards, tables, tabs" note="Data first: figures are large and tabular, labels are quiet. Tables scroll inside their own box.">
            <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
              <Card title="CPU" aside={<Cpu className="size-4 text-subtle" aria-hidden />}>
                <Stat label="Load 1.42" value="24" unit="%" />
              </Card>
              <Card title="Memory" aside={<MemoryStick className="size-4 text-subtle" aria-hidden />}>
                <Stat label="19.4 of 31 GiB" value="62" unit="%" />
                <Meter fraction={0.62} label="Memory" className="mt-3" />
              </Card>
              <Card title="ARC" aside={<Database className="size-4 text-subtle" aria-hidden />}>
                <Stat label="Limit 1 GiB" value="1.0" unit="GiB" />
                <Meter fraction={1} status="info" label="ARC" className="mt-3" />
              </Card>
              <Card title="Download" aside={<Download className="size-4 text-subtle" aria-hidden />}>
                <Stat label="vmbr0" value="38.2" unit="MB/s" />
              </Card>
            </div>
            <Card title="Disks" flush aside={<Badge>3</Badge>}>
              <Table>
                <thead>
                  <tr>
                    <Th>Device</Th>
                    <Th>Model</Th>
                    <Th>Use</Th>
                    <Th numeric>Size</Th>
                    <Th numeric>Temperature</Th>
                    <Th numeric>Life left</Th>
                    <Th>Health</Th>
                    <Th>
                      <span className="sr-only">Actions</span>
                    </Th>
                  </tr>
                </thead>
                <tbody>
                  {(
                    [
                      ["/dev/nvme0n1", "Samsung SSD 990 PRO", "System", "512 GB", "34 °C", "92%", "ok"],
                      ["/dev/sda", "WDC WD40EFAX", "tank", "4.0 TB", "41 °C", "—", "ok"],
                      ["/dev/sdb", "WDC WD40EFAX", "tank", "4.0 TB", "52 °C", "—", "warn"],
                    ] as const
                  ).map(([dev, model, use, size, temp, life, st], i) => (
                    <Tr key={dev} selected={i === 1}>
                      <Td mono>{dev}</Td>
                      <Td>{model}</Td>
                      <Td className="text-muted">{use}</Td>
                      <Td numeric>{size}</Td>
                      <Td numeric>{temp}</Td>
                      <Td numeric>{life}</Td>
                      <Td>
                        <StatusBadge status={st} />
                      </Td>
                      <Td className="w-0 pr-2">
                        <IconButton label="Actions" size="icon-sm">
                          <MoreHorizontal />
                        </IconButton>
                      </Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            </Card>
            {/* A table with less than 36rem is drawn as cards: on a phone, or in a narrow place like this one. */}
            <Card title="Disks, where the table is narrow" flush className="max-w-sm">
              <Table>
                <thead>
                  <tr>
                    <Th>Device</Th>
                    <Th>Model</Th>
                    <Th numeric>Size</Th>
                    <Th>Health</Th>
                  </tr>
                </thead>
                <tbody>
                  {(
                    [
                      ["/dev/sda", "WDC WD40EFAX", "4.0 TB", "ok"],
                      ["/dev/sdb", "WDC WD40EFAX", "4.0 TB", "warn"],
                    ] as const
                  ).map(([dev, model, size, st]) => (
                    <Tr key={dev}>
                      <Td mono>{dev}</Td>
                      <Td>{model}</Td>
                      <Td numeric>{size}</Td>
                      <Td>
                        <StatusBadge status={st} />
                      </Td>
                    </Tr>
                  ))}
                </tbody>
              </Table>
            </Card>
            <div className="grid gap-4 md:grid-cols-2">
              <Card>
                <Tabs defaultValue="general">
                  <TabsList>
                    <TabsTrigger value="general">General</TabsTrigger>
                    <TabsTrigger value="permissions">Permissions</TabsTrigger>
                    <TabsTrigger value="snapshots">Snapshots</TabsTrigger>
                  </TabsList>
                  <TabsContent value="general" className="text-[13px] text-muted">
                    Name, path, comment and protocol options of the share.
                  </TabsContent>
                  <TabsContent value="permissions" className="text-[13px] text-muted">
                    Who can read and who can write.
                  </TabsContent>
                  <TabsContent value="snapshots" className="text-[13px] text-muted">
                    Schedule and retention.
                  </TabsContent>
                </Tabs>
              </Card>
              <Card title="Details" aside={<StatusBadge status="ok" />}>
                <DetailList
                  items={[
                    { label: "Dataset", value: "tank/media", mono: true },
                    { label: "Mount point", value: "/tank/media", mono: true },
                    { label: "Used", value: "128 GB" },
                    { label: "Compression", value: "lz4 · 1.18×" },
                    { label: "Snapshots", value: "14" },
                  ]}
                />
              </Card>
            </div>
          </Section>

          <Section id="viz" title="Visualisations" note="Rings for how full, sparklines for the recent trend, area charts for history. Fill colours follow fixed thresholds: 80% warning, 90% critical.">
            <div className="grid gap-4 lg:grid-cols-3">
              <Card title="Capacity">
                <div className="flex flex-wrap items-center justify-around gap-4">
                  {(
                    [
                      ["tank", 0.35],
                      ["backup", 0.84],
                      ["archive", 0.95],
                    ] as const
                  ).map(([name, f]) => (
                    <div key={name} className="flex flex-col items-center gap-2">
                      <CapacityRing fraction={f} size={92} thickness={9} label={`${name}: ${Math.round(f * 100)}%`} />
                      <code className="text-xs text-muted">{name}</code>
                    </div>
                  ))}
                </div>
              </Card>
              <Card title="Network" aside={<Segmented label="Range" value={range} onValueChange={setRange} options={[{ value: "1h", label: "1 h" }, { value: "24h", label: "24 h" }, { value: "7d", label: "7 d" }]} className="h-7 [&_button]:h-6 [&_button]:px-2 [&_button]:text-xs" />} className="lg:col-span-2">
                <TrendChart
                  label="Network throughput"
                  data={netRows}
                  xKey="t"
                  series={[
                    { key: "rx", label: "Download" },
                    { key: "tx", label: "Upload" },
                  ]}
                  formatValue={(v) => `${v.toFixed(0)} MB/s`}
                />
              </Card>
            </div>
            <div className="grid gap-4 lg:grid-cols-3">
              <Card title="One row">
                <TrendChart label="Network throughput, one sample" height={120} data={netRows.slice(-1)} xKey="t" series={[{ key: "rx", label: "Download" }]} formatValue={(v) => `${v.toFixed(0)} MB/s`} />
              </Card>
              <Card title="No rows">
                <TrendChart label="Network throughput, no samples" height={120} data={[]} xKey="t" series={[{ key: "rx", label: "Download" }]} formatValue={(v) => `${v.toFixed(0)} MB/s`} />
              </Card>
              <Card title="Narrow">
                <div className="w-[300px] max-w-full">
                  <TrendChart
                    label="Network throughput, narrow"
                    height={120}
                    data={netRows}
                    xKey="t"
                    series={[
                      { key: "rx", label: "Download" },
                      { key: "tx", label: "Upload", color: "var(--chart-3)" },
                    ]}
                    formatValue={(v) => `${v.toFixed(0)} MB/s`}
                  />
                </div>
              </Card>
            </div>
            <Card title="Pool layout">
              <p className="mb-3 max-w-2xl text-[13px] text-muted">
                A pool is drawn as its structure: a frame for each group of disks that protect each other, a drive bay for each disk. The light on the bay is the status; a disk
                receiving data pulses and shows how far it is. The same bay, as a button, is the card of a disk in a list.
              </p>
              <div className="grid gap-2">
                <VdevGroup label="Mirror" caption="mirror-0" note="survives 1 disk failure" status="ok" statusLabel="Online">
                  <DiskBay status="ok" statusLabel="Online" name={<code className="text-xs">ata-WDC_WD40EFAX_WX12D80N</code>}>
                    <span className="text-xs text-muted">Online · no errors</span>
                  </DiskBay>
                  <VdevGroup label="Replacing" caption="replacing-1" status="info" statusLabel="Rebuilding">
                    <DiskBay status="crit" statusLabel="Faulted" name={<code className="text-xs">ata-WDC_WD40EFAX_WX42A91C</code>}>
                      <span className="text-xs font-medium text-crit-text">Faulted · 12 read errors</span>
                    </DiskBay>
                    <DiskBay status="info" statusLabel="Rebuilding" progress={61} name={<code className="text-xs">ata-ST4000VN006_ZW60ABCD</code>}>
                      <span className="text-xs text-muted">Rebuilding · 61%</span>
                    </DiskBay>
                  </VdevGroup>
                </VdevGroup>
                <VdevGroup label="Single disk" note="no protection" status="warn" statusLabel="Online">
                  <DiskBay
                    status="ok"
                    statusLabel="Online"
                    name={<code className="text-xs">nvme-Samsung_SSD_990_PRO_S6Z1</code>}
                    action={
                      <IconButton label="Actions" size="icon-sm">
                        <MoreHorizontal />
                      </IconButton>
                    }
                  >
                    <span className="text-xs text-muted">Online · no errors</span>
                  </DiskBay>
                </VdevGroup>
              </div>
              <div className="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                <DiskBay status="ok" statusLabel="Healthy" name="WDC WD40EFAX-68JH4N1" onClick={() => setBay("sda")} selected={bay === "sda"}>
                  <span className="text-xs text-muted">
                    <code>/dev/sda</code> · 3.6 TiB · Hard disk
                  </span>
                  <span className="mt-1 flex items-center gap-2">
                    <StatusBadge status="ok" />
                    <Badge tone="accent">Free</Badge>
                  </span>
                </DiskBay>
                <DiskBay status="crit" statusLabel="Failing" name="ST4000VN006-3CW104" onClick={() => setBay("sdb")} selected={bay === "sdb"}>
                  <span className="text-xs text-muted">
                    <code>/dev/sdb</code> · 3.6 TiB · Hard disk
                  </span>
                  <span className="mt-1 flex items-center gap-2">
                    <StatusBadge status="crit">Failing</StatusBadge>
                    <Badge>ZFS</Badge>
                  </span>
                </DiskBay>
              </div>
            </Card>
            <Card title="Timeline">
              <p className="mb-3 max-w-2xl text-[13px] text-muted">
                History on a vertical rail, newest first, grouped by day. A filled dot is a moment made by a schedule, a hollow one was made by hand.
              </p>
              <Timeline label="Snapshots of tank/media">
                <TimelineDay label="Today" aside="2 snapshots">
                  <TimelineItem time="14:00" tone="accent" title={<code>ananas-hourly-20261114-1300</code>} badge={<Badge tone="accent">Hourly</Badge>}>
                    <span>uses 12 MiB</span>
                  </TimelineItem>
                  <TimelineItem
                    time="09:12"
                    title={<code>before-upgrade</code>}
                    badge={<Badge>Manual</Badge>}
                    action={
                      <IconButton label="Actions" size="icon-sm">
                        <MoreHorizontal />
                      </IconButton>
                    }
                  >
                    <span>uses 1.4 GiB</span>
                  </TimelineItem>
                </TimelineDay>
                <TimelineDay label="Yesterday" aside="1 snapshot">
                  <TimelineItem time="01:00" tone="accent" title={<code>ananas-daily-20261113-0000</code>} badge={<Badge tone="accent">Daily</Badge>}>
                    <span>uses 310 MiB</span>
                  </TimelineItem>
                </TimelineDay>
              </Timeline>
            </Card>
            <div className="grid gap-4 sm:grid-cols-3">
              {(
                [
                  ["Read", "112", "MB/s", cpuSeries, "var(--chart-1)"],
                  ["Write", "47", "MB/s", memSeries.map((v) => v - 55), "var(--chart-2)"],
                  ["/dev/sdb", "52", "°C", wave(40, 48, 4, 11), "var(--warn)"],
                ] as const
              ).map(([label, value, unit, series, color]) => (
                <Card key={label}>
                  <div className="flex items-end justify-between gap-3">
                    <Stat label={label} value={value} unit={unit} />
                    <Sparkline values={[...series]} color={color} label={label} />
                  </div>
                </Card>
              ))}
            </div>
          </Section>

          <Section id="patterns" title="Patterns" note="No dead ends: an empty view explains itself and offers the first step; a wizard shows where you are and what comes next.">
            <Demo title="App with sections (the column becomes a row in a narrow window)" className="items-stretch">
              <div className="h-56 w-full overflow-hidden rounded-xl border border-border bg-bg">
                <AppSections
                  label="Sample sections"
                  value={appSection}
                  onChange={setAppSection}
                  sections={[
                    { id: "pools", label: "Pools", icon: Database },
                    { id: "disks", label: "Disks", icon: HardDrive },
                    { id: "datasets", label: "Datasets", icon: FolderPlus },
                  ]}
                >
                  <AppSection
                    title="Pools"
                    description="What the section is, in one sentence, with its main action on the right."
                    action={
                      <Button variant="primary">
                        <Plus />
                        Create pool
                      </Button>
                    }
                  >
                    <Skeleton className="h-16" />
                  </AppSection>
                </AppSections>
              </div>
            </Demo>
            <div className="grid gap-4 lg:grid-cols-2">
              <Card flush>
                <EmptyState
                  icon={Share2}
                  title={t("sample.noShares")}
                  action={
                    <>
                      <Button variant="primary">
                        <Plus />
                        {t("sample.createShare")}
                      </Button>
                      <Button variant="ghost">{t("sample.learnMore")}</Button>
                    </>
                  }
                >
                  {t("sample.noSharesBody")}
                </EmptyState>
              </Card>
              <Card flush>
                <div className="flex h-full flex-col">
                  <div className="border-b border-border px-5 py-4">
                    <Stepper label="Create pool" steps={steps} current={step} />
                  </div>
                  <div className="flex-1 px-5 py-4">
                    <p className="mb-3 text-[15px] font-semibold text-fg">{steps[step]}</p>
                    <RadioCards
                      label="Pool layout"
                      value={layout}
                      onValueChange={setLayout}
                      options={[
                        { value: "mirror", label: t("sample.layoutMirror"), description: t("sample.layoutMirrorBody") },
                        { value: "stripe", label: t("sample.layoutStripe"), description: t("sample.layoutStripeBody") },
                      ]}
                    />
                  </div>
                  <div className="flex justify-between gap-2 rounded-b-xl border-t border-border bg-sunken/60 px-5 py-3.5">
                    <Button variant="ghost" disabled={step === 0} onClick={() => setStep((s) => Math.max(0, s - 1))}>
                      {t("common.back")}
                    </Button>
                    <Button variant="primary" onClick={() => setStep((s) => (s + 1) % steps.length)}>
                      {t("common.next")}
                    </Button>
                  </div>
                </div>
              </Card>
            </div>
          </Section>
        </main>
      </div>
    </div>
  );
}
