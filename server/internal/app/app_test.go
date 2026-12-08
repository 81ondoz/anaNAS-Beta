// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "api.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, "data_dir: /tmp/x\n"))
	if err != nil || c.Listen != "0.0.0.0:443" || c.Agent != nil || c.Proxmox != nil {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for name, content := range map[string]string{
		"unknown key":     "listn: 1.2.3.4:443\n",
		"bad address":     "listen: nonsense\n",
		"half a TLS pair": "tls:\n  cert_file: /x.crt\n",
	} {
		if _, err := LoadConfig(writeConfig(t, content)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestRun starts the real service without agent and Proxmox, on a free port, and checks the first-run files.
func TestRun(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	dir := t.TempDir()
	cfg := &Config{Listen: addr, DataDir: dir}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()

	// The certificate is self-signed: this test only checks that the service answers.
	hc := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test against a throw-away certificate
	}}
	var body string
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := hc.Get("https://" + addr + "/api/v1/health")
		if err == nil {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(data)
			break
		}
		select {
		case err := <-done:
			t.Fatalf("service stopped: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("service not answering: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(body, `"status":"ok"`) {
		t.Fatalf("health: %s", body)
	}
	resp, err := hc.Get("https://" + addr + "/api/v1/system/info")
	if err != nil || resp.StatusCode != 401 {
		t.Fatalf("protected route: %v %v", resp, err)
	}
	resp.Body.Close()

	token, err := os.ReadFile(filepath.Join(dir, "setup-token"))
	if err != nil || len(strings.TrimSpace(string(token))) < 20 {
		t.Fatalf("setup token: %q %v", token, err)
	}
	for _, f := range []string{"ananas.db", "secret.key"} { // the certificate lives in the database
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("service did not stop")
	}
}
