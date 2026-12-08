// SPDX-License-Identifier: AGPL-3.0-only

// Files: the files of the shares, read and written on the host with the NAS account of the user.
// List and grid views, drag and drop (files from the computer to upload, items onto a folder to move), previews,
// compress and extract, search in the current folder, the recycle bin and the snapshots of the share.
import {
  ArrowDown,
  ArrowUp,
  Archive,
  ArchiveRestore,
  ChevronRight,
  Copy,
  Download,
  Eye,
  FolderInput,
  FolderOpen,
  FolderPlus,
  HardDrive,
  History,
  LayoutGrid,
  List,
  MoreHorizontal,
  PackageOpen,
  Pencil,
  RotateCcw,
  Search,
  Trash2,
  Upload as UploadIcon,
  X,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState, type DragEvent, type KeyboardEvent, type MouseEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, queryClient, setPrefs, useJobs, usePrefs, useSession } from "@/api/client";
import { errorMessage, formatBytes, relativeTime } from "@/lib/format";
import { isActive } from "@/shell/centres";
import { useAppIntent, openApp } from "@/shell/registry";
import { Button, IconButton } from "@/ui/button";
import { cn } from "@/ui/cn";
import { Banner, EmptyState, Progress, Skeleton } from "@/ui/feedback";
import { Checkbox, Input, Segmented, Select, Switch } from "@/ui/form";
import { DetailList, Table, Td, Th, Tr } from "@/ui/layout";
import { ConfirmDialog, Dialog, DialogContent, Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, toast } from "@/ui/overlay";
import { SidebarItem } from "@/ui/app";
import { Heading } from "@/ui/heading";

import {
  areaOf,
  cancelUpload,
  clearUploads,
  downloadUrl,
  enqueueUploads,
  filesAction,
  join,
  nameOf,
  originalOf,
  parentOf,
  recycleOf,
  SNAPSHOTS,
  useFileShares,
  useFolder,
  useSearch,
  useUploads,
  visible,
  type Area,
  type FileEntry,
} from "./api";
import { ActionDialog, type ActionKind, type ActionTarget } from "./dialogs";
import { EntryIcon, kindOf, Preview } from "./preview";

type SortKey = "name" | "size" | "mtime";
const DRAG_TYPE = "application/x-ananas-paths";

/** Where an item is: its path is relative to the share root; search results come from deeper folders. */
interface Item {
  path: string;
  entry: FileEntry;
}

function sortItems(items: Item[], key: SortKey, asc: boolean): Item[] {
  const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });
  return [...items].sort((a, b) => {
    const dirs = Number(b.entry.type === "dir") - Number(a.entry.type === "dir");
    if (dirs) return dirs; // folders first, whatever the order
    const by = key === "name" ? collator.compare(a.entry.name, b.entry.name) : key === "size" ? a.entry.size - b.entry.size : a.entry.mtime.localeCompare(b.entry.mtime);
    return asc ? by : -by;
  });
}

function NoAccount() {
  const { t } = useTranslation();
  const admin = useSession().data?.user.role === "admin";
  return (
    <EmptyState
      icon={FolderOpen}
      title={t("files.noAccountTitle")}
      className="h-full"
      action={
        admin ? (
          <Button variant="primary" onClick={() => openApp("users")}>
            {t("files.noAccountOpen")}
          </Button>
        ) : undefined
      }
    >
      {t(admin ? "files.noAccountAdmin" : "files.noAccountUser")}
    </EmptyState>
  );
}

/** The trail from the share root to the folder on screen; every step is a drop target in the live files. */
function Crumbs({ share, path, user, onGo, onDropOn }: { share: string; path: string; user: string; onGo: (path: string) => void; onDropOn?: (e: DragEvent, dir: string) => void }) {
  const { t } = useTranslation();
  const area = areaOf(path, user);
  const steps: { label: string; path: string }[] = [{ label: share, path: "" }];
  const rootOfArea = area === "recycle" ? recycleOf(user) : area === "snapshot" ? SNAPSHOTS : "";
  if (area !== "files") steps.push({ label: t(area === "recycle" ? "files.recycle" : "files.snapshots"), path: rootOfArea });
  const rest = path.slice(rootOfArea.length).split("/").filter(Boolean);
  rest.forEach((part, i) => steps.push({ label: part, path: join(rootOfArea, rest.slice(0, i + 1).join("/")) }));
  return (
    <nav aria-label={t("files.location")} className="min-w-0 flex-1">
      <ol className="flex min-w-0 items-center gap-0.5 overflow-x-auto text-[13px]">
        {steps.map((s, i) => {
          const last = i === steps.length - 1;
          return (
            <li key={s.path || "root"} className="flex shrink-0 items-center gap-0.5">
              {i > 0 && <ChevronRight className="size-3.5 text-subtle" aria-hidden />}
              <button
                type="button"
                onClick={() => onGo(s.path)}
                aria-current={last ? "location" : undefined}
                onDragOver={(e) => area === "files" && onDropOn && e.dataTransfer.types.includes(DRAG_TYPE) && e.preventDefault()}
                onDrop={(e) => onDropOn?.(e, s.path)}
                className={cn("max-w-48 truncate rounded-sm px-1.5 py-1 hover:bg-hover", last ? "font-semibold text-fg" : "text-muted", i === 0 && "font-medium")}
              >
                {s.label}
              </button>
            </li>
          );
        })}
      </ol>
    </nav>
  );
}

function UploadPanel() {
  const { t } = useTranslation();
  const uploads = useUploads();
  if (uploads.length === 0) return null;
  const busy = uploads.some((u) => u.state === "queued" || u.state === "running");
  return (
    <section aria-label={t("files.uploads")} className="max-h-48 shrink-0 overflow-auto border-t border-border bg-surface px-4 py-2">
      <header className="mb-1 flex items-center justify-between gap-2">
        <Heading className="text-xs font-semibold text-fg">{t("files.uploads")}</Heading>
        {!busy && (
          <Button size="sm" variant="ghost" onClick={clearUploads}>
            {t("files.clearUploads")}
          </Button>
        )}
      </header>
      <ul className="flex flex-col gap-1.5">
        {uploads.map((u) => (
          <li key={u.key} className="flex items-center gap-3 text-xs">
            <span className="w-48 min-w-0 truncate font-mono text-fg" title={u.path}>
              {nameOf(u.path)}
            </span>
            <Progress
              className="flex-1"
              value={u.size ? u.sent / u.size : u.state === "done" ? 1 : 0}
              status={u.state === "failed" ? "crit" : u.state === "done" ? "ok" : u.state === "cancelled" ? "idle" : "info"}
              label={t("files.uploadOf", { name: nameOf(u.path) })}
            />
            <span className="tabular w-36 shrink-0 text-right text-muted">
              {u.state === "running" || u.state === "queued"
                ? `${formatBytes(u.sent)} / ${formatBytes(u.size)}`
                : u.state === "failed"
                  ? t(`errors.${u.error}`, { defaultValue: t("files.uploadFailed") })
                  : t(`files.upload.${u.state}`)}
            </span>
            {(u.state === "running" || u.state === "queued") && (
              <IconButton label={t("files.cancelUpload", { name: nameOf(u.path) })} size="icon-sm" className="size-6" onClick={() => cancelUpload(u.key)}>
                <X className="size-3.5" />
              </IconButton>
            )}
          </li>
        ))}
      </ul>
    </section>
  );
}

interface MenuAction {
  id: string;
  label: string;
  icon: typeof Download;
  run: () => void;
  danger?: boolean;
}

export default function Files() {
  const { t } = useTranslation();
  const user = useSession().data?.user.username ?? "";
  const shares = useFileShares();
  const prefs = usePrefs();
  const view = prefs.data?.filesView ?? "list";
  const [share, setShare] = useState<string | null>(null);
  const [path, setPath] = useState("");
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [anchor, setAnchor] = useState<string | null>(null);
  const [sort, setSort] = useState<{ key: SortKey; asc: boolean }>({ key: "name", asc: true });
  const [typed, setTyped] = useState("");
  const [query, setQuery] = useState("");
  const [action, setAction] = useState<ActionTarget | null>(null);
  const [deleting, setDeleting] = useState<string[] | null>(null);
  const [permanent, setPermanent] = useState(false);
  const [emptying, setEmptying] = useState(false);
  const [previewing, setPreviewing] = useState<Item | null>(null);
  const [conflict, setConflict] = useState<{ files: File[]; clashes: string[] } | null>(null);
  const [dropping, setDropping] = useState(false);
  const [watched, setWatched] = useState<string[]>([]);
  const [intent, takeIntent] = useAppIntent<{ share: string; path: string }>("files");
  const jobs = useJobs();
  const listRef = useRef<HTMLDivElement>(null);

  const area: Area = areaOf(path, user);
  const writable = area === "files";
  const folder = useFolder(share, path);
  const search = useSearch(share, path, query);

  // The first share by default; another app (the Snapshots timeline) may ask for a place.
  useEffect(() => {
    if (intent) {
      setShare(intent.share);
      go(intent.path);
      takeIntent();
    } else if (share === null && shares.data?.length) setShare(shares.data[0]!.name);
  }, [intent, shares.data]);

  // Jobs started here: when one ends the folder is read again and a failure is told.
  useEffect(() => {
    const ended = (jobs.data ?? []).filter((j) => watched.includes(j.id) && !isActive(j));
    if (ended.length === 0) return;
    void queryClient.invalidateQueries({ queryKey: ["files"] });
    for (const j of ended) if (j.state !== "succeeded") toast({ tone: "crit", title: t("files.jobFailed"), description: j.error ?? j.title });
    setWatched((w) => w.filter((id) => !ended.some((j) => j.id === id)));
  }, [jobs.data, watched, t]);

  const items: Item[] = useMemo(() => {
    if (query) return (search.data?.entries ?? []).map((e) => ({ path: e.path ?? join(path, e.name), entry: e }));
    return (folder.data?.entries ?? []).filter((e) => visible(path, e)).map((e) => ({ path: join(path, e.name), entry: e }));
  }, [query, search.data, folder.data, path]);
  const sorted = useMemo(() => sortItems(items, sort.key, sort.asc), [items, sort]);
  const chosen = sorted.filter((i) => selected.has(i.path));
  const one = chosen.length === 1 ? chosen[0]! : null;

  function go(next: string) {
    setPath(next);
    setSelected(new Set());
    setAnchor(null);
    setTyped("");
    setQuery("");
  }

  const open = (item: Item) => {
    if (item.entry.type === "dir") go(item.path);
    else if (item.entry.type === "file") setPreviewing(item);
  };

  const select = (item: Item, e: MouseEvent | KeyboardEvent) => {
    if (e.shiftKey && anchor) {
      const a = sorted.findIndex((i) => i.path === anchor);
      const b = sorted.findIndex((i) => i.path === item.path);
      setSelected(new Set(sorted.slice(Math.min(a, b), Math.max(a, b) + 1).map((i) => i.path)));
      return;
    }
    setAnchor(item.path);
    if (e.ctrlKey || e.metaKey) toggle(item.path);
    else setSelected(new Set([item.path]));
  };

  const toggle = (p: string) =>
    setSelected((s) => {
      const next = new Set(s);
      if (!next.delete(p)) next.add(p);
      return next;
    });

  const ask = (kind: ActionKind, paths: string[], extra: Partial<ActionTarget> = {}) => share && setAction({ kind, share, dir: path, paths, ...extra });

  const upload = (list: File[]) => {
    if (!share || list.length === 0) return;
    const names = new Set((folder.data?.entries ?? []).map((e) => e.name));
    const clashes = list.filter((f) => names.has(f.name)).map((f) => f.name);
    if (clashes.length) setConflict({ files: list, clashes });
    else enqueueUploads(share, path, list, false);
  };

  const moveInto = async (paths: string[], dir: string) => {
    if (!share) return;
    const todo = paths.filter((p) => p !== dir && parentOf(p) !== dir && !dir.startsWith(`${p}/`));
    try {
      for (const p of todo) await filesAction(share, "move", { src: p, dst: join(dir, nameOf(p)) });
      if (todo.length) toast({ tone: "ok", title: t("files.done.move"), description: t("files.items", { count: todo.length }) });
    } catch (e) {
      toast({ tone: "crit", title: e instanceof ApiError && e.code === "already_exists" ? t("files.exists") : errorMessage(e) });
    }
  };

  const dropOn = (e: DragEvent, dir: string) => {
    const raw = e.dataTransfer.getData(DRAG_TYPE);
    if (!raw || !writable) return;
    e.preventDefault();
    e.stopPropagation();
    void moveInto(JSON.parse(raw) as string[], dir);
  };

  const dropFiles = (e: DragEvent) => {
    setDropping(false);
    if (!e.dataTransfer.types.includes("Files") || !writable) return;
    e.preventDefault();
    const list: File[] = [];
    let folders = 0;
    for (const it of Array.from(e.dataTransfer.items)) {
      if (it.kind !== "file") continue;
      if (it.webkitGetAsEntry?.()?.isDirectory) folders++;
      else if (it.getAsFile()) list.push(it.getAsFile()!);
    }
    if (folders) toast({ tone: "warn", title: t("files.noFolderUpload") });
    upload(list);
  };

  const remove = async () => {
    if (!share || !deleting) return;
    const forever = permanent || area === "recycle";
    try {
      await filesAction(share, "delete", { paths: deleting, ...(forever ? { permanent: true } : {}) });
      toast({ tone: "ok", title: t(forever ? "files.done.deletePermanent" : "files.done.delete"), description: t("files.items", { count: deleting.length }) });
      setSelected(new Set());
    } catch (e) {
      toast({ tone: "crit", title: errorMessage(e) });
      throw e;
    }
  };

  const emptyBin = async () => {
    if (!share) return;
    try {
      const r = await filesAction<{ removed: number }>(share, "recycle/empty");
      toast({ tone: "ok", title: t("files.done.empty"), description: t("files.items", { count: r.removed }) });
    } catch (e) {
      toast({ tone: "crit", title: errorMessage(e) });
      throw e;
    }
  };

  /** What can be done with these items here; the same list feeds the toolbar menu and the menu of each row. */
  const actionsFor = (list: Item[]): MenuAction[] => {
    if (!share || list.length === 0) return [];
    const paths = list.map((i) => i.path);
    const single = list.length === 1 ? list[0]! : null;
    const out: MenuAction[] = [];
    if (single?.entry.type === "file") {
      out.push({ id: "preview", label: t("files.action.preview"), icon: Eye, run: () => setPreviewing(single) });
      out.push({ id: "download", label: t("common.download"), icon: Download, run: () => window.open(downloadUrl(share, single.path), "_self") });
    }
    if (area === "files") {
      if (single) out.push({ id: "rename", label: t("files.action.rename"), icon: Pencil, run: () => ask("rename", paths) });
      out.push({ id: "move", label: t("files.action.move"), icon: FolderInput, run: () => ask("move", paths) });
      if (single) out.push({ id: "copy", label: t("files.action.copy"), icon: Copy, run: () => ask("copy", paths) });
      out.push({ id: "compress", label: t("files.action.compress"), icon: Archive, run: () => ask("compress", paths) });
      if (single && kindOf(single.entry) === "archive") out.push({ id: "extract", label: t("files.action.extract"), icon: PackageOpen, run: () => ask("extract", paths) });
      out.push({ id: "delete", label: t("files.action.delete"), icon: Trash2, danger: true, run: () => (setPermanent(false), setDeleting(paths)) });
    } else if (single && originalOf(single.path, user) !== "") {
      const from = area === "recycle" ? "recycle" : "snapshot";
      out.push({ id: "restore", label: t("files.action.restore"), icon: ArchiveRestore, run: () => ask("restore", paths, { from, original: originalOf(single.path, user) }) });
    }
    if (area === "recycle") out.push({ id: "delete", label: t("files.action.deletePermanent"), icon: Trash2, danger: true, run: () => setDeleting(paths) });
    return out;
  };

  const onKey = (e: KeyboardEvent<HTMLDivElement>) => {
    if ((e.target as HTMLElement).closest("input, textarea, [role=menu]")) return;
    const list = actionsFor(chosen);
    const run = (id: string) => list.find((a) => a.id === id)?.run();
    if (e.key === "Delete") run("delete");
    else if (e.key === "F2") run("rename");
    else if (e.key === "Backspace" && path && !query) go(parentOf(path));
    else if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "a") setSelected(new Set(sorted.map((i) => i.path)));
    else if (e.key === "Escape") setSelected(new Set());
    else return;
    e.preventDefault();
  };

  const startDrag = (e: DragEvent, item: Item) => {
    if (!writable) return;
    const paths = selected.has(item.path) ? [...selected] : [item.path];
    e.dataTransfer.setData(DRAG_TYPE, JSON.stringify(paths));
    e.dataTransfer.effectAllowed = "move";
  };

  const listing = query ? search : folder;
  const err = listing.error;

  if (shares.error instanceof ApiError && shares.error.code === "no_nas_account") return <NoAccount />;

  const places = share && (
    <>
      <SidebarItem icon={FolderOpen} active={area === "files"} onClick={() => go("")}>
        {t("files.allFiles")}
      </SidebarItem>
      <SidebarItem icon={Trash2} active={area === "recycle"} onClick={() => go(recycleOf(user))}>
        {t("files.recycle")}
      </SidebarItem>
      <SidebarItem icon={History} active={area === "snapshot"} onClick={() => go(SNAPSHOTS)}>
        {t("files.snapshots")}
      </SidebarItem>
    </>
  );

  const toolbarActions = actionsFor(chosen);
  const sortHeader = (key: SortKey, label: string, numeric?: boolean) => (
    <Th numeric={numeric} aria-sort={sort.key === key ? (sort.asc ? "ascending" : "descending") : undefined}>
      <button type="button" className="inline-flex items-center gap-1 hover:text-fg" onClick={() => setSort((s) => ({ key, asc: s.key === key ? !s.asc : true }))}>
        {label}
        {sort.key === key && (sort.asc ? <ArrowUp className="size-3" aria-hidden /> : <ArrowDown className="size-3" aria-hidden />)}
      </button>
    </Th>
  );

  const rowMenu = (item: Item) => {
    const list = actionsFor(selected.has(item.path) ? chosen : [item]);
    return (
      <Menu>
        <MenuTrigger asChild>
          <IconButton label={t("files.actionsFor", { name: item.entry.name })} size="icon-sm" onClick={(e) => e.stopPropagation()}>
            <MoreHorizontal />
          </IconButton>
        </MenuTrigger>
        <MenuContent>
          {list.map((a, i) => (
            <div key={a.id}>
              {a.danger && i > 0 && <MenuSeparator />}
              <MenuItem icon={a.icon} danger={a.danger} onSelect={a.run}>
                {a.label}
              </MenuItem>
            </div>
          ))}
        </MenuContent>
      </Menu>
    );
  };

  const nameButton = (item: Item, children: ReactNode, className?: string) => (
    <button
      type="button"
      className={cn("min-w-0 text-left outline-none focus-visible:ring-2 focus-visible:ring-ring", className)}
      onClick={(e) => select(item, e)}
      onDoubleClick={() => open(item)}
      onKeyDown={(e) => {
        if (e.key === "Enter") {
          e.preventDefault();
          open(item);
        }
      }}
      aria-label={t(item.entry.type === "dir" ? "files.openFolder" : "files.openFile", { name: item.entry.name })}
    >
      {children}
    </button>
  );

  const folderDrop = (item: Item) =>
    item.entry.type === "dir" && writable
      ? { onDragOver: (e: DragEvent) => e.dataTransfer.types.includes(DRAG_TYPE) && e.preventDefault(), onDrop: (e: DragEvent) => dropOn(e, item.path) }
      : {};

  const back = <Button onClick={() => go("")}>{t("files.backToFiles")}</Button>;
  let body: ReactNode;
  if (!share) body = shares.isPending ? <Skeleton className="m-4 h-40" /> : <EmptyState icon={HardDrive} title={t("files.noSharesTitle")} action={<Button onClick={() => void shares.refetch()}>{t("common.retry")}</Button>}>{t("files.noSharesBody")}</EmptyState>;
  else if (listing.isPending) body = <div className="flex flex-col gap-2 p-4">{[0, 1, 2, 3].map((i) => <Skeleton key={i} className="h-9" />)}</div>;
  else if (err) {
    const code = err instanceof ApiError ? err.code : "";
    const missing = code === "not_found" && area !== "files";
    body = (
      <EmptyState
        icon={missing ? (area === "recycle" ? Trash2 : History) : FolderOpen}
        title={missing ? t(area === "recycle" ? "files.binEmpty" : "files.noSnapshots") : code === "forbidden" ? t("files.forbiddenTitle") : errorMessage(err)}
        action={path ? back : <Button onClick={() => void listing.refetch()}>{t("common.retry")}</Button>}
      >
        {missing ? undefined : code === "forbidden" ? t("files.forbiddenBody") : undefined}
      </EmptyState>
    );
  } else if (sorted.length === 0)
    body = query ? (
      <EmptyState icon={Search} title={t("files.noResults", { query })} action={<Button onClick={() => (setTyped(""), setQuery(""))}>{t("files.clearSearch")}</Button>} />
    ) : area === "recycle" ? (
      <EmptyState icon={Trash2} title={t("files.binEmpty")} action={back}>{t("files.binEmptyBody")}</EmptyState>
    ) : area === "snapshot" && path === SNAPSHOTS ? (
      <EmptyState icon={History} title={t("files.noSnapshots")} action={back}>{t("files.noSnapshotsBody")}</EmptyState>
    ) : (
      <EmptyState icon={FolderOpen} title={t("files.emptyFolder")} action={writable ? <UploadButton onFiles={upload} /> : back}>
        {writable ? t("files.emptyFolderBody") : undefined}
      </EmptyState>
    );
  else if (view === "grid")
    body = (
      <ul className="grid grid-cols-[repeat(auto-fill,minmax(120px,1fr))] gap-2 p-4" aria-label={t("files.items", { count: sorted.length })}>
        {sorted.map((item) => {
          const on = selected.has(item.path);
          return (
            <li
              key={item.path}
              draggable={writable}
              onDragStart={(e) => startDrag(e, item)}
              {...folderDrop(item)}
              className={cn("group relative flex flex-col items-center gap-1.5 rounded-lg border p-2 transition-colors duration-150", on ? "border-accent bg-accent-soft" : "border-transparent hover:bg-hover")}
            >
              <Checkbox
                label={<span className="sr-only">{t("files.select", { name: item.entry.name })}</span>}
                checked={on}
                onCheckedChange={() => toggle(item.path)}
                className={cn("absolute top-1.5 left-1.5 transition-opacity", on ? "opacity-100" : "opacity-0 group-hover:opacity-100 focus-within:opacity-100")}
              />
              {nameButton(
                item,
                <>
                  <span className="flex h-24 items-center justify-center">
                    <EntryIcon share={share} path={item.path} entry={item.entry} size={item.entry.type === "dir" ? 56 : 96} className="max-h-24" />
                  </span>
                  <span className="line-clamp-2 text-center text-xs break-all text-fg">{item.entry.name}</span>
                </>,
                "flex w-full flex-col items-center",
              )}
            </li>
          );
        })}
      </ul>
    );
  else
    body = (
      <Table aria-label={t("files.items", { count: sorted.length })}>
        <thead>
          <tr>
            <Th className="w-0 pr-0">
              <Checkbox
                label={<span className="sr-only">{t("files.selectAll")}</span>}
                checked={chosen.length === sorted.length ? true : chosen.length ? "indeterminate" : false}
                onCheckedChange={(v) => setSelected(v === true ? new Set(sorted.map((i) => i.path)) : new Set())}
              />
            </Th>
            {sortHeader("name", t("files.col.name"))}
            {query && <Th>{t("files.col.folder")}</Th>}
            {sortHeader("size", t("files.col.size"), true)}
            {sortHeader("mtime", t("files.col.modified"))}
            <Th>
              <span className="sr-only">{t("common.actions")}</span>
            </Th>
          </tr>
        </thead>
        <tbody>
          {sorted.map((item) => (
            <Tr
              key={item.path}
              selected={selected.has(item.path)}
              draggable={writable}
              onDragStart={(e) => startDrag(e, item)}
              {...folderDrop(item)}
              onClick={(e) => !(e.target as HTMLElement).closest("button, [role=checkbox]") && select(item, e)}
              onDoubleClick={() => open(item)}
            >
              <Td className="w-0 pr-0">
                <Checkbox label={<span className="sr-only">{t("files.select", { name: item.entry.name })}</span>} checked={selected.has(item.path)} onCheckedChange={() => toggle(item.path)} />
              </Td>
              <Td className="max-w-0 min-w-48">
                {nameButton(
                  item,
                  <span className="flex min-w-0 items-center gap-2.5">
                    <EntryIcon share={share} path={item.path} entry={item.entry} size={20} className="shrink-0" />
                    <span className="truncate text-[13px]">{item.entry.name}</span>
                  </span>,
                  "flex w-full",
                )}
              </Td>
              {query && (
                <Td mono className="text-muted">
                  <button type="button" className="hover:underline" onClick={() => go(parentOf(item.path))}>
                    {parentOf(item.path) || "/"}
                  </button>
                </Td>
              )}
              <Td numeric className="text-muted">
                {item.entry.type === "dir" ? "—" : formatBytes(item.entry.size)}
              </Td>
              <Td className="text-muted" title={new Date(item.entry.mtime).toLocaleString()}>
                {relativeTime(item.entry.mtime)}
              </Td>
              <Td className="w-0 pr-2">{rowMenu(item)}</Td>
            </Tr>
          ))}
        </tbody>
      </Table>
    );

  return (
    <div className="@container flex h-full">
      <nav aria-label={t("files.sharesNav")} className="hidden w-48 shrink-0 flex-col gap-0.5 overflow-auto border-r border-border bg-surface p-2 @3xl:flex">
        <p className="px-2.5 pt-1 pb-1.5 text-xs font-medium text-subtle">{t("files.shares")}</p>
        {(shares.data ?? []).map((s) => (
          <SidebarItem key={s.name} icon={HardDrive} active={s.name === share && area === "files"} onClick={() => (setShare(s.name), go(""))}>
            {s.name}
          </SidebarItem>
        ))}
        {places && <p className="px-2.5 pt-4 pb-1.5 text-xs font-medium text-subtle">{share}</p>}
        {places}
      </nav>

      <div className="flex min-w-0 flex-1 flex-col" onKeyDown={onKey}>
        <div className="flex shrink-0 flex-col gap-2 border-b border-border bg-surface px-3 py-2">
          <div className="flex items-center gap-2">
            {(shares.data?.length ?? 0) > 0 && (
              <div className="w-36 shrink-0 @3xl:hidden">
                <Select value={share ?? ""} onValueChange={(v) => (setShare(v), go(""))} options={(shares.data ?? []).map((s) => ({ value: s.name, label: s.name }))} />
              </div>
            )}
            <IconButton label={t("files.up")} size="icon-sm" disabled={!path} onClick={() => go(parentOf(path))}>
              <ArrowUp />
            </IconButton>
            {share && <Crumbs share={share} path={path} user={user} onGo={go} onDropOn={dropOn} />}
          </div>
          <div className="flex flex-wrap items-center gap-2">
            {writable && share && (
              <>
                <UploadButton onFiles={upload} />
                <Button size="sm" onClick={() => ask("mkdir", [])}>
                  <FolderPlus />
                  {t("files.action.mkdir")}
                </Button>
              </>
            )}
            {area === "recycle" && (
              <Button size="sm" variant="danger-outline" onClick={() => setEmptying(true)} disabled={!folder.data?.entries.length}>
                <Trash2 />
                {t("files.emptyBin")}
              </Button>
            )}
            {area === "snapshot" && <span className="text-xs text-muted">{t("files.readOnly")}</span>}
            {share && (
              <Menu>
                <MenuTrigger asChild>
                  <Button size="sm" disabled={toolbarActions.length === 0}>
                    <MoreHorizontal />
                    {t("common.actions")}
                  </Button>
                </MenuTrigger>
                <MenuContent align="start">
                  {toolbarActions.map((a) => (
                    <MenuItem key={a.id} icon={a.icon} danger={a.danger} onSelect={a.run}>
                      {a.label}
                    </MenuItem>
                  ))}
                </MenuContent>
              </Menu>
            )}
            <form
              role="search"
              className="ml-auto w-full max-w-56 min-w-36 flex-1 @2xl:flex-none"
              onSubmit={(e) => {
                e.preventDefault();
                setQuery(typed.trim());
                setSelected(new Set());
              }}
            >
              <Input
                icon={Search}
                value={typed}
                onChange={(e) => {
                  setTyped(e.target.value);
                  if (!e.target.value) setQuery("");
                }}
                placeholder={t("files.searchHere")}
                aria-label={t("files.searchHere")}
                className="h-8"
                type="search"
              />
            </form>
            <Segmented<"list" | "grid">
              label={t("files.view")}
              value={view}
              onValueChange={(v) => setPrefs({ filesView: v })}
              className="h-8 [&>button]:h-7 [&>button]:px-2"
              options={[
                { value: "list", label: <span className="sr-only">{t("files.list")}</span>, icon: List },
                { value: "grid", label: <span className="sr-only">{t("files.grid")}</span>, icon: LayoutGrid },
              ]}
            />
          </div>
        </div>

        {folder.data?.truncated && !query && <Banner status="warn" title={t("files.truncated")} className="m-3 mb-0" />}
        {search.data?.truncated && query && <Banner status="info" title={t("files.searchTruncated")} className="m-3 mb-0" />}

        <div
          ref={listRef}
          className={cn("relative min-h-0 flex-1 overflow-auto", dropping && "outline-2 -outline-offset-4 outline-accent outline-dashed")}
          onDragOver={(e) => {
            if (writable && e.dataTransfer.types.includes("Files")) {
              e.preventDefault();
              setDropping(true);
            }
          }}
          onDragLeave={(e) => e.currentTarget === e.target && setDropping(false)}
          onDrop={dropFiles}
          onClick={(e) => e.target === e.currentTarget && setSelected(new Set())}
        >
          {body}
          {dropping && (
            <div className="pointer-events-none absolute inset-x-0 bottom-4 flex justify-center">
              <span className="rounded-full bg-accent px-3 py-1 text-xs font-medium text-accent-fg shadow-md">{t("files.dropHere", { folder: nameOf(path) || share })}</span>
            </div>
          )}
        </div>
        <UploadPanel />
      </div>

      {/* Always there from this width, so selecting never moves the list under the pointer. */}
      {share && (
        <aside aria-label={t("files.details")} className="hidden w-72 shrink-0 flex-col gap-4 overflow-auto border-l border-border bg-surface p-4 @5xl:flex">
          {one ? (
            <>
          <div className="flex justify-center">
            <EntryIcon share={share} path={one.path} entry={one.entry} size={one.entry.type === "dir" ? 64 : 160} className="max-h-40" />
          </div>
          <Heading className="text-[13px] font-semibold break-all text-fg">{one.entry.name}</Heading>
          <DetailList
            items={[
              { label: t("files.col.type"), value: t(`files.kind.${kindOf(one.entry)}`) },
              ...(one.entry.type === "dir" ? [] : [{ label: t("files.col.size"), value: formatBytes(one.entry.size) }]),
              { label: t("files.col.modified"), value: new Date(one.entry.mtime).toLocaleString() },
              { label: t("files.col.mode"), value: one.entry.mode, mono: true },
              ...(area !== "files" && originalOf(one.path, user) ? [{ label: t("files.col.original"), value: originalOf(one.path, user), mono: true }] : []),
            ]}
          />
          <div className="flex flex-wrap gap-2">
            {actionsFor([one])
              .filter((a) => ["preview", "download", "restore"].includes(a.id))
              .map((a) => (
                <Button key={a.id} size="sm" onClick={a.run}>
                  <a.icon />
                  {a.label}
                </Button>
              ))}
          </div>
            </>
          ) : (
            <>
              <Heading className="text-[13px] font-semibold break-all text-fg">{nameOf(path) || share}</Heading>
              <DetailList
                items={[
                  { label: t("files.shown"), value: t("files.items", { count: sorted.length }) },
                  ...(chosen.length > 1 ? [{ label: t("files.selected"), value: `${t("files.items", { count: chosen.length })} · ${formatBytes(chosen.reduce((n, i) => n + (i.entry.type === "dir" ? 0 : i.entry.size), 0))}` }] : []),
                ]}
              />
              <p className="text-xs text-muted">{t("files.detailsHint")}</p>
            </>
          )}
        </aside>
      )}

      <Dialog open={action !== null} onOpenChange={(o) => !o && setAction(null)}>
        {action && <ActionDialog target={action} onClose={() => setAction(null)} onJob={(id) => setWatched((w) => [...w, id])} />}
      </Dialog>

      <Dialog open={previewing !== null} onOpenChange={(o) => !o && setPreviewing(null)}>
        {previewing && share && (
          <DialogContent
            size="lg"
            title={previewing.entry.name}
            description={`${formatBytes(previewing.entry.size)} · ${new Date(previewing.entry.mtime).toLocaleString()}`}
            footer={
              <Button asChild variant="primary">
                <a href={downloadUrl(share, previewing.path)} download={previewing.entry.name}>
                  <Download />
                  {t("common.download")}
                </a>
              </Button>
            }
          >
            <Preview share={share} path={previewing.path} entry={previewing.entry} />
          </DialogContent>
        )}
      </Dialog>

      <ConfirmDialog
        open={deleting !== null}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={t(area === "recycle" ? "files.deletePermanentTitle" : "files.deleteTitle", { count: deleting?.length ?? 0 })}
        confirmLabel={t(permanent || area === "recycle" ? "files.action.deletePermanent" : "files.action.delete")}
        danger
        onConfirm={remove}
      >
        {deleting && (
          <>
            <p>{deleting.length === 1 ? <code className="text-xs break-all">{nameOf(deleting[0]!)}</code> : t("files.items", { count: deleting.length })}</p>
            {area === "recycle" ? (
              <p className="text-[13px] text-muted">{t("files.deleteForeverBody")}</p>
            ) : (
              <>
                <p className="text-[13px] text-muted">{t(permanent ? "files.deleteForeverBody" : "files.deleteBinBody")}</p>
                <Switch label={t("files.deletePermanentSwitch")} description={t("files.deletePermanentHint")} checked={permanent} onCheckedChange={setPermanent} />
              </>
            )}
          </>
        )}
      </ConfirmDialog>

      <ConfirmDialog open={emptying} onOpenChange={setEmptying} title={t("files.emptyBinTitle")} confirmLabel={t("files.emptyBin")} danger onConfirm={emptyBin}>
        <p>{t("files.emptyBinBody", { share })}</p>
      </ConfirmDialog>

      <Dialog open={conflict !== null} onOpenChange={(o) => !o && setConflict(null)}>
        {conflict && share && (
          <DialogContent
            size="sm"
            title={t("files.conflictTitle", { count: conflict.clashes.length })}
            description={t("files.conflictBody")}
            footer={
              <>
                <Button
                  onClick={() => {
                    enqueueUploads(share, path, conflict.files.filter((f) => !conflict.clashes.includes(f.name)), false);
                    setConflict(null);
                  }}
                >
                  {t("files.conflictSkip")}
                </Button>
                <Button
                  variant="danger"
                  onClick={() => {
                    enqueueUploads(share, path, conflict.files, true);
                    setConflict(null);
                  }}
                >
                  <RotateCcw />
                  {t("files.conflictReplace")}
                </Button>
              </>
            }
          >
            <ul className="max-h-40 overflow-auto font-mono text-xs text-fg">
              {conflict.clashes.map((n) => (
                <li key={n} className="truncate">
                  {n}
                </li>
              ))}
            </ul>
          </DialogContent>
        )}
      </Dialog>
    </div>
  );
}

function UploadButton({ onFiles }: { onFiles: (files: File[]) => void }) {
  const { t } = useTranslation();
  const input = useRef<HTMLInputElement>(null);
  return (
    <>
      <Button size="sm" variant="primary" onClick={() => input.current?.click()}>
        <UploadIcon />
        {t("files.upload.button")}
      </Button>
      <input
        ref={input}
        type="file"
        multiple
        hidden
        aria-hidden
        tabIndex={-1}
        onChange={(e) => {
          onFiles(Array.from(e.target.files ?? []));
          e.target.value = "";
        }}
      />
    </>
  );
}
