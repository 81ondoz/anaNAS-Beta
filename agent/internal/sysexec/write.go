// SPDX-License-Identifier: AGPL-3.0-only

package sysexec

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// Writer is the write half of the door: whole files in the few places anaNAS owns, and the owner of a share root.
type Writer interface {
	// WriteFile replaces a file atomically (temporary file in the same directory, then rename).
	WriteFile(name string, data []byte, perm fs.FileMode) error
	// Chown sets owner, group and mode of an existing directory.
	Chown(dir string, uid, gid int, perm fs.FileMode) error
	// Remove deletes a file the agent may write; a missing file is not an error.
	Remove(name string) error
}

// Writable reports whether the agent may write the file: the service files it generates (Samba, NFS, NUT, the
// spindown rule) and its own directories under /etc/ananas.
func Writable(name string) bool {
	if name != filepath.ToSlash(filepath.Clean(name)) {
		return false
	}
	if extraWritable(name) {
		return true
	}
	return name == "/etc/samba/smb.conf" || name == "/etc/exports.d/ananas.exports" || nutFiles[name] ||
		name == SpindownRules || netFiles[name] || strings.HasPrefix(name, "/etc/ananas/net/") ||
		strings.HasPrefix(name, "/etc/ananas/samba/") || strings.HasPrefix(name, "/etc/ananas/backup/") ||
		strings.HasPrefix(name, "/etc/ananas/nut/") || name == "/etc/ananas/accounts.json" ||
		strings.HasPrefix(name, "/etc/ananas/guard/")
}

// SpindownRules is the udev rule file that gives each disk its spindown time at boot.
const SpindownRules = "/etc/udev/rules.d/69-ananas-spindown.rules"

// netFiles bind the file services and discovery to the NAS networks (agent/ops/net).
var netFiles = map[string]bool{"/etc/nfs.conf.d/ananas.conf": true, "/etc/avahi/hosts": true,
	"/etc/avahi/services/ananas-smb.service": true, "/etc/systemd/system/wsdd2.service.d/ananas.conf": true}

var nutFiles = map[string]bool{"/etc/nut/nut.conf": true, "/etc/nut/ups.conf": true, "/etc/nut/upsd.conf": true,
	"/etc/nut/upsd.users": true, "/etc/nut/upsmon.conf": true, "/etc/nut/ananas-dummy.dev": true}

// RealWriter writes to the host.
type RealWriter struct{}

// WriteFile implements Writer.
func (RealWriter) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if !Writable(name) {
		return fmt.Errorf("%w: %s", ErrNotAllowed, name)
	}
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ananas-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if gid, ok := groupFor(name, dir); ok {
		_ = tmp.Chown(-1, gid)
	}
	// Power cuts are frequent on the reference host: the content reaches the disk before the rename, and the
	// rename before the call returns, so the file is either the old one or the new one, never empty.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), name); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// groupFor is the group a written file gets: a replaced file keeps its own, a new one takes the group of its
// directory, as in a setgid directory. /etc/nut is root:nut, and upsd, upsmon and the drivers read their files
// as nut: the simulation file of dummy-ups is new on every host, and so is every NUT file where the package
// did not create them.
func groupFor(name, dir string) (int, bool) {
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() {
		if st, err = os.Stat(dir); err != nil {
			return 0, false
		}
	}
	return fileGID(st)
}

// Remove implements Writer.
func (RealWriter) Remove(name string) error {
	if !Writable(name) {
		return fmt.Errorf("%w: %s", ErrNotAllowed, name)
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Chown implements Writer. A symbolic link is refused, so the change cannot land outside the directory named.
func (RealWriter) Chown(dir string, uid, gid int, perm fs.FileMode) error {
	if !filepath.IsAbs(dir) || dir != filepath.Clean(dir) {
		return fmt.Errorf("%w: %s", ErrBadArgument, dir)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%w: not a directory: %s", ErrBadArgument, dir)
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return err
	}
	return os.Chmod(dir, perm)
}

// MemWriter is a Writer for tests: it keeps what was written.
type MemWriter struct {
	mu      sync.Mutex
	Files   map[string]string
	Owners  map[string]string // dir -> "uid:gid mode"
	Removed map[string]bool
	Err     error // returned by WriteFile when set
}

// WriteFile implements Writer.
func (m *MemWriter) WriteFile(name string, data []byte, _ fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !Writable(name) {
		return fmt.Errorf("%w: %s", ErrNotAllowed, name)
	}
	if m.Err != nil {
		return m.Err
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	m.Files[name] = string(data)
	return nil
}

// Read returns what was written to name, and whether it was written or removed; safe while others write.
func (m *MemWriter) Read(name string) (data string, written, removed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, written = m.Files[name]
	return data, written, m.Removed[name]
}

// Remove implements Writer.
func (m *MemWriter) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !Writable(name) {
		return fmt.Errorf("%w: %s", ErrNotAllowed, name)
	}
	if m.Removed == nil {
		m.Removed = map[string]bool{}
	}
	delete(m.Files, name)
	m.Removed[name] = true
	return nil
}

// Chown implements Writer.
func (m *MemWriter) Chown(dir string, uid, gid int, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Owners == nil {
		m.Owners = map[string]string{}
	}
	m.Owners[dir] = fmt.Sprintf("%d:%d %s", uid, gid, perm)
	return nil
}

// Op runs a write command for an operation: it outlives the request, is bounded by two minutes and has its
// failure mapped to a contract error.
func Op(ctx context.Context, r Runner, name string, args ...string) ([]byte, error) {
	in, hasIn := Stdin(ctx)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if hasIn {
		ctx = WithStdin(ctx, in)
	}
	out, err := r.Run(ctx, name, args...)
	if err == nil {
		return out.Stdout, nil
	}
	if errors.Is(err, ErrNotInstalled) {
		return nil, apierr.New(apierr.NotInstalled, "%s is not installed", name)
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return nil, apierr.New(apierr.ExecFailed, "%s failed: %s", name, FirstLine(ee.Stderr))
	}
	return nil, apierr.New(apierr.ExecFailed, "%s could not be run", name)
}

var (
	extraMu    sync.RWMutex
	extraFiles []string // exact paths, or directories ending in "/"
)

// AllowWrite adds files (or directories, ending in "/") a compiled-in module of an edition may write. Only
// the main function of an edition calls it, before the agent serves; a path under /etc/ananas or a host
// configuration file the module owns, never one received over the channel.
func AllowWrite(paths ...string) {
	extraMu.Lock()
	defer extraMu.Unlock()
	extraFiles = append(extraFiles, paths...)
}

func extraWritable(name string) bool {
	extraMu.RLock()
	defer extraMu.RUnlock()
	for _, p := range extraFiles {
		if name == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(name, p)) {
			return true
		}
	}
	return false
}
