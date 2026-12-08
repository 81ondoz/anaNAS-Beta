// SPDX-License-Identifier: AGPL-3.0-only

// Previews. User content never runs in the interface (invariant 9,): images, audio and video are media
// elements, PDF is a frame of a reply the server sends with `Content-Security-Policy: sandbox`, and text is read
// as text into a <pre>. HTML and SVG are shown as their source text, never rendered.
import { useQuery } from "@tanstack/react-query";
import { Download, ExternalLink, File, FileArchive, FileAudio, FileImage, FileText, FileVideo, Folder, Link2, type LucideIcon } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { errorMessage } from "@/lib/format";
import { Button } from "@/ui/button";
import { cn } from "@/ui/cn";
import { Banner, Skeleton } from "@/ui/feedback";

import { downloadUrl, readHead, thumbnailUrl, type FileEntry } from "./api";

export type Kind = "folder" | "image" | "video" | "audio" | "pdf" | "text" | "archive" | "link" | "other";

const byExt: Record<string, Kind> = {};
const add = (kind: Kind, exts: string) => exts.split(" ").forEach((e) => (byExt[e] = kind));
add("image", "png jpg jpeg gif webp bmp avif");
add("video", "mp4 m4v webm mov ogv");
add("audio", "mp3 m4a aac ogg oga opus wav flac");
add("pdf", "pdf");
add("archive", "zip");
add("text", "txt md log csv tsv json yaml yml toml ini conf cfg xml html htm svg css js ts tsx jsx go py sh rs c h cpp java sql env");

export function kindOf(e: Pick<FileEntry, "name" | "type">): Kind {
  if (e.type === "dir") return "folder";
  if (e.type === "symlink") return "link";
  const dot = e.name.lastIndexOf(".");
  return (dot > 0 && byExt[e.name.slice(dot + 1).toLowerCase()]) || "other";
}

export const kindIcon: Record<Kind, LucideIcon> = {
  folder: Folder,
  image: FileImage,
  video: FileVideo,
  audio: FileAudio,
  pdf: FileText,
  text: FileText,
  archive: FileArchive,
  link: Link2,
  other: File,
};

/** Thumbnails are made on the host by Go decoders, for PNG, JPEG and GIF only. */
export const hasThumbnail = (name: string) => /\.(png|jpe?g|gif)$/i.test(name);

/** The icon of an entry, or its thumbnail when there is one; a thumbnail that fails falls back to the icon. */
export function EntryIcon({ share, path, entry, size, className }: { share: string; path: string; entry: FileEntry; size: number; className?: string }) {
  const [broken, setBroken] = useState(false);
  const kind = kindOf(entry);
  const Icon = kindIcon[kind];
  if (kind === "image" && hasThumbnail(entry.name) && !broken && size >= 40) {
    return (
      <img
        src={thumbnailUrl(share, path, size > 128 ? 256 : 128, entry)}
        alt=""
        loading="lazy"
        onError={() => setBroken(true)}
        className={cn("rounded-sm object-cover", className)}
        style={{ width: size, height: size }}
      />
    );
  }
  return <Icon aria-hidden className={cn(kind === "folder" ? "fill-warn-soft text-warn" : "text-subtle", className)} style={{ width: size, height: size }} strokeWidth={size > 40 ? 1.25 : 1.75} />;
}

function TextPreview({ share, path }: { share: string; path: string }) {
  const { t } = useTranslation();
  const head = useQuery({ queryKey: ["files", "head", share, path], queryFn: () => readHead(share, path), retry: false });
  if (head.isPending) return <Skeleton className="h-64" />;
  if (head.isError) return <Banner status="crit" title={errorMessage(head.error)} />;
  return (
    <div className="flex flex-col gap-2">
      <pre className="max-h-[60vh] overflow-auto rounded-lg border border-border bg-sunken p-3 font-mono text-xs leading-5 whitespace-pre-wrap text-fg">{head.data.text}</pre>
      {head.data.cut && <p className="text-xs text-muted">{t("files.preview.cut")}</p>}
    </div>
  );
}

/** The preview of one file, as large as the space it is given. */
export function Preview({ share, path, entry }: { share: string; path: string; entry: FileEntry }) {
  const { t } = useTranslation();
  const kind = kindOf(entry);
  const src = downloadUrl(share, path, true);
  switch (kind) {
    case "image":
      return <img src={src} alt={entry.name} className="mx-auto max-h-[60vh] max-w-full rounded-md object-contain" />;
    case "video":
      return <video src={src} controls preload="metadata" className="mx-auto max-h-[60vh] max-w-full rounded-md bg-black" aria-label={entry.name} />;
    case "audio":
      return <audio src={src} controls preload="metadata" className="w-full" aria-label={entry.name} />;
    case "pdf":
      // The reply is sandboxed by the server; some browsers refuse to draw a PDF inside a sandbox, hence the links.
      return (
        <div className="flex flex-col gap-2">
          <iframe src={src} title={entry.name} className="h-[60vh] w-full rounded-md border border-border bg-white" />
          <p className="text-xs text-muted">{t("files.preview.pdfFallback")}</p>
          <Button asChild size="sm" className="self-start">
            <a href={src} target="_blank" rel="noopener noreferrer">
              <ExternalLink />
              {t("files.preview.openTab")}
            </a>
          </Button>
        </div>
      );
    case "text":
      return <TextPreview share={share} path={path} />;
    default:
      return (
        <div className="flex flex-col items-center gap-3 py-8 text-center">
          <EntryIcon share={share} path={path} entry={entry} size={56} />
          <p className="text-[13px] text-muted">{t("files.preview.none")}</p>
          {entry.type === "file" && (
            <Button asChild size="sm">
              <a href={downloadUrl(share, path)} download={entry.name}>
                <Download />
                {t("common.download")}
              </a>
            </Button>
          )}
        </div>
      );
  }
}
