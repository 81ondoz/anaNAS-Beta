// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"syscall"

	"github.com/81ondoz/ananas/agent/internal/apierr"
)

// reply is the first line the child writes on its standard output; the bytes of an "out" operation follow.
type reply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *apierr.Error   `json:"error,omitempty"`
}

// SpawnChild returns the production Spawner: "<exe> fs-child" with the UID, GID and groups of the account
// set by the kernel before the program starts (the agent has NoNewPrivileges, which the child inherits).
func SpawnChild(exe string) Spawner {
	return func(ctx context.Context, cred Cred, req Request, in io.Reader, open func(any) (io.Writer, error)) (any, error) {
		if cred.UID < 1 || cred.GID < 1 {
			return nil, apierr.New(apierr.Internal, "file operations never run as root")
		}
		groups := make([]uint32, 0, len(cred.Groups))
		for _, g := range cred.Groups {
			if g < 1 {
				return nil, apierr.New(apierr.Internal, "file operations never run with group 0")
			}
			groups = append(groups, uint32(g))
		}
		data, err := json.Marshal(req)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "fs-child")
		cmd.Env = []string{EnvRequest + "=" + base64.StdEncoding.EncodeToString(data), "LC_ALL=C"}
		cmd.Dir = "/"
		cmd.Stdin = in
		var stderr bytes.Buffer
		cmd.Stderr = &limited{&stderr, 4096}
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: uint32(cred.UID), Gid: uint32(cred.GID), Groups: groups},
			Pdeathsig:  syscall.SIGKILL,
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, apierr.New(apierr.ExecFailed, "the file process could not start")
		}
		br := bufio.NewReaderSize(stdout, 1<<20)
		line, rerr := br.ReadSlice('\n')
		var r reply
		if rerr != nil || json.Unmarshal(line, &r) != nil {
			cancel()
			_ = cmd.Wait()
			return nil, apierr.New(apierr.Internal, "the file process failed: %s", firstLine(stderr.String()))
		}
		if !r.OK {
			_, _ = io.Copy(io.Discard, br)
			_ = cmd.Wait()
			if r.Error == nil {
				return nil, apierr.New(apierr.Internal, "the file process failed")
			}
			return nil, r.Error
		}
		var result any = r.Result
		if open != nil && (req.Op == "fs.read" || req.Op == "fs.thumbnail") {
			w, err := open(r.Result)
			if err != nil {
				cancel()
				_ = cmd.Wait()
				return nil, err
			}
			if _, err := io.Copy(w, br); err != nil {
				cancel()
				_ = cmd.Wait()
				return nil, err
			}
			result = nil
		}
		if err := cmd.Wait(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return nil, apierr.New(apierr.Internal, "the file process ended badly: %s", firstLine(stderr.String()))
			}
			return nil, err
		}
		return result, nil
	}
}

// ChildMain is the body of "ananas-agent fs-child": it runs the Request found in env and writes the reply line,
// then the bytes of an "out" operation, to out. It returns the exit status.
func ChildMain(env string, in io.Reader, out io.Writer) int {
	syscall.Umask(0o007) // the agent runs with 0077; the share default ACLs decide the rest
	w := bufio.NewWriterSize(out, 256<<10)
	defer w.Flush()
	writeReply := func(r reply) {
		data, _ := json.Marshal(r)
		_, _ = w.Write(append(data, '\n'))
	}
	var req Request
	data, err := base64.StdEncoding.DecodeString(env)
	if err != nil || json.Unmarshal(data, &req) != nil {
		writeReply(reply{Error: apierr.New(apierr.BadRequest, "invalid request")})
		return 1
	}
	opened := false
	open := func(meta any) (io.Writer, error) {
		raw, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		opened = true
		writeReply(reply{OK: true, Result: raw})
		return w, nil
	}
	res, err := Exec(context.Background(), req, in, open, nil)
	switch {
	case err != nil && opened:
		return 1 // the reply is already short of bytes: the agent aborts it
	case err != nil:
		writeReply(reply{Error: apierr.From(err)})
		return 1
	case !opened:
		raw, _ := json.Marshal(res)
		writeReply(reply{OK: true, Result: raw})
	}
	return 0
}

type limited struct {
	b *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func firstLine(s string) string {
	if i := bytes.IndexByte([]byte(s), '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
