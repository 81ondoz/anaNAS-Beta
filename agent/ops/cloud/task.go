// SPDX-License-Identifier: AGPL-3.0-only

package cloud

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/guardstate"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/fs"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

// Task is a sync task saved on the host: the folders of one dataset the user picked and a
// folder of one cloud account. Modes: push (NAS to cloud "sync", deleted and replaced files kept under
// versions_path), pull (cloud to NAS "copy", never deletes on the NAS), bisync (two-way, chosen explicitly,
// never resynced automatically).
type Task struct {
	ID           string   `json:"id"`
	Remote       string   `json:"remote"`
	RemotePath   string   `json:"remote_path"`
	Dataset      string   `json:"dataset"`
	Path         string   `json:"path"`
	Account      string   `json:"account"`
	Mode         string   `json:"mode"`
	Include      []string `json:"include"`
	Exclude      []string `json:"exclude"`
	MaxDelete    *int     `json:"max_delete"` // push and pull: files; bisync: percent of the files
	VersionsPath string   `json:"versions_path,omitempty"`
	Bwlimit      string   `json:"bwlimit,omitempty"`
	Conflict     string   `json:"conflict,omitempty"`
	PresyncKeep  int      `json:"presync_keep,omitempty"`
	// Experimental must be set for a two-way task on iCloud Drive (DESIGN, Cloud synchronisation).
	Experimental bool `json:"experimental,omitempty"`
}

var (
	bwSimpleRe = regexp.MustCompile(`^(off|[0-9]{1,6}[KkMmGg]?)$`)
	bwSlotRe   = regexp.MustCompile(`^((Mon|Tue|Wed|Thu|Fri|Sat|Sun)-)?([01][0-9]|2[0-3]):[0-5][0-9],(off|[0-9]{1,6}[KkMmGg]?)$`)
	stampRe    = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)
	conflicts  = map[string]bool{"newer": true, "older": true, "larger": true, "smaller": true, "path1": true, "path2": true, "none": true}
)

// relPath checks a folder relative to a root: no leading or trailing "/", no ".", "..", empty component, NUL
// or line break, and no filter metacharacter (folders come from a picker, never patterns).
func relPath(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > 1024 || strings.ContainsAny(p, "\x00\r\n\\*?[]{}") {
		return badParams("invalid folder %q", p)
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return badParams("invalid folder %q", p)
		}
	}
	return nil
}

func overlap(a, b string) bool {
	return a == b || a == "" || b == "" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (d Deps) validTask(t *Task) error {
	if err := checkID("task", t.ID); err != nil {
		return err
	}
	if err := checkID("remote", t.Remote); err != nil {
		return err
	}
	_, meta, err := d.remoteSection(t.Remote)
	if err != nil {
		return err
	}
	if err := d.Pools.CheckDataset(t.Dataset); err != nil {
		return err
	}
	if _, err := fs.Account(d.Sys.Files, t.Account); err != nil {
		return err
	}
	if err := relPath(t.Path); err != nil {
		return err
	}
	if err := relPath(t.RemotePath); err != nil {
		return err
	}
	if len(t.Include)+len(t.Exclude) > 200 {
		return badParams("at most 200 include and exclude folders")
	}
	for _, p := range append(append([]string{}, t.Include...), t.Exclude...) {
		if p == "" {
			return badParams("an empty include or exclude folder")
		}
		if err := relPath(p); err != nil {
			return err
		}
	}
	if t.MaxDelete == nil || *t.MaxDelete < 0 {
		return badParams("max_delete is required")
	}
	switch t.Mode {
	case "push":
		if *t.MaxDelete > 1_000_000 {
			return badParams("max_delete is at most 1000000")
		}
		if err := relPath(t.VersionsPath); err != nil || t.VersionsPath == "" {
			return badParams("a push task needs a versions folder")
		}
		if overlap(t.VersionsPath, t.RemotePath) {
			return badParams("the versions folder must be outside the synced cloud folder")
		}
	case "pull":
		if *t.MaxDelete > 1_000_000 {
			return badParams("max_delete is at most 1000000")
		}
	case "bisync":
		if *t.MaxDelete < 1 || *t.MaxDelete > 100 {
			return badParams("for a two-way task max_delete is a percentage, 1 to 100")
		}
		if t.Conflict == "" {
			t.Conflict = "newer"
		}
		if !conflicts[t.Conflict] {
			return badParams("invalid conflict policy")
		}
		if meta.Type == "iclouddrive" && !t.Experimental {
			return badParams("two-way sync with iCloud Drive is experimental and must be asked for")
		}
	default:
		return badParams("the mode is push, pull or bisync")
	}
	if meta.Type == "iclouddrive" && meta.Service == "photos" && t.Mode != "pull" {
		return badParams("iCloud Photos can only be downloaded")
	}
	if t.Bwlimit != "" {
		slots := strings.Fields(t.Bwlimit)
		ok := len(slots) <= 12
		for _, s := range slots {
			ok = ok && (bwSlotRe.MatchString(s) || (len(slots) == 1 && bwSimpleRe.MatchString(s)))
		}
		if !ok {
			return badParams("invalid bandwidth limit")
		}
	}
	if t.PresyncKeep == 0 {
		t.PresyncKeep = 7
	}
	if t.PresyncKeep < 1 || t.PresyncKeep > 100 {
		return badParams("presync_keep is 1 to 100")
	}
	return nil
}

func (d Deps) taskPath(id string) string { return filepath.Join(d.Etc, "tasks", id+".json") }

func (d Deps) task(id string) (Task, error) {
	var t Task
	if checkID("task", id) != nil {
		return t, badParams("invalid task id")
	}
	if readJSON(d.taskPath(id), &t) != nil {
		return t, apierr.New(apierr.NotFound, "no task %s", id)
	}
	return t, nil
}

func (d Deps) tasks() ([]Task, error) {
	entries, _ := os.ReadDir(filepath.Join(d.Etc, "tasks"))
	out := []Task{}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok {
			if t, err := d.task(id); err == nil {
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func (d Deps) taskApply(_ context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Task Task `json:"task"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams("invalid parameters")
	}
	if err := d.validTask(&p.Task); err != nil {
		return nil, err
	}
	data, _ := json.Marshal(p.Task)
	if err := writeRoot(d.taskPath(p.Task.ID), data); err != nil {
		return nil, apierr.New(apierr.Internal, "cannot save the task")
	}
	return map[string]any{"task": p.Task}, nil
}

func (d Deps) taskDelete(_ context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		Task string `json:"task"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams("invalid parameters")
	}
	if _, err := d.task(p.Task); err != nil {
		return nil, err
	}
	_ = os.Remove(d.taskPath(p.Task))
	_ = os.RemoveAll(filepath.Join(d.Var, "state", p.Task))
	return map[string]string{"task": p.Task}, nil
}

func (d Deps) taskList(_ context.Context, _ json.RawMessage) (any, error) {
	list, err := d.tasks()
	return map[string]any{"tasks": list}, err
}

type runParams struct {
	Task       string `json:"task"`
	DryRun     bool   `json:"dry_run"`
	Resync     bool   `json:"resync"`
	ResyncMode string `json:"resync_mode"`
}

// RunSpec is what a cloud job process receives in its specification (no secret: the credentials are in the
// configuration file the arguments name).
type RunSpec struct {
	Task   string   `json:"task"`
	Mode   string   `json:"mode"`
	DryRun bool     `json:"dry_run"`
	Home   string   `json:"home"`
	Args   []string `json:"args"`
	// Empty is the run used instead when this one fails because the cloud folder does not exist: the preview
	// of a resync of a new task, which then is a copy of the NAS folder to an empty one.
	Empty *RunSpec `json:"empty,omitempty"`
}

// PresyncPrefix names the snapshot taken before every run.
const PresyncPrefix = "ananas-presync-"

func (d Deps) taskRun(ctx context.Context, raw json.RawMessage) (any, error) {
	// The ransomware guard pauses every run while an incident is in force: the damage is not uploaded.
	if err := guardstate.CheckCloud(d.Sys.Files); err != nil {
		return nil, err
	}
	var p runParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badParams("invalid parameters")
	}
	t, err := d.task(p.Task)
	if err != nil {
		return nil, err
	}
	if err := d.validTask(&t); err != nil {
		return nil, err
	}
	if p.Resync && t.Mode != "bisync" {
		return nil, badParams("only a two-way task is resynced")
	}
	if p.ResyncMode == "" {
		p.ResyncMode = "path1"
	}
	if p.Resync && p.ResyncMode != "path1" && p.ResyncMode != "path2" && p.ResyncMode != "newer" {
		return nil, badParams("resync_mode is path1 (the NAS wins), path2 (the cloud wins) or newer")
	}
	cred, err := fs.Account(d.Sys.Files, t.Account)
	if err != nil {
		return nil, err
	}
	mp, err := d.mounted(ctx, t.Dataset)
	if err != nil {
		return nil, err
	}
	local := mp
	if t.Path != "" {
		local = mp + "/" + t.Path
	}
	if err := noLinks(mp, t.Path, t.Mode == "pull"); err != nil {
		return nil, err
	}
	if d.Jobs.Running(ctx, t.Dataset) {
		return nil, apierr.New(apierr.Busy, "another job is writing this dataset")
	}
	state, err := d.stateDir(t.ID, cred)
	if err != nil {
		return nil, err
	}
	dir, conf, err := d.runDir(t.Remote, cred, "")
	if err != nil {
		return nil, err
	}
	id := filepath.Base(dir)
	abort := func(err error) (any, error) { d.finishRun(id); return nil, err }
	filter := filterRules(t)
	if filter != "" {
		f := filepath.Join(dir, "filter.txt")
		if os.WriteFile(f, []byte(filter), 0o600) != nil || d.chown(f, cred) != nil {
			return abort(apierr.New(apierr.Internal, "cannot write the filter"))
		}
	}
	snapshot := ""
	if !p.DryRun {
		if snapshot, err = d.presync(ctx, t); err != nil {
			return abort(err)
		}
	}
	params, _ := json.Marshal(Runs(t, local, conf, dir, state, filter != "", p, d.now().UTC()))
	sum, err := d.Jobs.Start(ctx, jobs.Spec{Kind: "cloud.task.run", Dataset: t.Dataset, Account: t.Account,
		UID: cred.UID, GID: cred.GID, Groups: cred.Groups, Root: mp, Params: params})
	if err != nil {
		return abort(err)
	}
	m, _ := json.Marshal(runMeta{Remote: t.Remote, Job: sum.ID, Created: d.now().UTC()})
	_ = writeRoot(filepath.Join(d.Var, "runs", id+".json"), m)
	return map[string]any{"job_id": sum.ID, "state": sum.State, "snapshot": snapshot}, nil
}

// mounted is the check of every fs operation: the kernel says the dataset is mounted and
// zfs.Servable finds no guest volume and nothing unmounted below it.
func (d Deps) mounted(ctx context.Context, dataset string) (string, error) {
	if err := d.Pools.CheckDataset(dataset); err != nil {
		return "", err
	}
	info, err := sysexec.ReadFile(d.Sys.Files, "proc/self/mountinfo", 8<<20)
	if err != nil {
		return "", apierr.New(apierr.Internal, "cannot read the mount table")
	}
	if !zfs.Mounted(info, dataset) {
		return "", apierr.New(apierr.Busy, "the dataset %s is not mounted", dataset)
	}
	return zfs.Servable(ctx, d.Sys, d.Pools, dataset)
}

// noLinks refuses a task folder reached through a symbolic link (rclone would follow the start folder out of
// the dataset). A folder that does not exist is refused too, except for a download, which creates it.
func noLinks(mp, rel string, mayCreate bool) error {
	cur := mp
	for _, c := range strings.Split(rel, "/") {
		if c == "" {
			continue
		}
		cur += "/" + c
		fi, err := os.Lstat(cur)
		switch {
		case os.IsNotExist(err) && mayCreate:
			return nil
		case err != nil:
			return apierr.New(apierr.NotFound, "the folder %s does not exist", rel)
		case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
			return apierr.New(apierr.Forbidden, "the folder %s is not a plain folder", rel)
		}
	}
	return nil
}

// stateDir is the task's own directory (bisync listings, rclone cache), owned by the task's account.
func (d Deps) stateDir(task string, cred fs.Cred) (string, error) {
	base := filepath.Join(d.Var, "state")
	dir := filepath.Join(base, task)
	for _, p := range []string{d.Var, base} {
		if os.MkdirAll(p, 0o711) != nil {
			return "", apierr.New(apierr.Internal, "cannot create the task state")
		}
		_ = os.Chmod(p, 0o711)
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return "", apierr.New(apierr.Internal, "cannot create the task state")
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return "", apierr.New(apierr.Internal, "the task state is not a folder")
	}
	if err := d.chown(dir, cred); err != nil {
		return "", apierr.New(apierr.Internal, "cannot give the task state to its account")
	}
	return dir, nil
}

// filterRules turns the picked folders into rclone filter rules: excludes first, then includes, then
// everything else out when something is included.
func filterRules(t Task) string {
	var b strings.Builder
	for _, p := range t.Exclude {
		b.WriteString("- /" + p + "/**\n")
	}
	for _, p := range t.Include {
		b.WriteString("+ /" + p + "/**\n")
	}
	if len(t.Include) > 0 {
		b.WriteString("- **\n")
	}
	return b.String()
}

// Args are the rclone arguments of a run. The job log stays lean: one JSON line per notice, error
// and statistics every ten seconds, never one line per file.
// Runs are the rclone runs of one job: the run of the task, after a mkdir of its cloud folder for a resync
// (bisync needs both roots, and the folder of a new task does not exist yet: rclone v1.75.2 stops with
// "directory not found").
func Runs(t Task, local, conf, home, state string, filter bool, p runParams, now time.Time) []RunSpec {
	run := RunSpec{Task: t.ID, Mode: t.Mode, DryRun: p.DryRun, Home: home, Args: Args(t, local, conf, home, state, filter, p, now)}
	if p.Resync && p.DryRun {
		// A preview makes no folder: if the cloud folder is missing, preview the copy into an empty one.
		cp := t
		cp.Mode = "copy"
		run.Empty = &RunSpec{Task: t.ID, Mode: "copy", DryRun: true, Home: home, Args: Args(cp, local, conf, home, state, filter, p, now)}
	}
	if !p.Resync || p.DryRun {
		return []RunSpec{run}
	}
	mkdir := []string{"--config", conf, "--cache-dir", state + "/cache", "--use-json-log", "--log-level", "NOTICE",
		"mkdir", t.Remote + ":" + t.RemotePath}
	return []RunSpec{{Task: t.ID, Mode: "mkdir", Home: home, Args: mkdir}, run}
}

func Args(t Task, local, conf, home, state string, filter bool, p runParams, now time.Time) []string {
	remote := t.Remote + ":" + t.RemotePath
	a := []string{"--config", conf, "--cache-dir", state + "/cache", "--use-json-log", "--log-level", "NOTICE",
		"--stats", "10s", "--stats-one-line", "--stats-log-level", "NOTICE", "--max-delete", strconv.Itoa(*t.MaxDelete)}
	if filter {
		a = append(a, "--filter-from", home+"/filter.txt")
	}
	if t.Bwlimit != "" {
		a = append(a, "--bwlimit", t.Bwlimit)
	}
	if p.DryRun {
		a = append(a, "--dry-run")
	}
	switch t.Mode {
	case "push":
		versions := t.Remote + ":" + t.VersionsPath + "/" + now.Format("2006-01-02T150405Z")
		a = append(a, "sync", local, remote, "--backup-dir", versions)
	case "pull":
		a = append(a, "copy", remote, local)
	case "copy": // the preview of a resync into a cloud folder that does not exist yet
		a = append(a, "copy", local, remote)
	case "bisync":
		a = append(a, "bisync", local, remote, "--workdir", state+"/bisync", "--resilient", "--recover",
			"--max-lock", "2m", "--conflict-resolve", t.Conflict, "--conflict-loser", "num",
			"--conflict-suffix", "conflict", "--compare", "size,modtime")
		if p.Resync {
			a = append(a, "--resync", "--resync-mode", p.ResyncMode)
		}
	}
	return a
}

// presync takes the snapshot of a run and keeps the newest PresyncKeep of the task. Servable has
// already made sure no guest volume is below the dataset, so the snapshot is recursive.
func (d Deps) presync(ctx context.Context, t Task) (string, error) {
	prefix := PresyncPrefix + t.ID + "-"
	name := t.Dataset + "@" + prefix + d.now().UTC().Format("20060102T150405Z")
	if _, err := sysexec.Op(sysexec.WithTimeout(ctx, 2*time.Minute), d.Sys.Exec, "zfs", "snapshot", "-r", name); err != nil {
		return "", apierr.New(apierr.ExecFailed, "the snapshot before the run failed")
	}
	out, err := sysexec.Op(ctx, d.Sys.Exec, "zfs", "list", "-H", "-o", "name", "-t", "snapshot", "-s", "creation", "-d", "1", t.Dataset)
	if err != nil {
		return name, nil // the retention runs again next time
	}
	var mine []string
	for _, s := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// Exactly this task: "a-" must not match the snapshots of task "a-b".
		if ts, ok := strings.CutPrefix(s, t.Dataset+"@"+prefix); ok && stampRe.MatchString(ts) {
			mine = append(mine, s)
		}
	}
	for i := 0; i < len(mine)-t.PresyncKeep; i++ {
		_, _ = sysexec.Op(sysexec.WithTimeout(ctx, 2*time.Minute), d.Sys.Exec, "zfs", "destroy", "-r", mine[i])
	}
	return name, nil
}
