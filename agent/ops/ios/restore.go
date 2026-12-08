// SPDX-License-Identifier: AGPL-3.0-only

package ios

// The restore of one version of a device's backup to the device (contract 1.10).
//
// What idevicebackup2 1.4.0 does (tools/idevicebackup2.c, read on the build VM for):
//   - "restore" reads <dir>/<udid>/Info.plist, Manifest.plist (IsEncrypted) and Status.plist (SnapshotState must be
//     "finished": "Cannot ensure we restore from a successful backup"), then serves what the device asks for.
//     The message loop obeys every request of the device whatever the command, the writing ones included
//     (UploadFiles, MoveItems, RemoveItems, CreateDirectory, CopyItem; --copy makes the device ask for a copy of
//     the backup folder): a restore can write into the folder it restores from. A read-only snapshot folder
//     (.zfs/snapshot) is therefore not used: the version is cloned to <dataset>/restore, writable, and destroyed
//     after the job by the backend (a leftover clone is replaced by the next restore).
//   - Options: --system (RestoreSystemFiles), --settings (restore the device's settings; without it they are
//     preserved), --remove (RemoveItemsNotRestored), --skip-apps (no RestoreApplications.plist, apps are not
//     reinstalled), --no-reboot (RestoreShouldReboot false; the default reboots), --copy (not offered: it copies
//     the backup into the clone, which is destroyed), --password (argv: never used).
//   - The password of an encrypted backup: --password, else BACKUP_PASSWORD, else with -i one prompt "Enter backup
//     password" read by getchar from standard input up to a newline (printable ASCII kept, 255 bytes at most).
//     Without -i and without a password the tool stops with "a backup password is required to restore an
//     encrypted backup". At the end of its input the reader spins (EOF is not 0), so the job keeps the tool's
//     standard input open until the tool has ended. The password goes to the device in the Restore request;
//     the device checks it.
//   - The end: "Restore Successful." (after "The device should reboot now." when it reboots), else "Restore
//     Failed (Error Code N)." or "Restore Aborted.", with the device's "ErrorCode N: <description>" before it;
//     a refusal to start is "ERROR: Could not start restore process: ...". The exit status is the device's error.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
)

const (
	// KindRestore is the job kind of a restore.
	KindRestore = "ios.restore.start"
	// CloneName is the dataset below a device's dataset that holds the version being restored.
	CloneName = "restore"
	// VersionPrefix starts the name of every version the backend takes after a successful backup.
	VersionPrefix = "ananas-ios-"

	timeoutZFS = 2 * time.Minute
)

var versionNameRe = regexp.MustCompile(`^ananas-ios-[0-9]{8}T[0-9]{6}Z$`)

// restoreJob is what the restore job reads back from its specification: never the password, only whether its
// standard input carries one.
type restoreJob struct {
	UDID     string `json:"udid"`
	Version  string `json:"version"`
	System   bool   `json:"system"`
	Settings bool   `json:"settings"`
	Remove   bool   `json:"remove"`
	SkipApps bool   `json:"skip_apps"`
	Reboot   bool   `json:"reboot"`
	Password bool   `json:"password"`
}

type restoreParams struct {
	UDID     string  `json:"udid"`
	Dataset  string  `json:"dataset"`
	Version  string  `json:"version"`
	System   bool    `json:"system"`
	Settings bool    `json:"settings"`
	Remove   bool    `json:"remove"`
	SkipApps bool    `json:"skip_apps"`
	Reboot   *bool   `json:"reboot"`
	Password *string `json:"password"`
}

// zfs runs one zfs command with the family's timeout.
func (d Deps) zfs(ctx context.Context, args ...string) (sysexec.Result, error) {
	return d.Sys.Exec.Run(sysexec.WithTimeout(ctx, timeoutZFS), "zfs", args...)
}

func zfsErr(err error, what string) error {
	var ee *sysexec.ExitError
	switch {
	case errors.Is(err, sysexec.ErrNotInstalled):
		return apierr.New(apierr.NotInstalled, "zfs is not installed")
	case errors.As(err, &ee) && strings.Contains(ee.Stderr, "does not exist"):
		return apierr.New(apierr.NotFound, "%s does not exist", what)
	}
	return apierr.New(apierr.ExecFailed, "zfs could not handle %s", what)
}

// removeClone destroys the restore clone of dataset if it is one: a dataset at <dataset>/restore whose origin
// is a version of dataset. Anything else at that name is never touched.
func (d Deps) removeClone(ctx context.Context, dataset string) error {
	clone := dataset + "/" + CloneName
	res, err := d.zfs(ctx, "list", "-H", "-o", "name,origin", "-t", "filesystem", clone)
	if err != nil {
		var ee *sysexec.ExitError
		if errors.As(err, &ee) && strings.Contains(ee.Stderr, "does not exist") {
			return nil
		}
		return zfsErr(err, "the restore dataset")
	}
	f := strings.Split(strings.TrimSpace(string(res.Stdout)), "\t")
	if len(f) != 2 || f[0] != clone || !strings.HasPrefix(f[1], dataset+"@"+VersionPrefix) {
		return apierr.New(apierr.Busy, "%s is not a restore of this device: remove it first", clone)
	}
	if d.Jobs.Running(ctx, clone) {
		return apierr.New(apierr.Busy, "a restore of this device is running")
	}
	if _, err := d.zfs(ctx, "destroy", clone); err != nil {
		return zfsErr(err, "the restore dataset")
	}
	return nil
}

// restoreStart restores one version of the device's dataset to the device: the version is cloned to
// <dataset>/restore, given to the service user, and a job runs idevicebackup2 restore on it. The password of an
// encrypted backup goes to the job's standard input only (jobs.Spec.Stdin): never its arguments, environment or
// specification, never a file that outlives the start.
func (d Deps) restoreStart(ctx context.Context, raw json.RawMessage) (any, error) {
	var p restoreParams
	if err := json.Unmarshal(raw, &p); err != nil || !udidRe.MatchString(p.UDID) {
		return nil, badParams("invalid parameters")
	}
	if !versionNameRe.MatchString(p.Version) {
		return nil, badParams("the version is a snapshot named ananas-ios-YYYYMMDDTHHMMSSZ")
	}
	if p.Password != nil && !validPassword(*p.Password) {
		return nil, badParams("the backup password is 1 to 255 printable ASCII characters (letters, digits, space and punctuation)")
	}
	if err := d.datasetFor(p.Dataset, p.UDID); err != nil {
		return nil, err
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	if _, err := d.version(ctx, cred); err != nil {
		return nil, err
	}
	if d.Jobs.Running(ctx, p.Dataset) {
		return nil, apierr.New(apierr.Busy, "a backup or a restore of this device is running")
	}
	snap := p.Dataset + "@" + p.Version
	if res, err := d.zfs(ctx, "list", "-H", "-o", "name", "-t", "snapshot", snap); err != nil {
		return nil, zfsErr(err, "this version")
	} else if strings.TrimSpace(string(res.Stdout)) != snap {
		return nil, apierr.New(apierr.NotFound, "this version does not exist")
	}
	if err := d.removeClone(ctx, p.Dataset); err != nil {
		return nil, err
	}
	clone := p.Dataset + "/" + CloneName
	if _, err := d.zfs(ctx, "clone", "-o", "setuid=off", "-o", "devices=off", snap, clone); err != nil {
		return nil, zfsErr(err, "the version")
	}
	fail := func(err error) (any, error) {
		_, _ = d.zfs(context.WithoutCancel(ctx), "destroy", clone)
		return nil, err
	}
	mp, err := d.mounted(ctx, clone)
	if err != nil {
		return fail(err)
	}
	prepare := d.Prepare
	if prepare == nil {
		prepare = PrepareRoot
	}
	if err := prepare(mp, cred); err != nil {
		return fail(apierr.New(apierr.Internal, "the restore folder cannot be given to %s: %v", ServiceUser, err))
	}
	job := restoreJob{UDID: p.UDID, Version: p.Version, System: p.System, Settings: p.Settings, Remove: p.Remove,
		SkipApps: p.SkipApps, Reboot: p.Reboot == nil || *p.Reboot, Password: p.Password != nil}
	params, _ := json.Marshal(job)
	spec := jobs.Spec{Kind: KindRestore, Dataset: clone, Account: ServiceUser, UID: cred.UID, GID: cred.GID,
		Groups: cred.Groups, Root: mp, Params: params}
	if p.Password != nil {
		spec.Stdin = append([]byte(*p.Password), '\n')
		defer clear(spec.Stdin)
	}
	sum, err := d.Jobs.Start(ctx, spec)
	if err != nil {
		return fail(err)
	}
	return map[string]any{"job_id": sum.ID, "state": sum.State, "clone": clone}, nil
}

// InputStarter starts a job's tool in dir with stdin as its standard input and returns its combined output and
// the function that waits for it to end.
type InputStarter func(ctx context.Context, dir, tool string, args []string, stdin io.Reader) (output io.Reader, wait func() error, err error)

// RunRestoreJob is the body of a restore job: systemd has started it as the service user with the password, if
// any, on in. It runs idevicebackup2 restore on the clone and ends with the result, or with the error and the
// reason the backend shows ("find_my", "password", "locked" or "").
func RunRestoreJob(ctx context.Context, env string, in io.Reader, w io.Writer, start InputStarter) error {
	spec, err := jobs.DecodeSpec(env)
	if err != nil {
		return err
	}
	rep := &jobs.Reporter{W: w, Now: time.Now}
	var p restoreJob
	if spec.Kind != KindRestore || json.Unmarshal(spec.Params, &p) != nil || !udidRe.MatchString(p.UDID) ||
		!strings.HasPrefix(spec.Root, "/") || !versionNameRe.MatchString(p.Version) {
		err := apierr.New(apierr.InvalidParams, "invalid job parameters")
		rep.End(nil, err)
		return err
	}
	var password []byte
	if p.Password {
		if in == nil {
			in = strings.NewReader("")
		}
		buf, _ := io.ReadAll(io.LimitReader(in, maxPassword+2))
		line, ok := strings.CutSuffix(string(buf), "\n")
		clear(buf)
		if !ok || !validPassword(line) {
			err := apierr.New(apierr.InvalidParams, "the job did not get a valid backup password")
			rep.End(nil, err)
			return err
		}
		password = []byte(line)
		defer clear(password)
	}
	args := []string{}
	if p.Password {
		args = append(args, "-i") // the only mode in which the tool reads its standard input
	}
	args = append(args, "-u", p.UDID, "restore")
	for _, o := range []struct {
		on   bool
		flag string
	}{{p.System, "--system"}, {p.Settings, "--settings"}, {p.Remove, "--remove"}, {p.SkipApps, "--skip-apps"}, {!p.Reboot, "--no-reboot"}} {
		if o.on {
			args = append(args, o.flag)
		}
	}
	args = append(args, spec.Root)

	// The password goes through a pipe whose write end stays open until the tool has ended: at the end of its
	// input the tool's password reader spins. Without a password the tool reads nothing (no -i): no input.
	var stdin io.Reader
	var pw *os.File
	if p.Password {
		pr, w, err := os.Pipe()
		if err != nil {
			err := apierr.New(apierr.Internal, "the job cannot make a pipe")
			rep.End(nil, err)
			return err
		}
		defer pr.Close()
		pw = w
		defer pw.Close()
		data := append(append(make([]byte, 0, len(password)+1), password...), '\n')
		_, werr := pw.Write(data) // at most 256 bytes: the pipe buffer holds them until the tool reads
		clear(data)
		if werr != nil {
			err := apierr.New(apierr.Internal, "the job cannot pass the backup password")
			rep.End(nil, err)
			return err
		}
		stdin = pr
	}
	logs, wait, err := start(ctx, spec.Root, "idevicebackup2", args, stdin)
	if err != nil {
		err := apierr.New(apierr.ExecFailed, "idevicebackup2 cannot start: %v", err)
		rep.End(nil, err)
		return err
	}
	sc := newLineScanner(logs)
	var lastErr, reason string
	warned, ok := 0, false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if m := progressRe.FindStringSubmatch(line); m != nil {
			pct, _ := strconv.Atoi(m[1])
			rep.Progress(min(pct, 99), "restore to the device")
			continue
		}
		if line == "Restore Successful." {
			ok = true
			continue
		}
		if strings.HasPrefix(line, "Enter backup password") || strings.Trim(line, "*: ") == "" {
			continue // the tool's prompt, with one "*" per character: never in the log
		}
		if restoreErrorLine(line) {
			if r := restoreReason(line); r != "" && reason == "" {
				reason = r
			}
			if len(password) > 0 && strings.Contains(line, string(password)) {
				line = "ERROR: a line of the tool that held the backup password was removed"
			}
			// "Restore Failed (Error Code N)." follows the device's own "ErrorCode N: ..." line, which says more.
			if lastErr == "" || !strings.HasPrefix(line, "Restore Failed") {
				lastErr = line
			}
			if warned < maxWarn {
				rep.Warn(line)
			}
			warned++
		}
	}
	if sc.Err() != nil {
		_, _ = io.Copy(io.Discard, logs)
	}
	werr := wait()
	if pw != nil {
		_ = pw.Close()
	}
	if werr != nil || lastErr != "" || !ok {
		msg := lastErr
		if msg == "" {
			msg = "the restore did not finish"
		}
		err := apierr.New(apierr.ExecFailed, "%s", msg)
		rep.Fail(map[string]any{"udid": p.UDID, "version": p.Version, "reason": reason}, err)
		return err
	}
	rep.End(map[string]any{"udid": p.UDID, "version": p.Version, "rebooting": p.Reboot}, nil)
	return nil
}

// restoreErrorLine reports a line of idevicebackup2 that says the restore failed.
func restoreErrorLine(line string) bool {
	for _, p := range []string{"ERROR", "ErrorCode ", "Restore Failed", "Restore Aborted", "Aborting restore",
		"Operation Failed", "Could not read", "Could not start", "Could not perform", "No device found"} {
		if strings.HasPrefix(line, p) {
			return true
		}
	}
	return strings.Contains(line, "Received an error message from device") || strings.Contains(line, ": ERROR ")
}

// restoreReason classifies an error line: Find My on the device, a wrong or missing backup password, a locked
// device (lockdownd answers -17, LOCKDOWN_E_PASSWORD_PROTECTED, when the passcode was not entered). The device
// writes its own descriptions in English; an unknown one has no reason.
func restoreReason(line string) string {
	l := strings.ToLower(line)
	switch {
	case strings.Contains(l, "find my"):
		return "find_my"
	case strings.Contains(l, "password"):
		return "password"
	case strings.Contains(l, "error code -17"), strings.Contains(l, "passcode"), strings.Contains(l, "locked"):
		return "locked"
	}
	return ""
}
