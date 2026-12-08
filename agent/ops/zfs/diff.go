// SPDX-License-Identifier: AGPL-3.0-only

package zfs

import (
	"context"
	"encoding/json"
	"path"
	"strconv"
	"strings"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// ---- zfs.snapshot.diff (contract 1.13,): the first step of the guided restore ----

// DiffLimit is the most changes zfs.snapshot.diff returns.
const DiffLimit = 10000

// Change is one path that differs between a snapshot and the live dataset, relative to the dataset's root.
type Change struct {
	Change  string `json:"change"` // modified, added, removed, renamed
	Type    string `json:"type"`   // file, directory, link, other
	Path    string `json:"path"`
	NewPath string `json:"new_path,omitempty"`
}

type diffResult struct {
	Snapshot  string   `json:"snapshot"`
	Dataset   string   `json:"dataset"`
	Changes   []Change `json:"changes"`
	Truncated bool     `json:"truncated"`
}

var diffChanges = map[string]string{"M": "modified", "+": "added", "-": "removed", "R": "renamed"}

func diffType(t string) string {
	switch t {
	case "F":
		return "file"
	case "/":
		return "directory"
	case "@":
		return "link"
	}
	return "other"
}

// unescapeDiff undoes the escaping of zfs diff: every byte outside printable ASCII, and the backslash and the space,
// is written as a backslash and four octal digits (\0040 for a space).
func unescapeDiff(s string) (string, bool) {
	if !strings.Contains(s, `\`) {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+5 > len(s) {
			return "", false
		}
		n, err := strconv.ParseUint(s[i+1:i+5], 8, 16)
		if err != nil || n > 255 {
			return "", false
		}
		b.WriteByte(byte(n))
		i += 4
	}
	return b.String(), true
}

// relative turns an absolute path zfs printed into one relative to mount; ok is false outside it.
func relative(mount, p string) (string, bool) {
	if p == mount {
		return "", false
	}
	rel, ok := strings.CutPrefix(p, strings.TrimSuffix(mount, "/")+"/")
	if !ok || rel == "" {
		return "", false
	}
	return rel, true
}

// skipped are the top-level names the restore never shows: the snapshot directory, the recycle bins and the upload
// area of the Files app, and the canaries of the guard.
func skipped(rel string) bool {
	first, _, _ := strings.Cut(rel, "/")
	switch first {
	case ".zfs", ".recycle", ".ananas-upload":
		return true
	}
	return !strings.Contains(rel, "/") && (strings.EqualFold(rel, "!ananas-canary-do-not-touch.txt") ||
		strings.EqualFold(rel, "~ananas-canary-do-not-touch.txt"))
}

// ParseDiff reads the output of "zfs diff -FH" for a dataset mounted at mount.
func ParseDiff(out []byte, mount string) (changes []Change, truncated bool, err error) {
	changes = []Change{}
	for _, line := range strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n") {
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 3 || len(cols) > 4 {
			return nil, false, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
		kind, ok := diffChanges[cols[0]]
		if !ok || (kind == "renamed") != (len(cols) == 4) {
			return nil, false, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
		p, ok := unescapeDiff(cols[2])
		if !ok {
			return nil, false, apierr.New(apierr.ExecFailed, "unexpected output format")
		}
		rel, ok := relative(mount, path.Clean(p))
		if !ok || skipped(rel) {
			continue
		}
		c := Change{Change: kind, Type: diffType(cols[1]), Path: rel}
		if kind == "renamed" {
			np, ok := unescapeDiff(cols[3])
			if !ok {
				return nil, false, apierr.New(apierr.ExecFailed, "unexpected output format")
			}
			if c.NewPath, ok = relative(mount, path.Clean(np)); !ok {
				c.NewPath = ""
			}
		}
		if len(changes) == DiffLimit {
			return changes, true, nil
		}
		changes = append(changes, c)
	}
	return changes, false, nil
}

func (d Deps) snapshotDiff(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Snapshot string `json:"snapshot"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams()
	}
	dataset, _, err := d.Pools.CheckSnapshot(p.Snapshot)
	if err != nil {
		return nil, err
	}
	mount, err := Servable(ctx, d.Sys, d.Pools, dataset)
	if err != nil {
		return nil, err
	}
	out, err := d.runLong(ctx, "zfs", "diff", "-F", "-H", p.Snapshot, dataset)
	if err != nil {
		return nil, err
	}
	changes, truncated, err := ParseDiff(out, mount)
	if err != nil {
		return nil, err
	}
	return diffResult{Snapshot: p.Snapshot, Dataset: dataset, Changes: changes, Truncated: truncated}, nil
}
