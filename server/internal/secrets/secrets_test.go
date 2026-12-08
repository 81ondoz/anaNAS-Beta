// SPDX-License-Identifier: AGPL-3.0-only

package secrets

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	box, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	sealed := box.Seal([]byte("hello"), "totp:alice")
	if bytes.Contains(sealed, []byte("hello")) {
		t.Fatal("plaintext visible")
	}
	got, err := box.Open(sealed, "totp:alice")
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := box.Open(sealed, "totp:bob"); err == nil {
		t.Fatal("opened with another context")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := box.Open(sealed, "totp:alice"); err == nil {
		t.Fatal("tampered value opened")
	}

	// The key file is reused, and another key cannot open the value.
	again, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := again.Open(box.Seal([]byte("x"), "c"), "c"); err != nil || string(got) != "x" {
		t.Fatalf("reloaded key: %q, %v", got, err)
	}
	other, _ := LoadOrCreate(filepath.Join(t.TempDir(), "other.key"))
	if _, err := other.Open(box.Seal([]byte("x"), "c"), "c"); err == nil {
		t.Fatal("opened with another key")
	}
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(path); err == nil {
		t.Fatal("short key accepted")
	}
}
