// SPDX-License-Identifier: AGPL-3.0-only

package ios

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

const (
	restoreDS    = "tank/backup/ios/" + udid
	restoreClone = restoreDS + "/restore"
	version1     = "ananas-ios-20261123T101500Z"
	restorePW    = "Restore-Secret-63"
)

// restoreDeps answers the zfs commands of a restore of version1: the version exists, no clone is left, the clone
// is made and mounted below the device's folder.
func restoreDeps(t *testing.T) (Deps, *sysexec.Fake, *systemd) {
	t.Helper()
	d, _, sys := newDeps(t)
	z := sysexec.NewFake()
	z.On(restoreDS+"@"+version1+"\n", "zfs", "list", "-H", "-o", "name", "-t", "snapshot", restoreDS+"@"+version1)
	z.OnExit(1, "cannot open '"+restoreClone+"': dataset does not exist", "zfs", "list", "-H", "-o", "name,origin", "-t", "filesystem", restoreClone)
	z.On("", "zfs", "clone", "-o", "setuid=off", "-o", "devices=off", restoreDS+"@"+version1, restoreClone)
	z.On("", "zfs", "destroy", restoreClone)
	d.Sys.Exec = z
	d.Mounted = func(_ context.Context, ds string) (string, error) {
		if ds != restoreClone {
			return "", apierr.New(apierr.NotFound, "dataset does not exist")
		}
		return "/tank/backup/ios/" + udid + "/restore", nil
	}
	return d, z, sys
}

func zfsCalls(z *sysexec.Fake) []string {
	var out []string
	for _, c := range z.Calls() {
		out = append(out, c.String())
	}
	return out
}

func hasCall(z *sysexec.Fake, want string) bool {
	for _, c := range zfsCalls(z) {
		if c == want {
			return true
		}
	}
	return false
}

func TestRestoreStartClonesTheVersionAndRunsAJob(t *testing.T) {
	d, z, sys := restoreDeps(t)
	var prepared string
	d.Prepare = func(dir string, c fs.Cred) error {
		if c.UID != 994 {
			t.Fatalf("prepared for %+v", c)
		}
		prepared = dir
		return nil
	}
	res, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS,
		"version": version1, "settings": true, "skip_apps": true, "reboot": false}))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["clone"] != restoreClone {
		t.Fatalf("result %v", res)
	}
	if !hasCall(z, "zfs clone -o setuid=off -o devices=off "+restoreDS+"@"+version1+" "+restoreClone) {
		t.Fatalf("no clone of the version: %v", zfsCalls(z))
	}
	if prepared != "/tank/backup/ios/"+udid+"/restore" {
		t.Fatalf("prepared %q", prepared)
	}
	s := startedSpec(t, sys)
	if s.Kind != KindRestore || s.Dataset != restoreClone || s.Root != prepared || s.Account != ServiceUser || s.UID != 994 {
		t.Fatalf("spec %+v", s)
	}
	if got := string(s.Params); !strings.Contains(got, `"settings":true`) || !strings.Contains(got, `"skip_apps":true`) ||
		!strings.Contains(got, `"reboot":false`) || !strings.Contains(got, `"password":false`) || !strings.Contains(got, version1) {
		t.Fatalf("job parameters %s", got)
	}
	for _, a := range sys.started()[0] {
		if strings.Contains(a, "StandardInput") {
			t.Fatalf("a restore without a password got an input: %s", a)
		}
	}
	if len(sys.input()) != 0 {
		t.Fatal("an input was given")
	}
}

// The password of an encrypted backup reaches the job on its standard input, through the FIFO systemd opens,
// and nowhere else: not the zfs commands, the unit's arguments or environment, the saved specification, the
// result, or the job's parameters (they only say that a password is there).
func TestRestorePasswordOnlyOnTheJobsStandardInput(t *testing.T) {
	d, z, sys := restoreDeps(t)
	res, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS,
		"version": version1, "password": restorePW}))
	if err != nil {
		t.Fatal(err)
	}
	if in := sys.input(); len(in) != 1 || in[0] != restorePW+"\n" {
		t.Fatalf("job input %q", in)
	}
	s := startedSpec(t, sys)
	if !strings.Contains(string(s.Params), `"password":true`) {
		t.Fatalf("parameters %s", s.Params)
	}
	var everything []string
	everything = append(everything, zfsCalls(z)...)
	for _, u := range sys.started() {
		everything = append(everything, strings.Join(u, " "))
	}
	spec, _ := os.ReadFile(d.Jobs.Dir + "/" + s.ID + ".json")
	result, _ := json.Marshal(res)
	everything = append(everything, string(spec), string(s.Params), string(result))
	for _, x := range everything {
		if strings.Contains(x, restorePW) {
			t.Fatalf("the password is in %q", x)
		}
	}
	entries, err := os.ReadDir(d.Jobs.InDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("a file of the input outlived the start: %v %v", entries, err)
	}
}

func TestRestoreStartRejectsHostileInput(t *testing.T) {
	ok := map[string]any{"udid": udid, "dataset": restoreDS, "version": version1}
	with := func(k string, v any) map[string]any {
		p := map[string]any{}
		for a, b := range ok {
			p[a] = b
		}
		p[k] = v
		return p
	}
	bad := map[string]map[string]any{
		"udid with a path":              with("udid", "../"+udid),
		"udid with a semicolon":         with("udid", udid+";reboot"),
		"dataset of another device":     with("dataset", "tank/backup/ios/00008110-000000000000000A"),
		"dataset outside the NAS pools": with("dataset", "rpool/backup/ios/"+udid),
		"dataset with a dot dot":        with("dataset", "tank/backup/ios/../"+udid),
		"the clone as the dataset":      with("dataset", restoreClone),
		"version with a path":           with("version", "../"+version1),
		"version of another dataset":    with("version", "tank/backup/ios/00008110-000000000000000A@"+version1),
		"version with an at":            with("version", "x@"+version1),
		"version not of anaNAS":         with("version", "ananas-auto-20261123T101500Z"),
		"version with a newline":        with("version", version1+"\n"),
		"version with a dollar":         with("version", "ananas-ios-$(id)"),
		"version missing":               {"udid": udid, "dataset": restoreDS},
		"empty password":                with("password", ""),
		"password with UTF-8":           with("password", "pässword"),
		"password with a newline":       with("password", "a\nb"),
		"password with a tab":           with("password", "a\tb"),
		"password too long":             with("password", strings.Repeat("a", 256)),
		"password not a string":         with("password", 42),
		"reboot not a boolean":          with("reboot", "yes"),
	}
	for name, p := range bad {
		d, z, sys := restoreDeps(t)
		if _, err := d.restoreStart(context.Background(), raw(t, p)); code(err) != apierr.InvalidParams && code(err) != apierr.ForbiddenPool {
			t.Errorf("%s: %v", name, err)
		}
		if len(z.Calls()) != 0 || len(sys.started()) != 0 {
			t.Errorf("%s: something ran: %v", name, zfsCalls(z))
		}
	}
}

func TestRestoreStartOfAMissingVersion(t *testing.T) {
	d, z, sys := restoreDeps(t)
	z.OnExit(1, "cannot open 'x': dataset does not exist", "zfs", "list", "-H", "-o", "name", "-t", "snapshot", restoreDS+"@"+version1)
	if _, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS, "version": version1})); code(err) != apierr.NotFound {
		t.Fatalf("missing version: %v", err)
	}
	if hasCall(z, "zfs clone -o setuid=off -o devices=off "+restoreDS+"@"+version1+" "+restoreClone) || len(sys.started()) != 0 {
		t.Fatal("a missing version was cloned")
	}
}

// A clone left by an earlier restore is replaced; anything else at that name is never destroyed.
func TestRestoreStartReplacesOnlyItsOwnLeftoverClone(t *testing.T) {
	d, z, _ := restoreDeps(t)
	z.On(restoreClone+"\t"+restoreDS+"@ananas-ios-20261101T000000Z\n", "zfs", "list", "-H", "-o", "name,origin", "-t", "filesystem", restoreClone)
	if _, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS, "version": version1})); err != nil {
		t.Fatal(err)
	}
	calls := zfsCalls(z)
	di, ci := -1, -1
	for i, c := range calls {
		switch c {
		case "zfs destroy " + restoreClone:
			di = i
		case "zfs clone -o setuid=off -o devices=off " + restoreDS + "@" + version1 + " " + restoreClone:
			ci = i
		}
	}
	if di < 0 || ci < di {
		t.Fatalf("the leftover clone was not replaced: %v", calls)
	}

	for name, line := range map[string]string{
		"not a clone":               restoreClone + "\t-\n",
		"clone of another device":   restoreClone + "\ttank/backup/ios/00008110-000000000000000A@" + version1 + "\n",
		"clone of another snapshot": restoreClone + "\t" + restoreDS + "@ananas-auto-x\n",
	} {
		d, z, sys := restoreDeps(t)
		z.On(line, "zfs", "list", "-H", "-o", "name,origin", "-t", "filesystem", restoreClone)
		if _, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS, "version": version1})); code(err) != apierr.Busy {
			t.Errorf("%s: %v", name, err)
		}
		if hasCall(z, "zfs destroy "+restoreClone) || len(sys.started()) != 0 {
			t.Errorf("%s: destroyed or started: %v", name, zfsCalls(z))
		}
	}
}

// One job per device: a running backup (on the dataset) or restore (on the clone below it) refuses the restore
// before anything is cloned.
func TestRestoreStartRefusedWhileAJobOfTheDeviceRuns(t *testing.T) {
	for _, ds := range []string{restoreDS, restoreClone} {
		d, z, _ := restoreDeps(t)
		if _, err := d.Jobs.Start(context.Background(), jobs.Spec{Kind: Kind, Dataset: ds, Account: ServiceUser, UID: 994, GID: 994, Groups: []int{994}, Root: "/x"}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS, "version": version1})); code(err) != apierr.Busy {
			t.Fatalf("%s running: %v", ds, err)
		}
		if len(z.Calls()) != 0 {
			t.Fatalf("zfs ran: %v", zfsCalls(z))
		}
	}
	// And a backup is refused while a restore runs: the clone is below the device's dataset.
	d, _, _ := restoreDeps(t)
	clone := d.Mounted
	d.Mounted = func(ctx context.Context, ds string) (string, error) {
		if ds == restoreDS {
			return "/tank/backup/ios/" + udid, nil
		}
		return clone(ctx, ds)
	}
	if _, err := d.restoreStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS, "version": version1})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.backupStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": restoreDS})); code(err) != apierr.Busy {
		t.Fatalf("a backup during a restore: %v", err)
	}
}

// A clone that cannot be used is destroyed again: unmounted, not preparable, or a job that does not start.
func TestRestoreStartDestroysTheCloneOnFailure(t *testing.T) {
	cases := map[string]func(*Deps){
		"not mounted": func(d *Deps) {
			d.Mounted = func(context.Context, string) (string, error) { return "", apierr.New(apierr.Busy, "not mounted") }
		},
		"not preparable": func(d *Deps) { d.Prepare = func(string, fs.Cred) error { return errors.New("symbolic link") } },
		"job input not taken": func(d *Deps) {
			d.Jobs.Sys.Exec = quietSystemd{}
			d.Jobs.InTimeout = 100 * time.Millisecond
		},
	}
	for name, change := range cases {
		d, z, _ := restoreDeps(t)
		change(&d)
		p := map[string]any{"udid": udid, "dataset": restoreDS, "version": version1}
		if name == "job input not taken" {
			p["password"] = restorePW
		}
		_, err := d.restoreStart(context.Background(), raw(t, p))
		if err == nil {
			t.Fatalf("%s: started", name)
		}
		if strings.Contains(err.Error(), restorePW) {
			t.Fatalf("%s: the error holds the password", name)
		}
		if !hasCall(z, "zfs destroy "+restoreClone) {
			t.Errorf("%s: the clone stayed: %v", name, zfsCalls(z))
		}
	}
}

// ---- the restore job ----

// startInput is an InputStarter whose tool prints lines and ends with exit; it records its arguments and, when
// it has an input, the first line of it and whether the input was still open after that line.
type startInput struct {
	lines    []string
	exit     error
	args     []string
	read     string
	stayOpen bool
}

func (s *startInput) start(_ context.Context, dir, tool string, args []string, stdin io.Reader) (io.Reader, func() error, error) {
	s.args = append([]string{tool, dir}, args...)
	if f, ok := stdin.(*os.File); ok {
		var line []byte
		b := make([]byte, 1)
		for {
			if n, err := f.Read(b); n == 0 || err != nil || b[0] == '\n' {
				break
			}
			line = append(line, b[0])
		}
		s.read = string(line)
		_ = f.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := f.Read(b)
		s.stayOpen = errors.Is(err, os.ErrDeadlineExceeded)
	} else if stdin != nil {
		s.read = "(not a pipe)"
	}
	return strings.NewReader(strings.Join(s.lines, "\n") + "\n"), func() error { return s.exit }, nil
}

func restoreEnv(t *testing.T, p restoreJob) string {
	data, _ := json.Marshal(p)
	return jobEnv(t, jobs.Spec{Kind: KindRestore, Dataset: restoreClone, Root: "/tank/backup/ios/" + udid + "/restore", Params: data})
}

func TestRestoreJobArgumentsByOption(t *testing.T) {
	cases := []struct {
		p    restoreJob
		want string
	}{
		{restoreJob{UDID: udid, Version: version1, Reboot: true}, "-u " + udid + " restore"},
		{restoreJob{UDID: udid, Version: version1, System: true, Settings: true, Remove: true, SkipApps: true},
			"-u " + udid + " restore --system --settings --remove --skip-apps --no-reboot"},
	}
	for _, c := range cases {
		s := &startInput{lines: []string{"Restore Successful."}}
		var buf bytes.Buffer
		if err := RunRestoreJob(context.Background(), restoreEnv(t, c.p), nil, &buf, s.start); err != nil {
			t.Fatal(err)
		}
		want := "idevicebackup2 /tank/backup/ios/" + udid + "/restore " + c.want + " /tank/backup/ios/" + udid + "/restore"
		if got := strings.Join(s.args, " "); got != want {
			t.Fatalf("arguments %q, want %q", got, want)
		}
		if s.read != "" {
			t.Fatal("a restore without a password got an input")
		}
		if last := lastLine(t, buf.String()); !last.OK {
			t.Fatalf("end %+v", last)
		}
	}
}

// With a password the tool runs with -i and reads it from a pipe that stays open until it has ended (at the end
// of its input its reader would spin); the password never reaches the arguments or the log.
func TestRestoreJobGivesThePasswordOnAnOpenPipe(t *testing.T) {
	s := &startInput{lines: []string{"Enter backup password: *****************", "\r[=====     ]  50%", "The device should reboot now.", "Restore Successful."}}
	var buf bytes.Buffer
	if err := RunRestoreJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1, Reboot: true, Password: true}),
		strings.NewReader(restorePW+"\n"), &buf, s.start); err != nil {
		t.Fatal(err)
	}
	if s.args[2] != "-i" {
		t.Fatalf("no interactive mode: %v", s.args)
	}
	if s.read != restorePW || !s.stayOpen {
		t.Fatalf("the tool read %q, input open after it: %v", s.read, s.stayOpen)
	}
	if strings.Contains(strings.Join(s.args, " "), restorePW) || strings.Contains(buf.String(), restorePW) || strings.Contains(buf.String(), "Enter backup") {
		t.Fatalf("the password or its prompt leaked: %v %s", s.args, buf.String())
	}
}

func TestRestoreJobRefusesABadInput(t *testing.T) {
	for name, in := range map[string]io.Reader{
		"none":         nil,
		"empty":        strings.NewReader(""),
		"no newline":   strings.NewReader(restorePW),
		"two lines":    strings.NewReader(restorePW + "\nx\n"),
		"not ASCII":    strings.NewReader("pässword\n"),
		"too long":     strings.NewReader(strings.Repeat("a", 300) + "\n"),
		"control byte": strings.NewReader("a\x01b\n"),
	} {
		s := &startInput{lines: []string{"Restore Successful."}}
		var buf bytes.Buffer
		err := RunRestoreJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1, Password: true}), in, &buf, s.start)
		if code(err) != apierr.InvalidParams || s.args != nil {
			t.Errorf("%s: %v, tool %v", name, err, s.args)
		}
	}
}

func TestRestoreJobFailuresAndTheirReasons(t *testing.T) {
	cases := map[string]struct {
		lines  []string
		exit   error
		reason string
	}{
		"find my":         {[]string{"ErrorCode 211: Find My iPhone must be turned off before restoring", "Restore Failed (Error Code 211)."}, errors.New("exit 211"), "find_my"},
		"wrong password":  {[]string{"ErrorCode 207: Invalid backup password", "Restore Failed (Error Code 207)."}, errors.New("exit 207"), "password"},
		"no password":     {[]string{"ERROR: a backup password is required to restore an encrypted backup. Cannot continue."}, errors.New("exit 255"), "password"},
		"locked":          {[]string{"ERROR: Could not connect to lockdownd, error code -17"}, errors.New("exit 255"), "locked"},
		"not finished":    {[]string{"ERROR: Cannot ensure we restore from a successful backup. Aborting.", "Operation Failed."}, nil, ""},
		"no success line": {[]string{"Restore Failed (Error Code 0)."}, nil, ""},
		"silent":          {nil, nil, ""},
		"aborted":         {[]string{"Restore Aborted."}, nil, ""},
		"refused":         {[]string{"ERROR: Could not start restore process: device refused to start the restore process."}, nil, ""},
	}
	for name, c := range cases {
		s := &startInput{lines: c.lines, exit: c.exit}
		var buf bytes.Buffer
		err := RunRestoreJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1, Reboot: true}), nil, &buf, s.start)
		if code(err) != apierr.ExecFailed {
			t.Errorf("%s: %v", name, err)
			continue
		}
		last := lastLine(t, buf.String())
		if last.OK || last.Error == nil || !strings.Contains(string(last.Result), `"reason":"`+c.reason+`"`) {
			t.Errorf("%s: end %+v result %s", name, last, last.Result)
		}
		if name == "find my" && !strings.HasPrefix(last.Error.Message, "ErrorCode 211") {
			t.Errorf("the device's own line is the message: %q", last.Error.Message)
		}
	}
}

// An error line that holds the password (a device or a tool that echoes it) is replaced before the log; a
// success line is never mistaken for it, even with a password that is a word of it.
func TestRestoreJobScrubsThePassword(t *testing.T) {
	s := &startInput{lines: []string{"ErrorCode 207: bad password " + restorePW, "Restore Failed (Error Code 207)."}, exit: errors.New("exit")}
	var buf bytes.Buffer
	err := RunRestoreJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1, Password: true}),
		strings.NewReader(restorePW+"\n"), &buf, s.start)
	if err == nil || strings.Contains(err.Error(), restorePW) || strings.Contains(buf.String(), restorePW) {
		t.Fatalf("the password leaked: %v %s", err, buf.String())
	}
	if !strings.Contains(string(lastLine(t, buf.String()).Result), `"reason":"password"`) {
		t.Fatalf("reason lost: %s", buf.String())
	}
	s = &startInput{lines: []string{"Restore Successful."}}
	buf.Reset()
	if err := RunRestoreJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1, Password: true}),
		strings.NewReader("Restore\n"), &buf, s.start); err != nil {
		t.Fatalf("a password that is a word of the success line: %v", err)
	}
}

func TestRestoreJobRefusesAnotherKind(t *testing.T) {
	data, _ := json.Marshal(restoreJob{UDID: udid, Version: version1})
	s := &startInput{}
	var buf bytes.Buffer
	if err := RunRestoreJob(context.Background(), jobEnv(t, jobs.Spec{Kind: Kind, Root: "/x", Params: data}), nil, &buf, s.start); code(err) != apierr.InvalidParams || s.args != nil {
		t.Fatalf("a backup spec ran as a restore: %v", err)
	}
	data, _ = json.Marshal(restoreJob{UDID: udid, Version: "../x"})
	if err := RunRestoreJob(context.Background(), jobEnv(t, jobs.Spec{Kind: KindRestore, Root: "/x", Params: data}), nil, &buf, s.start); code(err) != apierr.InvalidParams || s.args != nil {
		t.Fatalf("a hostile version ran: %v", err)
	}
	// And the backup job body refuses a restore.
	var seen []string
	if err := RunJob(context.Background(), restoreEnv(t, restoreJob{UDID: udid, Version: version1}), &buf, startFake(nil, nil, &seen)); code(err) != apierr.InvalidParams || seen != nil {
		t.Fatalf("a restore spec ran as a backup: %v", err)
	}
}

// quietSystemd starts units that never open their input.
type quietSystemd struct{}

func (quietSystemd) Run(_ context.Context, name string, args ...string) (sysexec.Result, error) {
	if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
		return sysexec.Result{Stdout: []byte("active\n")}, nil
	}
	return sysexec.Result{}, nil
}
