// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package ios

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

// clean is the environment of every tool: nothing inherited from the agent, so no backup password can come
// through it and $PATH never decides which program runs.
var clean = []string{"LC_ALL=C", "LANG=C", "HOME=/nonexistent", "PATH=/usr/bin:/bin"}

// RunTool returns the production Runner: the tool in bin, started as cred with the clean environment.
func RunTool(bin string) Runner {
	return func(ctx context.Context, cred fs.Cred, tool string, stdin []byte, args ...string) (Output, error) {
		if cred.UID < 1 || cred.GID < 1 {
			return Output{}, apierr.New(apierr.Internal, "an iOS tool never runs as root")
		}
		path := filepath.Join(bin, tool)
		if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
			return Output{}, fmt.Errorf("%w: %s", sysexec.ErrNotInstalled, tool)
		}
		groups := make([]uint32, len(cred.Groups))
		for i, g := range cred.Groups {
			groups[i] = uint32(g)
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir = "/"
		cmd.Env = clean
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(cred.UID), Gid: uint32(cred.GID), Groups: groups}, Setpgid: true}
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &limited{buf: &out}, &limited{buf: &errb}
		cmd.WaitDelay = 5 * time.Second
		err := cmd.Run()
		if ctx.Err() != nil {
			return Output{}, fmt.Errorf("%s stopped: %w", tool, ctx.Err())
		}
		res := Output{Stdout: out.String(), Stderr: errb.String()}
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				res.ExitCode = ee.ExitCode()
				if res.ExitCode == 0 {
					res.ExitCode = 1
				}
				return res, nil
			}
			return Output{}, err
		}
		return res, nil
	}
}

// limited keeps at most 1 MiB of a tool's output: a runaway tool cannot fill the agent's memory.
type limited struct {
	buf *bytes.Buffer
}

const maxOutput = 1 << 20

func (l *limited) Write(p []byte) (int, error) {
	if room := maxOutput - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

// PrepareRoot gives the mounted root of a device's dataset to cred, mode 0700: the backup job runs as the
// service user and creates <root>/<udid> there, and nobody else needs to read a device backup. The folder is
// opened without following a symbolic link and changed through that descriptor, so a link put in its place is
// refused and nothing else is changed.
func PrepareRoot(dir string, cred fs.Cred) error {
	if cred.UID < 1 || cred.GID < 1 {
		return errors.New("never to root")
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chown(cred.UID, cred.GID); err != nil {
		return err
	}
	return f.Chmod(0o700)
}

// Exec returns the production Starter of a job: the job process already runs as the service user, so the tool
// is started without credentials. Its output is one stream, read by the caller until the end.
func Exec(bin string) Starter {
	start := ExecInput(bin)
	return func(ctx context.Context, dir, tool string, args []string) (io.Reader, func() error, error) {
		return start(ctx, dir, tool, args, nil)
	}
}

// ExecInput is Exec with the tool's standard input (nil is none).
func ExecInput(bin string) InputStarter {
	return func(ctx context.Context, dir, tool string, args []string, stdin io.Reader) (io.Reader, func() error, error) {
		cmd := exec.CommandContext(ctx, filepath.Join(bin, tool), args...)
		cmd.Dir = dir
		cmd.Env = clean
		if stdin != nil {
			cmd.Stdin = stdin
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		cmd.Stdout, cmd.Stderr = pw, pw
		cmd.WaitDelay = 5 * time.Second
		if err := cmd.Start(); err != nil {
			_ = pr.Close()
			_ = pw.Close()
			return nil, nil, err
		}
		_ = pw.Close()
		wait := func() error {
			err := cmd.Wait()
			_ = pr.Close()
			return err
		}
		return pr, wait, nil
	}
}
