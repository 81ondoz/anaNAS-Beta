// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/ops/fs"
)

// command prepares rclone to run as cred with a clean environment; the agent itself is root.
func command(ctx context.Context, rclone string, cred fs.Cred, dir string, args ...string) (*exec.Cmd, error) {
	if cred.UID < 1 || cred.GID < 1 {
		return nil, apierr.New(apierr.Internal, "rclone never runs as root")
	}
	groups := make([]uint32, len(cred.Groups))
	for i, g := range cred.Groups {
		groups[i] = uint32(g)
	}
	cmd := exec.CommandContext(ctx, rclone, args...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(cred.UID), Gid: uint32(cred.GID), Groups: groups}, Setpgid: true}
	return cmd, nil
}

// RunRclone returns the production Runner.
func RunRclone(rclone string) Runner {
	return func(ctx context.Context, cred fs.Cred, dir string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd, err := command(ctx, rclone, cred, dir, args...)
		if err != nil {
			return nil, err
		}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Run(); err != nil {
			if errors := errb.String(); errors != "" {
				return nil, apierr.New(apierr.ExecFailed, "%s", lastLine(errors))
			}
			return nil, apierr.New(apierr.ExecFailed, "rclone failed: %v", err)
		}
		return out.Bytes(), nil
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return firstWords(lines[len(lines)-1])
}

// RunRC returns the production RCRunner: "rclone rcd" on a unix socket in dir, no listener on the network.
func RunRC(rclone string) RCRunner {
	return func(ctx context.Context, cred fs.Cred, dir, method string, body any) (json.RawMessage, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		sock := filepath.Join(dir, "rc.sock")
		_ = os.Remove(sock)
		cmd, err := command(ctx, rclone, cred, dir, "rcd", "--rc-addr", "unix://"+sock, "--rc-no-auth",
			"--config", filepath.Join(dir, "rclone.conf"), "--cache-dir", filepath.Join(dir, "cache"), "--log-level", "ERROR")
		if err != nil {
			return nil, err
		}
		var errb bytes.Buffer
		cmd.Stderr = &errb
		if err := cmd.Start(); err != nil {
			return nil, apierr.New(apierr.NotInstalled, "rclone cannot start")
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = os.Remove(sock) }()
		client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
		for i := 0; ; i++ {
			if _, err := os.Stat(sock); err == nil {
				break
			}
			if i > 100 {
				return nil, apierr.New(apierr.ExecFailed, "rclone did not start: %s", lastLine(errb.String()+" "))
			}
			time.Sleep(100 * time.Millisecond)
		}
		data, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://rclone/"+method, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, apierr.New(apierr.ExecFailed, "rclone did not answer")
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK {
			var e struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(raw, &e)
			return nil, apierr.New(apierr.Forbidden, "%s", firstWords(e.Error))
		}
		return raw, nil
	}
}

// Exec is the production Starter of a job process, which already runs as the task's account.
func Exec(rclone string) Starter {
	return func(ctx context.Context, home string, args []string) (io.Reader, func() error, error) {
		cmd := exec.CommandContext(ctx, rclone, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "LC_ALL=C", "PATH=/usr/bin:/bin"}
		cmd.Stdout = io.Discard
		r, err := cmd.StderrPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		return r, cmd.Wait, nil
	}
}
