// SPDX-License-Identifier: AGPL-3.0-only

// Package ios implements the iPhone backup over USB (contract 1.9, invariant 8): libimobiledevice 1.4.0 is
// shipped under /opt/ananas/ios and runs as the service user, never as root. Listing devices and pairing run
// synchronously; a backup is a job in a transient unit that writes the dataset of one device, with the tool's
// progress in the job log. The backup password of an encrypted backup reaches the tool on standard input only:
// it never appears on a command line, in the environment of the agent, in the audit log or in a result.
package ios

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
	"github.com/81ondoz/ananas/agent/internal/registry"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
	"github.com/81ondoz/ananas/agent/ops/fs"
	"github.com/81ondoz/ananas/agent/ops/zfs"
)

const (
	// ServiceUser runs every tool of this family, the backups included.
	ServiceUser = "ananas-svc"
	// DefaultBin is the directory of the shipped libimobiledevice tools (agent package, deploy/ios).
	DefaultBin = "/opt/ananas/ios/bin"
	// MinVersion is the oldest libimobiledevice that is shipped: 1.3.0 predates iOS 26 .
	MinVersion = "1.4.0"
	// Kind is the job kind of a backup; the agent dispatches a job of this kind to RunJob.
	Kind = "ios.backup.start"
	// KindPrefix selects the jobs of this family in "ananas-agent fs-job".
	KindPrefix = "ios."
	// DatasetDir is the folder under a NAS pool that holds one dataset per device: <pool>/backup/ios/<udid>.
	DatasetDir = "/backup/ios/"

	maxDevices  = 16
	maxPassword = 255 // idevicebackup2 reads a password into a 256-byte buffer
	maxWarn     = 100
	timeoutInfo = 30 * time.Second
	timeoutPair = 70 * time.Second // the trust dialog stays open on the device for about a minute
	timeoutEnc  = 150 * time.Second
)

// Tools is the set of programs this family starts: nothing else is ever run.
var Tools = []string{"idevice_id", "ideviceinfo", "idevicepair", "idevicebackup2"}

var (
	udidRe    = regexp.MustCompile(`^(?:[0-9A-Fa-f]{40}|[0-9A-Fa-f]{8}-[0-9A-Fa-f]{16})$`)
	versionRe = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)
	ctrlRe    = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

// Output is what a tool wrote and how it ended. A tool that exits non-zero is not a Go error: its exit code is
// here, because the tools report most answers ("not trusted", "already enabled") through it.
type Output struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner runs one tool of Tools as cred, with args and, when stdin is not nil, that standard input. The
// production runner starts the program in Bin with a clean environment. The error is set only when the tool could
// not run (sysexec.ErrNotInstalled when it is missing) or when ctx ended before it did.
type Runner func(ctx context.Context, cred fs.Cred, tool string, stdin []byte, args ...string) (Output, error)

// Starter starts a job's tool in dir and returns its combined output, read until the end, and the function that
// waits for it to end (the exit status is its error).
type Starter func(ctx context.Context, dir, tool string, args []string) (output io.Reader, wait func() error, err error)

// Deps are what the operations need. Bin, Run and Mounted are the production ones unless a test changes them.
type Deps struct {
	Sys   sysexec.System
	Pools *validate.Pools
	Jobs  *jobs.Manager
	Bin   string
	Run   Runner
	// Mounted returns the mountpoint of a dataset that may be served; nil means the ZFS checks (zfs.Servable).
	Mounted func(ctx context.Context, dataset string) (string, error)
	// Prepare gives the mounted root of a device's dataset to the service user (owner, mode 0700) before a job
	// writes it; nil means PrepareRoot.
	Prepare func(dir string, cred fs.Cred) error
	Now     func() time.Time
	// MuxRunning reports whether usbmuxd has its socket; nil means a look at MuxSocket.
	MuxRunning func() bool
}

// MuxSocket is the socket of usbmuxd. usbmuxd is started by its udev rule when an Apple device is plugged in
// (the Debian unit is static), so no socket means no device is plugged in.
const MuxSocket = "/run/usbmuxd"

func (d Deps) muxRunning() bool {
	if d.MuxRunning != nil {
		return d.MuxRunning()
	}
	fi, err := os.Stat(MuxSocket)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

// Production returns the Deps of the real host.
func Production(sys sysexec.System, pools *validate.Pools, jm *jobs.Manager) Deps {
	return Deps{Sys: sys, Pools: pools, Jobs: jm, Bin: DefaultBin, Run: RunTool(DefaultBin), Now: time.Now}
}

func badParams(format string, args ...any) error {
	return apierr.New(apierr.InvalidParams, format, args...)
}

func (d Deps) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

// svc resolves the service user and every group it belongs to (the usbmuxd socket may be reached through a
// supplementary group, so the job and the tools get them all).
func (d Deps) svc() (fs.Cred, error) {
	uid, ok := validate.AccountID(d.Sys.Files, "etc/passwd", ServiceUser)
	if !ok || uid < 1 {
		return fs.Cred{}, apierr.New(apierr.NotInstalled, "the user %s is missing: reinstall the agent package", ServiceUser)
	}
	passwd, _ := sysexec.ReadFile(d.Sys.Files, "etc/passwd", 1<<20)
	gid := 0
	for _, line := range strings.Split(string(passwd), "\n") {
		if f := strings.Split(line, ":"); len(f) >= 4 && f[0] == ServiceUser {
			if g, err := strconv.Atoi(f[3]); err == nil {
				gid = g
			}
		}
	}
	if gid < 1 {
		return fs.Cred{}, apierr.New(apierr.Internal, "the user %s has no valid group", ServiceUser)
	}
	cred := fs.Cred{UID: uid, GID: gid, Groups: []int{gid}}
	groups, _ := sysexec.ReadFile(d.Sys.Files, "etc/group", 1<<20)
	for _, line := range strings.Split(string(groups), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 || f[0] == ServiceUser {
			continue
		}
		for _, m := range strings.Split(f[3], ",") {
			if m == ServiceUser {
				if g, err := strconv.Atoi(f[2]); err == nil && g > 0 && !contains(cred.Groups, g) {
					cred.Groups = append(cred.Groups, g)
				}
			}
		}
	}
	return cred, nil
}

func contains(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// tool runs one of Tools as cred. A missing program is not_installed; a failure to run is exec_failed.
func (d Deps) tool(ctx context.Context, cred fs.Cred, name string, stdin []byte, args ...string) (Output, error) {
	if !containsName(Tools, name) {
		return Output{}, apierr.New(apierr.Internal, "%s is not a program of the iOS family", name)
	}
	run := d.Run
	if run == nil {
		run = RunTool(d.bin())
	}
	out, err := run(ctx, cred, name, stdin, args...)
	if errors.Is(err, sysexec.ErrNotInstalled) {
		return out, apierr.New(apierr.NotInstalled, "%s is not installed: the iPhone tools are missing from %s", name, d.bin())
	}
	if err != nil {
		return out, apierr.New(apierr.ExecFailed, "%s did not finish: %v", name, err)
	}
	return out, nil
}

func containsName(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (d Deps) bin() string {
	if d.Bin == "" {
		return DefaultBin
	}
	return d.Bin
}

// version asks idevicebackup2 for its version and refuses a version older than MinVersion.
func (d Deps) version(ctx context.Context, cred fs.Cred) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeoutInfo)
	defer cancel()
	out, err := d.tool(ctx, cred, "idevicebackup2", nil, "-v")
	if err != nil {
		return "", err
	}
	v := versionRe.FindString(out.Stdout)
	if v == "" || !atLeast(v, MinVersion) {
		return "", apierr.New(apierr.NotInstalled, "libimobiledevice %s or newer is required, the host has %q", MinVersion, strings.TrimSpace(out.Stdout))
	}
	return v, nil
}

// atLeast compares dotted versions numerically: "1.10.0" is newer than "1.4.0".
func atLeast(v, min string) bool {
	a, b := versionRe.FindStringSubmatch(v), versionRe.FindStringSubmatch(min)
	if a == nil || b == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(a[i])
		y, _ := strconv.Atoi(b[i])
		if x != y {
			return x > y
		}
	}
	return true
}

// Ops returns the iOS operations.
func Ops(d Deps) []registry.Op {
	return []registry.Op{
		{Name: "ios.devices.list", Handler: d.devicesList},
		{Name: "ios.pair.start", Handler: d.pairStart},
		{Name: "ios.pair.status", Handler: d.pairStatus},
		{Name: "ios.backup.start", Handler: d.backupStart, NoLock: true},
		{Name: "ios.backup.encryption", Handler: d.encryption, Sensitive: true},
		{Name: "ios.restore.start", Handler: d.restoreStart, Sensitive: true}, // it clones a dataset: under the write lock
	}
}

// ---- parameters ----

type udidParams struct {
	UDID string `json:"udid"`
}

func parseUDID(raw json.RawMessage) (string, error) {
	var p udidParams
	if err := json.Unmarshal(raw, &p); err != nil || !udidRe.MatchString(p.UDID) {
		return "", badParams("invalid device identifier")
	}
	return p.UDID, nil
}

// Device is one device as the agent tells it.
type Device struct {
	UDID   string `json:"udid"`
	Name   string `json:"name"`
	Model  string `json:"model"`
	IOSVer string `json:"ios_version"`
	Paired bool   `json:"paired"`
}

// ---- operations ----

func (d Deps) devicesList(ctx context.Context, _ json.RawMessage) (any, error) {
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	ver, err := d.version(ctx, cred)
	if err != nil {
		return nil, err
	}
	// Each tool call has its own deadline: one slow device must not starve the others.
	lctx, cancel := context.WithTimeout(ctx, timeoutInfo)
	list, err := d.tool(lctx, cred, "idevice_id", nil, "-l")
	cancel()
	if err != nil {
		return nil, err
	}
	if list.ExitCode != 0 {
		if !d.muxRunning() {
			// idevice_id cannot reach usbmuxd ("Unable to retrieve device list!"), which runs only while an Apple
			// device is plugged in: an empty list, not an error.
			return map[string]any{"tools_version": ver, "devices": []Device{}}, nil
		}
		return nil, apierr.New(apierr.ExecFailed, "the devices cannot be listed: %s", sysexec.FirstLine(list.Stdout+list.Stderr))
	}
	devices := []Device{}
	for _, line := range strings.Split(list.Stdout, "\n") {
		udid := strings.TrimSpace(line)
		if udid == "" {
			continue
		}
		if !udidRe.MatchString(udid) || len(devices) == maxDevices {
			continue // the tool printed something that is not a device identifier: never trusted, never shown
		}
		dev := Device{UDID: udid, Name: d.info(ctx, cred, udid, "DeviceName"), Model: d.info(ctx, cred, udid, "ProductType"),
			IOSVer: d.info(ctx, cred, udid, "ProductVersion")}
		vctx, cancel := context.WithTimeout(ctx, timeoutInfo)
		if pair, err := d.tool(vctx, cred, "idevicepair", nil, "-u", udid, "validate"); err == nil && pair.ExitCode == 0 {
			dev.Paired = true
		}
		cancel()
		devices = append(devices, dev)
	}
	return map[string]any{"tools_version": ver, "devices": devices}, nil
}

// info reads one key of a device; an unreadable key is empty (a device that is locked still lists). It uses the
// simple connection (-s): without it ideviceinfo pairs with a device that does not trust the host yet, which shows
// the trust dialog on a phone that was only plugged in to charge. Name, model and version need no pairing.
func (d Deps) info(ctx context.Context, cred fs.Cred, udid, key string) string {
	ctx, cancel := context.WithTimeout(ctx, timeoutInfo)
	defer cancel()
	out, err := d.tool(ctx, cred, "ideviceinfo", nil, "-s", "-u", udid, "-k", key)
	if err != nil || out.ExitCode != 0 {
		return ""
	}
	v := strings.TrimSpace(out.Stdout)
	if len(v) > 128 || ctrlRe.MatchString(v) {
		return ""
	}
	return v
}

func (d Deps) pairStart(ctx context.Context, raw json.RawMessage) (any, error) {
	udid, err := parseUDID(raw)
	if err != nil {
		return nil, err
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	if _, err := d.version(ctx, cred); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutPair)
	defer cancel()
	out, err := d.tool(ctx, cred, "idevicepair", nil, "-u", udid, "pair")
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return map[string]any{"udid": udid, "state": "pending", "message": "accept the trust dialog on the device and enter its passcode, then check again"}, nil
		}
		return nil, err
	}
	state, msg := pairState(out)
	if state == "" {
		return nil, apierr.New(apierr.ExecFailed, "pairing failed: %s", sysexec.FirstLine(out.Stdout+out.Stderr))
	}
	return map[string]any{"udid": udid, "state": state, "message": msg}, nil
}

// pairState reads the answer of "idevicepair pair". An empty state means an unexpected failure.
func pairState(out Output) (string, string) {
	if out.ExitCode == 0 {
		return "paired", ""
	}
	text := strings.ToLower(out.Stdout + " " + out.Stderr)
	switch {
	case strings.Contains(text, "denied"):
		return "denied", "the trust dialog was refused on the device"
	case strings.Contains(text, "dialog"), strings.Contains(text, "passcode"), strings.Contains(text, "pending"):
		return "pending", "accept the trust dialog on the device and enter its passcode, then check again"
	}
	return "", ""
}

func (d Deps) pairStatus(ctx context.Context, raw json.RawMessage) (any, error) {
	udid, err := parseUDID(raw)
	if err != nil {
		return nil, err
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	if _, err := d.version(ctx, cred); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutInfo)
	defer cancel()
	out, err := d.tool(ctx, cred, "idevicepair", nil, "-u", udid, "validate")
	if err != nil {
		return nil, err
	}
	return map[string]any{"udid": udid, "paired": out.ExitCode == 0}, nil
}

// backupParams are the parameters of the job; the same struct is read back by RunJob.
type backupParams struct {
	UDID string `json:"udid"`
	Full bool   `json:"full"`
}

// datasetFor checks that dataset is the dataset of this device under a NAS pool: <pool>/backup/ios/<udid>.
func (d Deps) datasetFor(dataset, udid string) error {
	if _, err := validate.DatasetName(dataset); err != nil {
		return badParams("invalid dataset")
	}
	if err := d.Pools.CheckDataset(dataset); err != nil {
		return err
	}
	// <root>/backup/ios/<udid>, where root is a NAS root: a pool, or a dataset such as rpool/nas.
	root, _ := d.Pools.RootOf(dataset)
	if dataset != root+DatasetDir+udid {
		return badParams("the dataset of this device is %s/backup/ios/<udid>", root)
	}
	return nil
}

func (d Deps) mounted(ctx context.Context, dataset string) (string, error) {
	if d.Mounted != nil {
		return d.Mounted(ctx, dataset)
	}
	return zfs.Servable(ctx, d.Sys, d.Pools, dataset)
}

func (d Deps) backupStart(ctx context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		UDID    string `json:"udid"`
		Dataset string `json:"dataset"`
		Full    bool   `json:"full"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || !udidRe.MatchString(p.UDID) {
		return nil, badParams("invalid parameters")
	}
	if err := d.datasetFor(p.Dataset, p.UDID); err != nil {
		return nil, err
	}
	mp, err := d.mounted(ctx, p.Dataset)
	if err != nil {
		return nil, err
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	if _, err := d.version(ctx, cred); err != nil {
		return nil, err
	}
	// The job runs as the service user and writes the dataset's root: a new dataset is root's until it is given.
	prepare := d.Prepare
	if prepare == nil {
		prepare = PrepareRoot
	}
	if err := prepare(mp, cred); err != nil {
		return nil, apierr.New(apierr.Internal, "the dataset folder cannot be given to %s: %v", ServiceUser, err)
	}
	params, _ := json.Marshal(backupParams{UDID: p.UDID, Full: p.Full})
	sum, err := d.Jobs.Start(ctx, jobs.Spec{Kind: Kind, Dataset: p.Dataset, Account: ServiceUser, UID: cred.UID,
		GID: cred.GID, Groups: cred.Groups, Root: mp, Params: params})
	if err != nil {
		return nil, err
	}
	mode := "incremental"
	if p.Full {
		mode = "full"
	}
	return map[string]any{"job_id": sum.ID, "state": sum.State, "mode": mode}, nil
}

// validPassword: 1 to 255 printable ASCII characters (space to tilde). idevicebackup2 reads the password with
// getchar into a 256-byte buffer and keeps only what isprint accepts in the C locale: any other byte (a UTF-8 "ä",
// a tab) would be dropped without a word, and the device would get a password the user never typed, so an
// encrypted backup could not be restored with the password they know. The rule is also in the schema.
func validPassword(p string) bool {
	if len(p) < 1 || len(p) > maxPassword {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] > 0x7e {
			return false
		}
	}
	return true
}

type encParams struct {
	UDID     string `json:"udid"`
	Enabled  bool   `json:"enabled"`
	Password string `json:"password"`
}

// encryption turns the device's backup encryption on or off. The tool reads the password from its standard
// input: "password" twice for on (the tool asks for it again), once for off (the current password). It reads
// standard input only in interactive mode (-i): without -i, idevicebackup2 1.4.0 takes the password from its
// command line or from BACKUP_PASSWORD and otherwise stops with "Can't get password input in non-interactive
// mode". Every line sent ends with a newline: at the end of its input the tool's reader would spin.
func (d Deps) encryption(ctx context.Context, raw json.RawMessage) (any, error) {
	var p encParams
	if err := json.Unmarshal(raw, &p); err != nil || !udidRe.MatchString(p.UDID) {
		return nil, badParams("invalid parameters")
	}
	if !validPassword(p.Password) {
		return nil, badParams("the backup password is 1 to 255 printable ASCII characters (letters, digits, space and punctuation)")
	}
	cred, err := d.svc()
	if err != nil {
		return nil, err
	}
	if _, err := d.version(ctx, cred); err != nil {
		return nil, err
	}
	action, lines := "off", 1
	if p.Enabled {
		action, lines = "on", 2
	}
	stdin := make([]byte, 0, lines*(len(p.Password)+1))
	for range lines {
		stdin = append(append(stdin, p.Password...), '\n')
	}
	defer clear(stdin) // the copy this operation made; the request's own buffers are the server's
	ctx, cancel := context.WithTimeout(ctx, timeoutEnc)
	defer cancel()
	out, err := d.tool(ctx, cred, "idevicebackup2", stdin, "-i", "-u", p.UDID, "encryption", action)
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		return nil, apierr.New(apierr.ExecFailed, "%s", encMessage(out, p.Password))
	}
	return map[string]any{"udid": p.UDID, "enabled": p.Enabled}, nil
}

// encMessage is the reason of a failed encryption change: an error line of the tool ("ERROR: ...", "ErrorCode
// 207: ...", "Could not enable backup encryption."), else the first line it printed. Never one of its password
// prompts (they go to standard error with one "*" per character typed, so they would tell the password's
// length) and never a line that holds the password.
func encMessage(out Output, password string) string {
	var first string
	for _, line := range strings.Split(out.Stdout+"\n"+out.Stderr, "\n") {
		// The whole line is checked before it is cut to its first 300 bytes: a cut must never keep part of it.
		line = strings.TrimSpace(line)
		switch {
		case line == "", strings.Contains(line, password), strings.HasPrefix(line, "Enter "),
			strings.Contains(strings.ToLower(line), "password:"), strings.Contains(line, "(repeat):"),
			strings.Contains(line, "**"), strings.Trim(line, "*") == "":
			continue
		case strings.HasPrefix(line, "ERROR"), strings.HasPrefix(line, "ErrorCode"), strings.HasPrefix(line, "Could not"),
			strings.HasPrefix(line, "No backup password"):
			return sysexec.FirstLine(line)
		}
		if first == "" {
			first = sysexec.FirstLine(line)
		}
	}
	if first == "" {
		return "the device did not change its backup encryption"
	}
	return first
}
