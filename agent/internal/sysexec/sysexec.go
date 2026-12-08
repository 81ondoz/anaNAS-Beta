// SPDX-License-Identifier: AGPL-3.0-only

// Package sysexec is the only door between the agent and the host system.
//
// Commands are started without a shell, from a fixed allowlist of programs resolved to absolute paths, with
// arguments passed as an array and a clean environment. Files are read through an fs.FS rooted at "/".
// Operations receive a System, so tests replace both halves with fakes.
package sysexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Result is the outcome of a finished command.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Runner starts a host program by its logical name.
type Runner interface {
	// Run returns ErrNotInstalled if the program is missing, *ExitError if it exits with a non-zero status
	// (Result is still filled in), or another error if it could not be run.
	Run(ctx context.Context, name string, args ...string) (Result, error)
}

// System bundles command execution and file reads.
type System struct {
	Exec  Runner
	Files fs.FS // rooted at "/": paths are relative, e.g. "proc/meminfo"
	Write Writer
}

var (
	// ErrNotInstalled reports that an allowed program is not present on the host.
	ErrNotInstalled = errors.New("program not installed")
	// ErrNotAllowed reports a program name outside the allowlist.
	ErrNotAllowed = errors.New("program not in the allowlist")
	// ErrBadArgument reports an argument that cannot be passed to a program.
	ErrBadArgument = errors.New("invalid argument")
	// ErrOutputTooLarge reports that a program produced more output than the limit.
	ErrOutputTooLarge = errors.New("program output exceeds the limit")
)

// ExitError is returned when a program exits with a non-zero status.
type ExitError struct {
	Name     string
	ExitCode int
	Stderr   string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("%s exited with status %d: %s", e.Name, e.ExitCode, FirstLine(e.Stderr))
}

// FirstLine returns the first non-empty line of s, truncated to 300 bytes.
func FirstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 300 {
				line = line[:300]
			}
			return line
		}
	}
	return ""
}

// Programs is the allowlist: the only programs the agent may start.
var Programs = []string{"zfs", "zpool", "lsblk", "systemctl", "testparm", "pveversion",
	"useradd", "usermod", "userdel", "groupadd", "groupdel", "id", "smbpasswd", "smbstatus", "smbcontrol", "exportfs", "setfacl", "systemd-run",
	"smartctl", "hdparm", "udevadm", "journalctl", "upsc", "upsmon", // (contract 1.6)
	"ip", "ping", "sysctl", // (contract 1.7)
	"wipefs"} // (contract 1.11, zfs.disk.wipe)

// Allow adds programs to the allowlist. Only the main function of an edition calls it, before the agent serves,
// for the tools its compiled-in modules need; nothing received over the channel reaches it.
func Allow(names ...string) {
	for _, n := range names {
		if !slices.Contains(Programs, n) {
			Programs = append(Programs, n)
		}
	}
}

// searchDirs are the only directories where allowed programs are looked up. $PATH is never consulted.
var searchDirs = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

const (
	defaultTimeout = 30 * time.Second
	maxOutput      = 32 << 20
)

type timeoutKey struct{}

// WithTimeout returns a context that makes Real.Run bound a command by d instead of its default timeout.
// It is for write commands that must finish once started.
func WithTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, timeoutKey{}, d)
}

type stdinKey struct{}

// WithStdin returns a context that makes Run feed data to the standard input of the command. It exists for
// secrets (a password for smbpasswd), which must never be an argument.
func WithStdin(ctx context.Context, data []byte) context.Context {
	return context.WithValue(ctx, stdinKey{}, data)
}

// Stdin returns the data set with WithStdin.
func Stdin(ctx context.Context) ([]byte, bool) {
	in, ok := ctx.Value(stdinKey{}).([]byte)
	return in, ok
}

type envKey struct{}

// envNameRe is the syntax of a variable WithEnv may add: no "=" and nothing that changes how a program is found or
// loaded (PATH, LD_*, the locale are fixed by Run).
var envNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,31}$`)

// WithEnv returns a context that makes Run add NAME=value variables to the clean environment of the command, for
// a tool that reads a secret from a descriptor named in the environment (Samba's PASSWD_FD=0 with WithStdin). A
// name outside envNameRe, PATH, LANG and any LD_ or LC_ variable make Run refuse the command.
func WithEnv(ctx context.Context, vars ...string) context.Context {
	return context.WithValue(ctx, envKey{}, append([]string(nil), vars...))
}

// Env returns the variables set with WithEnv.
func Env(ctx context.Context) []string {
	v, _ := ctx.Value(envKey{}).([]string)
	return v
}

// CheckEnv rejects variables WithEnv may not add.
func CheckEnv(vars []string) error {
	for _, v := range vars {
		name, value, ok := strings.Cut(v, "=")
		if !ok || !envNameRe.MatchString(name) || name == "PATH" || name == "LANG" || strings.HasPrefix(name, "LD_") ||
			strings.HasPrefix(name, "LC_") || strings.ContainsAny(value, "\x00\n") {
			return fmt.Errorf("%w: environment variable", ErrBadArgument)
		}
	}
	return nil
}

// Real runs programs on the host.
type Real struct {
	Timeout time.Duration // per command; 0 means 30 s
	dirs    []string
}

// NewReal returns the runner used in production.
func NewReal() *Real { return &Real{dirs: searchDirs} }

// RealSystem returns the production System: real commands and the real root file system.
func RealSystem() System {
	return System{Exec: NewReal(), Files: os.DirFS("/"), Write: RealWriter{}}
}

// Lookup resolves an allowed program name to its absolute path.
func (r *Real) Lookup(name string) (string, error) {
	allowed := false
	for _, p := range Programs {
		if p == name {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("%w: %q", ErrNotAllowed, name)
	}
	for _, dir := range r.dirs {
		path := filepath.Join(dir, name)
		if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrNotInstalled, name)
}

// Run implements Runner.
func (r *Real) Run(ctx context.Context, name string, args ...string) (Result, error) {
	path, err := r.Lookup(name)
	if err != nil {
		return Result{}, err
	}
	if err := CheckArgs(args); err != nil {
		return Result{}, err
	}
	extra := Env(ctx)
	if err := CheckEnv(extra); err != nil {
		return Result{}, err
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeoutFor(ctx, timeout))
	defer cancel()

	var stdout, stderr limitedBuffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append([]string{"LC_ALL=C", "LANG=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}, extra...)
	cmd.Dir = "/"
	if in, ok := ctx.Value(stdinKey{}).([]byte); ok {
		cmd.Stdin = bytes.NewReader(in)
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second

	runErr := cmd.Run()
	res := Result{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}
	if stdout.overflow || stderr.overflow {
		return res, fmt.Errorf("%w: %s", ErrOutputTooLarge, name)
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return res, fmt.Errorf("%s: %w", name, ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.ExitCode = ee.ExitCode()
			return res, &ExitError{Name: name, ExitCode: res.ExitCode, Stderr: string(res.Stderr)}
		}
		return res, fmt.Errorf("%s: %w", name, runErr)
	}
	return res, nil
}

// CheckArgs rejects arguments that cannot be represented in an argv array.
func CheckArgs(args []string) error {
	for _, a := range args {
		if strings.IndexByte(a, 0) >= 0 {
			return fmt.Errorf("%w: NUL byte", ErrBadArgument)
		}
	}
	return nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > maxOutput {
		b.overflow = true
		return 0, ErrOutputTooLarge
	}
	return b.buf.Write(p)
}

// ReadFile reads a file through the System file tree, refusing files larger than limit bytes.
// name is an absolute host path ("/etc/exports") or an fs.FS path ("etc/exports").
func ReadFile(files fs.FS, name string, limit int64) ([]byte, error) {
	name = strings.TrimPrefix(name, "/")
	data, err := fs.ReadFile(files, name)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("/%s: larger than %d bytes", name, limit)
	}
	return data, nil
}

// timeoutFor prefers a timeout set with WithTimeout over def.
func timeoutFor(ctx context.Context, def time.Duration) time.Duration {
	if d, ok := ctx.Value(timeoutKey{}).(time.Duration); ok && d > 0 {
		return d
	}
	return def
}
