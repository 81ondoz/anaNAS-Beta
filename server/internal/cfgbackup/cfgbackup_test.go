// SPDX-License-Identifier: AGPL-3.0-only

package cfgbackup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/store"
)

func TestRoundTripAndWrongPassphrase(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(context.Background(), filepath.Join(dir, "ananas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO module_settings (module, enabled) VALUES ('marker', 1)`); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "secret.key")
	_ = os.WriteFile(key, bytes.Repeat([]byte{7}, 32), 0o600)
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if _, err := Create(context.Background(), db, key, "t", []byte("short"), now); err == nil {
		t.Fatal("a short passphrase was accepted")
	}
	data, err := Create(context.Background(), db, key, "0.9.0", []byte("a long passphrase!"), now)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("SQLite format")) || bytes.Contains(data, []byte("marker")) {
		t.Fatal("the backup is not encrypted")
	}
	if _, err := Open(data, []byte("another passphrase")); err != ErrPassphrase {
		t.Fatalf("wrong passphrase: %v", err)
	}
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-5] ^= 1
	if _, err := Open(tampered, []byte("a long passphrase!")); err == nil {
		t.Fatal("a changed backup was opened")
	}
	c, err := Open(data, []byte("a long passphrase!"))
	if err != nil || c.Manifest.Version != "0.9.0" || !bytes.Equal(c.SecretKey, bytes.Repeat([]byte{7}, 32)) || !bytes.HasPrefix(c.Database, []byte("SQLite format 3")) {
		t.Fatalf("open: %v %+v", err, c.Manifest)
	}
	if Name(now) != "ananas-config-20261117T100000Z.anb" {
		t.Fatal(Name(now))
	}
}

// A header with t=0 or m=0 is refused before argon2 runs: argon2.IDKey panics on t=0.
func TestZeroCostHeaderIsRefused(t *testing.T) {
	salt := `"AAAAAAAAAAAAAAAAAAAAAA=="`
	nonce := `"AAAAAAAAAAAAAAAA"`
	for _, h := range []string{
		`{"kdf":"argon2id","t":0,"m":65536,"p":1,"salt":` + salt + `,"nonce":` + nonce + `}`,
		`{"kdf":"argon2id","t":1,"m":0,"p":1,"salt":` + salt + `,"nonce":` + nonce + `}`,
	} {
		if _, err := Open([]byte(magic+h+"\nsealed"), []byte("a long passphrase!")); err == nil || err.Error() != "damaged backup header" {
			t.Fatalf("%s: %v", h, err)
		}
	}
}
