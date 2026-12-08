// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/cfgbackup"
	"github.com/81ondoz/ananas/server/internal/store"
)

func TestRestoreRebuildsTheDataDirectory(t *testing.T) {
	ctx := context.Background()
	old := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(old, "ananas.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users (username, role, password_hash, created_at) VALUES ('alice', 'admin', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(old, "secret.key")
	_ = os.WriteFile(key, bytes.Repeat([]byte{9}, 32), 0o600)
	data, err := cfgbackup.Create(ctx, db, key, "0.9.0", []byte("a long passphrase!"), time.Now())
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "b.anb")
	_ = os.WriteFile(file, data, 0o600)

	cfg := &Config{DataDir: t.TempDir()}
	var out bytes.Buffer
	if err := Restore(ctx, cfg, file, false, strings.NewReader("wrong passphrase!\n"), &out); err == nil {
		t.Fatal("a wrong passphrase restored")
	}
	if err := Restore(ctx, cfg, file, false, strings.NewReader("a long passphrase!\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "1 users") {
		t.Fatalf("summary: %s", out.String())
	}
	if k, _ := os.ReadFile(filepath.Join(cfg.DataDir, "secret.key")); !bytes.Equal(k, bytes.Repeat([]byte{9}, 32)) {
		t.Fatal("the secret key was not restored")
	}
	// Over a database with users, only with force; the replaced one is kept.
	if err := Restore(ctx, cfg, file, false, strings.NewReader("a long passphrase!\n"), &out); err == nil {
		t.Fatal("a database with users was replaced without force")
	}
	if err := Restore(ctx, cfg, file, true, strings.NewReader("a long passphrase!\n"), &out); err != nil {
		t.Fatal(err)
	}
	if kept, _ := filepath.Glob(filepath.Join(cfg.DataDir, "ananas.db.pre-restore-*")); len(kept) != 1 {
		t.Fatalf("kept: %v", kept)
	}
}

func TestRestoreRefusesWhileTheServiceRuns(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	for _, addr := range []string{l.Addr().String(), "0.0.0.0:" + port, ":" + port} {
		cfg := &Config{DataDir: t.TempDir(), Listen: addr}
		err := Restore(context.Background(), cfg, "missing.anb", false, strings.NewReader(""), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "stop ananas-api") {
			t.Errorf("%s: %v", addr, err)
		}
	}
}
