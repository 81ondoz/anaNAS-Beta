// SPDX-License-Identifier: AGPL-3.0-only

package ios

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

const udid = "00008110-001A2B3C4D5E6F70"

// fakeTools answers the tools by their argument lists and records every call with its standard input.
type fakeTools struct {
	mu      sync.Mutex
	replies map[string]Output
	calls   []fakeCall
	err     error
}

type fakeCall struct {
	tool  string
	args  []string
	stdin string
	cred  fs.Cred
}

func (f *fakeTools) reply(key string, out Output) { f.replies[key] = out }

func (f *fakeTools) run(_ context.Context, cred fs.Cred, tool string, stdin []byte, args ...string) (Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{tool: tool, args: args, stdin: string(stdin), cred: cred})
	if f.err != nil {
		return Output{}, f.err
	}
	key := tool + " " + strings.Join(args, " ")
	if out, ok := f.replies[key]; ok {
		return out, nil
	}
	return Output{ExitCode: 1, Stderr: "unexpected call: " + key}, nil
}

// systemd records the units started by the job manager; every unit stays active. Like the service manager, it
// opens the FIFO of a unit with StandardInput=file: and keeps what the unit would read on its standard input.
type systemd struct {
	mu     sync.Mutex
	units  [][]string
	inputs []string
	wg     sync.WaitGroup
}

func (s *systemd) input() []string {
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.inputs...)
}

func (s *systemd) Run(_ context.Context, name string, args ...string) (sysexec.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "systemd-run" {
		s.units = append(s.units, args)
		for _, a := range args {
			if path, ok := strings.CutPrefix(a, "--property=StandardInput=file:"); ok {
				s.wg.Add(1)
				go func() {
					defer s.wg.Done()
					if data, err := os.ReadFile(path); err == nil {
						s.mu.Lock()
						s.inputs = append(s.inputs, string(data))
						s.mu.Unlock()
					}
				}()
			}
		}
	}
	if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
		return sysexec.Result{Stdout: []byte("active\n")}, nil
	}
	return sysexec.Result{}, nil
}

func (s *systemd) started() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.units
}

var passwd = fstest.MapFS{
	"etc/passwd": {Data: []byte("root:x:0:0::/root:/bin/bash\nananas-svc:x:994:994::/nonexistent:/usr/sbin/nologin\n")},
	"etc/group":  {Data: []byte("ananas-svc:x:994:\nusbmux:x:140:ananas-svc\nother:x:150:alice\n")},
}

func newDeps(t *testing.T) (Deps, *fakeTools, *systemd) {
	t.Helper()
	tools := &fakeTools{replies: map[string]Output{
		"idevicebackup2 -v": {Stdout: "idevicebackup2 1.4.0\n"},
	}}
	sys := &systemd{}
	dir := t.TempDir()
	jm := &jobs.Manager{Sys: sysexec.System{Exec: sys, Files: passwd}, Dir: dir + "/spec", LogDir: dir + "/log",
		InDir: dir + "/in", Exe: "/opt/ananas/bin/ananas-agent", Now: time.Now, InTimeout: 5 * time.Second}
	d := Deps{
		Sys:   sysexec.System{Exec: sysexec.NewFake(), Files: passwd},
		Pools: validate.NewPools("tank"),
		Jobs:  jm,
		Bin:   "/opt/ananas/ios/bin",
		Run:   tools.run,
		Mounted: func(context.Context, string) (string, error) {
			return "/tank/backup/ios/" + udid, nil
		},
		Prepare:    func(string, fs.Cred) error { return nil },
		Now:        time.Now,
		MuxRunning: func() bool { return true },
	}
	return d, tools, sys
}

// usbmuxd runs only while an Apple device is plugged in (its udev rule starts it): without its socket idevice_id
// fails, and the list is empty with no error; with the socket the same failure is an error.
func TestDevicesListWithoutUsbmuxdIsEmpty(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevice_id -l", Output{ExitCode: 255, Stderr: "ERROR: Unable to retrieve device list!\n"})
	d.MuxRunning = func() bool { return false }
	res, err := d.devicesList(context.Background(), raw(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	out := res.(map[string]any)
	if out["tools_version"] != "1.4.0" || len(out["devices"].([]Device)) != 0 {
		t.Fatalf("unexpected result %+v", out)
	}
	d.MuxRunning = func() bool { return true }
	if _, err := d.devicesList(context.Background(), raw(t, map[string]any{})); code(err) != apierr.ExecFailed {
		t.Fatalf("a failure with usbmuxd running was hidden: %v", err)
	}
}

func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func code(err error) string {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// ---- devices and pairing ----

func TestDevicesListParsesDevicesAndPairing(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevice_id -l", Output{Stdout: udid + "\n"})
	tools.reply("ideviceinfo -s -u "+udid+" -k DeviceName", Output{Stdout: "redacted's iPhone\n"})
	tools.reply("ideviceinfo -s -u "+udid+" -k ProductType", Output{Stdout: "iPhone17,1\n"})
	tools.reply("ideviceinfo -s -u "+udid+" -k ProductVersion", Output{Stdout: "26.0.1\n"})
	tools.reply("idevicepair -u "+udid+" validate", Output{})
	res, err := d.devicesList(context.Background(), raw(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	out := res.(map[string]any)
	devices := out["devices"].([]Device)
	if out["tools_version"] != "1.4.0" || len(devices) != 1 {
		t.Fatalf("unexpected result %+v", out)
	}
	if got := devices[0]; got.Name != "redacted's iPhone" || got.Model != "iPhone17,1" || got.IOSVer != "26.0.1" || !got.Paired {
		t.Fatalf("device %+v", got)
	}
	for _, c := range tools.calls {
		if c.cred.UID != 994 || c.cred.GID != 994 {
			t.Fatalf("%s ran as %+v, not the service user", c.tool, c.cred)
		}
	}
}

func TestDevicesListIgnoresHostileToolOutput(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevice_id -l", Output{Stdout: "; rm -rf /\n$(reboot)\n" + udid + "\nnot-a-udid\n"})
	tools.reply("ideviceinfo -s -u "+udid+" -k DeviceName", Output{Stdout: "name\x1b[2J\n"})
	res, err := d.devicesList(context.Background(), raw(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	devices := res.(map[string]any)["devices"].([]Device)
	if len(devices) != 1 || devices[0].UDID != udid || devices[0].Name != "" {
		t.Fatalf("hostile output was accepted: %+v", devices)
	}
}

// ideviceinfo without -s pairs with a device that does not trust the host (lockdownd_client_new_with_handshake):
// listing must never show the trust dialog on a phone that was plugged in only to charge.
func TestDevicesListNeverStartsPairing(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevice_id -l", Output{Stdout: udid + "\n"})
	tools.reply("idevicepair -u "+udid+" validate", Output{ExitCode: 1, Stdout: "ERROR: Device " + udid + " is not paired with this host\n"})
	res, err := d.devicesList(context.Background(), raw(t, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if devices := res.(map[string]any)["devices"].([]Device); len(devices) != 1 || devices[0].Paired {
		t.Fatalf("devices %+v", devices)
	}
	for _, c := range tools.calls {
		args := strings.Join(c.args, " ")
		if c.tool == "ideviceinfo" && (len(c.args) == 0 || c.args[0] != "-s") {
			t.Fatalf("ideviceinfo without the simple connection: %s", args)
		}
		if c.tool == "idevicepair" && !strings.HasSuffix(args, " validate") {
			t.Fatalf("listing ran idevicepair %s", args)
		}
	}
}

func TestDevicesListRefusesOldTools(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -v", Output{Stdout: "idevicebackup2 1.3.0\n"})
	if _, err := d.devicesList(context.Background(), raw(t, map[string]any{})); code(err) != apierr.NotInstalled {
		t.Fatalf("1.3.0 accepted: %v", err)
	}
}

func TestMissingToolsAreNotInstalled(t *testing.T) {
	d, _, _ := newDeps(t)
	d.Run = RunTool(t.TempDir()) // an empty directory: no tool
	if _, err := d.devicesList(context.Background(), raw(t, map[string]any{})); code(err) != apierr.NotInstalled {
		t.Fatalf("missing tools: %v", err)
	}
}

func TestPairStartStates(t *testing.T) {
	cases := []struct {
		name  string
		out   Output
		state string
		fail  string
	}{
		{"paired", Output{}, "paired", ""},
		{"pending dialog", Output{ExitCode: 1, Stdout: "Please accept the trust dialog on the screen of your device."}, "pending", ""},
		{"denied", Output{ExitCode: 1, Stderr: "User denied the trust dialog"}, "denied", ""},
		{"unknown failure", Output{ExitCode: 1, Stderr: "ERROR: something else"}, "", apierr.ExecFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, tools, _ := newDeps(t)
			tools.reply("idevicepair -u "+udid+" pair", c.out)
			res, err := d.pairStart(context.Background(), raw(t, map[string]any{"udid": udid}))
			if c.fail != "" {
				if code(err) != c.fail {
					t.Fatalf("want %s, got %v", c.fail, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := res.(map[string]any)["state"]; got != c.state {
				t.Fatalf("state %v, want %s", got, c.state)
			}
		})
	}
}

func TestPairStatus(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicepair -u "+udid+" validate", Output{ExitCode: 1, Stderr: "not paired"})
	res, err := d.pairStatus(context.Background(), raw(t, map[string]any{"udid": udid}))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["paired"] != false {
		t.Fatalf("not paired reported as paired: %+v", res)
	}
}

// ---- backup job ----

// startedSpec returns the job specification the last transient unit was started with.
func startedSpec(t *testing.T, sys *systemd) jobs.Spec {
	t.Helper()
	units := sys.started()
	if len(units) == 0 {
		t.Fatal("no unit started")
	}
	var env string
	for _, a := range units[len(units)-1] {
		if strings.HasPrefix(a, "--setenv="+jobs.EnvSpec+"=") {
			env = strings.TrimPrefix(a, "--setenv="+jobs.EnvSpec+"=")
		}
	}
	data, err := base64.StdEncoding.DecodeString(env)
	if err != nil {
		t.Fatal(err)
	}
	var s jobs.Spec
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBackupStartRunsAJobAsTheServiceUser(t *testing.T) {
	for _, full := range []bool{false, true} {
		d, _, sys := newDeps(t)
		ds := "tank/backup/ios/" + udid
		res, err := d.backupStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": ds, "full": full}))
		if err != nil {
			t.Fatal(err)
		}
		want := "incremental"
		if full {
			want = "full"
		}
		if res.(map[string]any)["mode"] != want {
			t.Fatalf("mode %v, want %s", res.(map[string]any)["mode"], want)
		}
		s := startedSpec(t, sys)
		if s.Kind != Kind || s.Dataset != ds || s.Account != ServiceUser || s.UID != 994 || s.Root != "/tank/backup/ios/"+udid {
			t.Fatalf("spec %+v", s)
		}
		units := sys.started()
		args := strings.Join(units[len(units)-1], " ")
		if !strings.Contains(args, "--uid=994") || !strings.Contains(args, "--gid=994") || strings.Contains(args, "--uid=0") {
			t.Fatalf("the unit is not the service user: %s", args)
		}
		if !containsName(units[len(units)-1], "--property=SupplementaryGroups=994 140") {
			t.Fatalf("the groups of the service user (its own and usbmux, not other) are not exactly the unit's: %s", args)
		}
	}
}

func TestBackupStartRejectsHostileInput(t *testing.T) {
	d, _, _ := newDeps(t)
	ok := "tank/backup/ios/" + udid
	bad := map[string]map[string]any{
		"udid with a path":          {"udid": "../" + udid, "dataset": ok},
		"udid with a semicolon":     {"udid": udid + ";reboot", "dataset": ok},
		"short udid":                {"udid": "0000811", "dataset": ok},
		"dataset of another device": {"udid": udid, "dataset": "tank/backup/ios/00008110-000000000000000A"},
		"dataset outside NAS pools": {"udid": udid, "dataset": "rpool/backup/ios/" + udid},
		"dataset with a dot dot":    {"udid": udid, "dataset": "tank/backup/ios/../" + udid},
		"dataset without device":    {"udid": udid, "dataset": "tank/backup"},
		"dataset as a path":         {"udid": udid, "dataset": "/tank/backup/ios/" + udid},
		"dataset with a dollar":     {"udid": udid, "dataset": "tank/backup/ios/$(id)"},
	}
	for name, p := range bad {
		if _, err := d.backupStart(context.Background(), raw(t, p)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestPairStatusChecksTheToolVersion(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -v", Output{Stdout: "idevicebackup2 1.3.0\n"})
	if _, err := d.pairStatus(context.Background(), raw(t, map[string]any{"udid": udid})); code(err) != apierr.NotInstalled {
		t.Fatalf("1.3.0 accepted: %v", err)
	}
}

// A dataset made by zfs.dataset.create is root's: the job, which runs as the service user, could not write it.
func TestBackupStartGivesTheDatasetToTheServiceUserFirst(t *testing.T) {
	d, _, sys := newDeps(t)
	var dir string
	var cred fs.Cred
	d.Prepare = func(p string, c fs.Cred) error {
		if len(sys.started()) != 0 {
			t.Fatal("the job started before its folder was prepared")
		}
		dir, cred = p, c
		return nil
	}
	if _, err := d.backupStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": "tank/backup/ios/" + udid})); err != nil {
		t.Fatal(err)
	}
	if dir != "/tank/backup/ios/"+udid || cred.UID != 994 || cred.GID != 994 {
		t.Fatalf("prepared %q for %+v", dir, cred)
	}

	d, _, sys = newDeps(t)
	d.Prepare = func(string, fs.Cred) error { return errors.New("too many levels of symbolic links") }
	if _, err := d.backupStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": "tank/backup/ios/" + udid})); code(err) != apierr.Internal {
		t.Fatalf("a folder that cannot be prepared: %v", err)
	}
	if len(sys.started()) != 0 {
		t.Fatal("a job started on a folder that was not prepared")
	}
}

func TestBackupStartRefusesAnUnmountedDataset(t *testing.T) {
	d, _, _ := newDeps(t)
	d.Mounted = func(context.Context, string) (string, error) {
		return "", apierr.New(apierr.Busy, "the dataset is not mounted")
	}
	if _, err := d.backupStart(context.Background(), raw(t, map[string]any{"udid": udid, "dataset": "tank/backup/ios/" + udid})); code(err) != apierr.Busy {
		t.Fatalf("unmounted dataset: %v", err)
	}
}

// ---- encryption ----

const secret = "Correct-Horse-42"

func TestEncryptionOnSendsThePasswordOnStandardInputOnly(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -i -u "+udid+" encryption on", Output{})
	res, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": true, "password": secret}))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["enabled"] != true {
		t.Fatalf("result %+v", res)
	}
	c := tools.calls[len(tools.calls)-1]
	if c.stdin != secret+"\n"+secret+"\n" {
		t.Fatalf("stdin %q: the tool asks for the password twice", c.stdin)
	}
	assertNoSecret(t, c.args)
}

func TestEncryptionOffSendsTheCurrentPassword(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -i -u "+udid+" encryption off", Output{})
	if _, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": false, "password": secret})); err != nil {
		t.Fatal(err)
	}
	c := tools.calls[len(tools.calls)-1]
	if c.stdin != secret+"\n" {
		t.Fatalf("stdin %q", c.stdin)
	}
	assertNoSecret(t, c.args)
}

func TestEncryptionErrorsNeverEchoThePassword(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -i -u "+udid+" encryption on", Output{ExitCode: 1, Stdout: "ERROR: " + secret + " rejected\n"})
	_, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": true, "password": secret}))
	if code(err) != apierr.ExecFailed || strings.Contains(err.Error(), secret) {
		t.Fatalf("error %v", err)
	}
}

func TestEncryptionRejectsHostilePasswords(t *testing.T) {
	d, tools, _ := newDeps(t)
	bad := []string{"", "two\nlines", "cr\rhere", "tab\there", "nul\x00byte", "bell\x07", "esc\x1b[2J", strings.Repeat("x", 256), "del\x7f",
		// idevicebackup2 keeps only the bytes isprint accepts in the C locale: these would reach the device shortened.
		"pässword", "café-42", " nbsp", "パスワード", "emoji😀", strings.Repeat("é", 100)}
	for _, pw := range bad {
		_, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": true, "password": pw}))
		if code(err) != apierr.InvalidParams {
			t.Errorf("password %q accepted: %v", pw, err)
		}
		if err != nil && strings.Contains(err.Error(), pw) && pw != "" {
			t.Errorf("the error repeats the password %q", pw)
		}
	}
	if _, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": "bad", "enabled": true, "password": secret})); code(err) != apierr.InvalidParams {
		t.Fatalf("bad udid: %v", err)
	}
	if calls := tools.calls; len(calls) != 0 {
		t.Fatalf("a tool ran for a refused request: %+v", calls)
	}
}

func TestEncryptionAcceptsEveryPrintableASCIICharacter(t *testing.T) {
	var all strings.Builder
	for c := byte(0x20); c <= 0x7e; c++ {
		all.WriteByte(c)
	}
	for _, pw := range []string{all.String(), " leading and trailing ", strings.Repeat("x", 255), "a"} {
		d, tools, _ := newDeps(t)
		tools.reply("idevicebackup2 -i -u "+udid+" encryption off", Output{})
		if _, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": false, "password": pw})); err != nil {
			t.Fatalf("password %q refused: %v", pw, err)
		}
		if c := tools.calls[len(tools.calls)-1]; c.stdin != pw+"\n" {
			t.Fatalf("stdin %q, want the password unchanged and one newline", c.stdin)
		}
	}
}

// Without -i, idevicebackup2 1.4.0 never reads standard input: it stops with "Can't get password input in
// non-interactive mode" (tools/idevicebackup2.c), so the password must go with the interactive flag.
func TestEncryptionRunsTheToolInInteractiveMode(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		d, tools, _ := newDeps(t)
		action := map[bool]string{true: "on", false: "off"}[enabled]
		tools.reply("idevicebackup2 -i -u "+udid+" encryption "+action, Output{})
		if _, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": enabled, "password": secret})); err != nil {
			t.Fatal(err)
		}
		c := tools.calls[len(tools.calls)-1]
		if want := []string{"-i", "-u", udid, "encryption", action}; strings.Join(c.args, " ") != strings.Join(want, " ") {
			t.Fatalf("arguments %v, want %v", c.args, want)
		}
		if c.cred.UID != 994 || c.cred.GID != 994 {
			t.Fatalf("the tool ran as %+v", c.cred)
		}
	}
}

func TestEncryptionChecksTheToolVersion(t *testing.T) {
	d, tools, _ := newDeps(t)
	tools.reply("idevicebackup2 -v", Output{Stdout: "idevicebackup2 1.3.0\n"})
	if _, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": true, "password": secret})); code(err) != apierr.NotInstalled {
		t.Fatalf("1.3.0 accepted: %v", err)
	}
	for _, c := range tools.calls {
		if c.stdin != "" {
			t.Fatalf("the password reached a tool of the wrong version: %v", c.args)
		}
	}
}

// The prompts of interactive mode go to standard error with one "*" per character: they tell the password's
// length and must never become the error; a line is checked whole before it is cut to 300 bytes.
func TestEncryptionErrorsSkipPromptsAndCutLines(t *testing.T) {
	prompts := "Enter new backup password: ****************\nEnter new backup password (repeat): ****************\n"
	cases := map[string]struct {
		out  Output
		want string
	}{
		"prompts only": {Output{ExitCode: 255, Stderr: prompts}, "the device did not change its backup encryption"},
		"error after a notice": {Output{ExitCode: 255, Stdout: "Please confirm enabling the backup encryption by entering the passcode on the device.\nErrorCode 207: Wrong passcode\nCould not enable backup encryption.\n", Stderr: prompts},
			"ErrorCode 207: Wrong passcode"},
		"already enabled":     {Output{ExitCode: 255, Stdout: "ERROR: Backup encryption is already enabled. Aborting.\n"}, "ERROR: Backup encryption is already enabled. Aborting."},
		"password at the cut": {Output{ExitCode: 255, Stdout: "ERROR: " + strings.Repeat("x", 290) + secret + "\n"}, "the device did not change its backup encryption"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d, tools, _ := newDeps(t)
			tools.reply("idevicebackup2 -i -u "+udid+" encryption on", c.out)
			_, err := d.encryption(context.Background(), raw(t, map[string]any{"udid": udid, "enabled": true, "password": secret}))
			var ae *apierr.Error
			if !errors.As(err, &ae) || ae.Code != apierr.ExecFailed || ae.Message != c.want {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			for i := 4; i <= len(secret); i++ {
				if strings.Contains(err.Error(), secret[:i]) {
					t.Fatalf("the error holds part of the password: %v", err)
				}
			}
			if strings.Contains(err.Error(), "*") {
				t.Fatalf("the error holds a prompt: %v", err)
			}
		})
	}
}

func assertNoSecret(t *testing.T, args []string) {
	t.Helper()
	for _, a := range args {
		if strings.Contains(a, secret) {
			t.Fatalf("the password is on the command line: %v", args)
		}
	}
}

func TestPasswordIsNeverRunOnTheHostEnvironment(t *testing.T) {
	for _, kv := range clean {
		if strings.Contains(kv, "PASSWORD") || strings.Contains(kv, "/root") {
			t.Fatalf("clean environment carries %q", kv)
		}
	}
}

// ---- the job process ----

func jobEnv(t *testing.T, s jobs.Spec) string {
	t.Helper()
	s.ID = "0123456789abcdef01234567"
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(data)
}

// startFake returns a Starter whose tool prints lines and ends with exit.
func startFake(lines []string, exit error, seen *[]string) Starter {
	return func(_ context.Context, dir, tool string, args []string) (io.Reader, func() error, error) {
		*seen = append([]string{tool, dir}, args...)
		return strings.NewReader(strings.Join(lines, "\n") + "\n"), func() error { return exit }, nil
	}
}

func jobSpec(params any) jobs.Spec {
	data, _ := json.Marshal(params)
	return jobs.Spec{Kind: Kind, Dataset: "tank/backup/ios/" + udid, Root: "/tank/backup/ios/" + udid, Params: data}
}

func TestRunJobFullBackupArgumentsAndResult(t *testing.T) {
	var buf bytes.Buffer
	var seen []string
	lines := []string{"Starting backup", "\r[=====   ]  42%", "Received 12 files from device.", "\r[==========] 100%", "Backup Successful."}
	err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid, Full: true})), &buf,
		startFake(lines, nil, &seen))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"idevicebackup2", "/tank/backup/ios/" + udid, "-u", udid, "backup", "--full", "/tank/backup/ios/" + udid}
	if strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Fatalf("arguments %v, want %v", seen, want)
	}
	last := lastLine(t, buf.String())
	if !last.End || !last.OK || !strings.Contains(string(last.Result), `"mode":"full"`) || !strings.Contains(string(last.Result), `"files":12`) {
		t.Fatalf("end line %+v", last)
	}
}

func TestRunJobIncrementalHasNoFullFlag(t *testing.T) {
	var buf bytes.Buffer
	var seen []string
	if err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf, startFake([]string{"Backup Successful."}, nil, &seen)); err != nil {
		t.Fatal(err)
	}
	for _, a := range seen {
		if a == "--full" {
			t.Fatalf("an incremental run forced a full backup: %v", seen)
		}
	}
}

// idevicebackup2 exits 0 after "Backup Failed (Error Code 0)." when the device's snapshot is not finished: only
// its "Backup Successful." makes a version the backend may snapshot.
func TestRunJobNeedsTheSuccessLine(t *testing.T) {
	cases := map[string][]string{
		"no output":           nil,
		"backup failed":       {"Received 3 files from device.", "Backup Failed (Error Code 0)."},
		"aborted":             {"Backup Aborted."},
		"error code":          {"ErrorCode 105: Insufficient free disk space", "Backup Successful."},
		"error after success": {"Backup Successful.", "ERROR: Could not receive from mobilebackup2 (-1)"},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			var seen []string
			err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf, startFake(lines, nil, &seen))
			if code(err) != apierr.ExecFailed {
				t.Fatalf("a failed backup succeeded: %v", err)
			}
			if last := lastLine(t, buf.String()); last.OK || last.Error == nil {
				t.Fatalf("end line %+v", last)
			}
		})
	}
}

// The error of a failed backup is the line that says why, not the tool's closing "Backup Failed (Error Code N).".
func TestRunJobErrorIsTheCauseNotTheSummary(t *testing.T) {
	cases := map[string]struct {
		lines []string
		want  string
	}{
		"cause then summary": {[]string{"ERROR: Could not receive from mobilebackup2 (-1)", "Backup Failed (Error Code 1)."}, "ERROR: Could not receive from mobilebackup2 (-1)"},
		"device code":        {[]string{"ErrorCode 105: Insufficient free disk space", "Backup Failed (Error Code 105)."}, "ErrorCode 105: Insufficient free disk space"},
		"summary only":       {[]string{"Received 3 files from device.", "Backup Failed (Error Code 0)."}, "Backup Failed (Error Code 0)."},
		"aborted only":       {[]string{"Backup Aborted."}, "Backup Aborted."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			var seen []string
			err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf, startFake(c.lines, nil, &seen))
			if code(err) != apierr.ExecFailed || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "Backup Failed") && c.want != "Backup Failed (Error Code 0)." {
				t.Fatalf("the summary line replaced the cause: %v", err)
			}
		})
	}
}

func TestRunJobCouldNotRemoveIsOnlyAWarning(t *testing.T) {
	var buf bytes.Buffer
	var seen []string
	lines := []string{"Could not remove 'x/Snapshot/ab': No such file or directory (2)", "Backup Successful."}
	if err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf, startFake(lines, nil, &seen)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"level":"warning","message":"Could not remove`) {
		t.Fatalf("the warning is missing: %s", buf.String())
	}
}

// pipeStart is a Starter whose tool writes out through a real pipe and ends only when everything was read, as
// idevicebackup2 does: a reader that stops early leaves it blocked on a full pipe.
func pipeStart(out []byte) Starter {
	return func(context.Context, string, string, []string) (io.Reader, func() error, error) {
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			_, err := pw.Write(out)
			_ = pw.Close()
			done <- err
		}()
		return pr, func() error { return <-done }, nil
	}
}

func runWithin(t *testing.T, start Starter) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	res := make(chan error, 1)
	go func() { res <- RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf, start) }()
	select {
	case err := <-res:
		return buf.String(), err
	case <-time.After(30 * time.Second):
		t.Fatal("the job is stuck: the tool's output was not read to the end")
		return "", nil
	}
}

// The real progress bar: "\r[=== 50 ===] 42% (1.2 GB/3.4 GB)     " per received block, with no newline, so a
// backup prints megabytes on one line before "Finished\n".
func TestRunJobReadsCarriageReturnProgressWithoutBlocking(t *testing.T) {
	var out bytes.Buffer
	for i := 0; out.Len() < 3<<20; i++ {
		fmt.Fprintf(&out, "\r[%-50s] %3d%% (%d MB/4.0 GB)     ", strings.Repeat("=", 21), 42, i)
	}
	out.WriteString("\r[" + strings.Repeat("=", 50) + "] 100% Finished\nReceived 7 files from device.\nBackup Successful.\n")
	log, err := runWithin(t, pipeStart(out.Bytes()))
	if err != nil {
		t.Fatalf("%v\n%.2000s", err, log)
	}
	if !strings.Contains(log, `"progress":42`) || !strings.Contains(lastLineOf(log), `"files":7`) {
		t.Fatalf("progress or result missing: %.2000s", log)
	}
}

func TestRunJobDrainsAnOverlongLineAndFails(t *testing.T) {
	out := append(bytes.Repeat([]byte("x"), 3<<20), "\nBackup Successful.\n"...)
	if _, err := runWithin(t, pipeStart(out)); code(err) != apierr.ExecFailed {
		t.Fatalf("an unreadable output succeeded: %v", err)
	}
}

func lastLineOf(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	return lines[len(lines)-1]
}

func TestRunJobFailsOnErrorLinesEvenWithExitZero(t *testing.T) {
	var buf bytes.Buffer
	var seen []string
	err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf,
		startFake([]string{"ERROR: Could not receive from mobilebackup2 (-1)"}, nil, &seen))
	if code(err) != apierr.ExecFailed {
		t.Fatalf("error lines ignored: %v", err)
	}
	if last := lastLine(t, buf.String()); last.OK || last.Error == nil {
		t.Fatalf("end line %+v", last)
	}
}

func TestRunJobFailsOnExitStatus(t *testing.T) {
	var buf bytes.Buffer
	var seen []string
	if err := RunJob(context.Background(), jobEnv(t, jobSpec(backupParams{UDID: udid})), &buf,
		startFake(nil, errors.New("exit status 1"), &seen)); err == nil {
		t.Fatal("a failed tool succeeded")
	}
}

func TestRunJobRejectsInvalidSpecs(t *testing.T) {
	cases := []jobs.Spec{
		{Kind: "fs.copy", Root: "/tank/x", Params: []byte(`{"udid":"` + udid + `"}`)},
		{Kind: Kind, Root: "relative", Params: []byte(`{"udid":"` + udid + `"}`)},
		{Kind: Kind, Root: "/tank/x", Params: []byte(`{"udid":"` + udid + `; rm -rf /"}`)},
		{Kind: Kind, Root: "/tank/x", Params: []byte(`{"udid":"` + udid + `","full":"yes"}`)},
	}
	for _, s := range cases {
		var buf bytes.Buffer
		var seen []string
		if err := RunJob(context.Background(), jobEnv(t, s), &buf, startFake(nil, nil, &seen)); err == nil {
			t.Errorf("spec %+v accepted", s)
		}
		if len(seen) != 0 {
			t.Errorf("a tool started for %+v", s)
		}
	}
}

func lastLine(t *testing.T, out string) jobs.Line {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var l jobs.Line
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &l); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	return l
}

func TestVersionComparison(t *testing.T) {
	cases := map[string]bool{"1.4.0": true, "1.4.1": true, "1.10.0": true, "2.0.0": true, "1.3.0": false, "0.9.9": false, "": false}
	for v, want := range cases {
		if got := atLeast(v, MinVersion); got != want {
			t.Errorf("atLeast(%q) = %v", v, got)
		}
	}
}
