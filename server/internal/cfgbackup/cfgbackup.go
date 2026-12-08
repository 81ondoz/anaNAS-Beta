// SPDX-License-Identifier: AGPL-3.0-only

// Package cfgbackup is the encrypted configuration backup: the database and the secret key of the
// backend in one file, encrypted with a key derived from the user's passphrase, so the LXC can be destroyed and
// rebuilt from a copy kept on the host, on the pool or in the cloud.
//
// Format: "ANANASBK1\n", then a JSON header line {kdf parameters, salt, nonce}, then AES-256-GCM of a gzip tar
// with ananas.db, secret.key and manifest.json; the header is the additional data, so it cannot be changed.
package cfgbackup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/argon2"
)

const magic = "ANANASBK1\n"

// MinPassphrase is the shortest passphrase accepted.
const MinPassphrase = 12

// ErrPassphrase is returned when the passphrase does not open the backup (or the file was altered).
var ErrPassphrase = errors.New("wrong passphrase or damaged backup")

type header struct {
	KDF     string `json:"kdf"`
	Time    uint32 `json:"t"`
	Memory  uint32 `json:"m"`
	Threads uint8  `json:"p"`
	Salt    []byte `json:"salt"`
	Nonce   []byte `json:"nonce"`
}

// Manifest describes a backup.
type Manifest struct {
	Version string    `json:"version"`
	Created time.Time `json:"created"`
}

// Contents are the files of a backup.
type Contents struct {
	Manifest  Manifest
	Database  []byte
	SecretKey []byte
}

// Name is the file name of a backup taken at t (the agent accepts only this form).
func Name(t time.Time) string { return "ananas-config-" + t.UTC().Format("20060102T150405Z") + ".anb" }

// Create takes a consistent copy of the database (VACUUM INTO) and seals it with the secret key.
func Create(ctx context.Context, db *sql.DB, keyFile, version string, passphrase []byte, now time.Time) ([]byte, error) {
	if len(passphrase) < MinPassphrase {
		return nil, fmt.Errorf("the passphrase has fewer than %d characters", MinPassphrase)
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(filepath.Dir(keyFile), fmt.Sprintf(".backup-%d.db", now.UnixNano()))
	defer os.Remove(tmp)
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return nil, fmt.Errorf("copy of the database: %w", err)
	}
	dbData, err := os.ReadFile(tmp)
	if err != nil {
		return nil, err
	}
	man, _ := json.Marshal(Manifest{Version: version, Created: now.UTC()})
	var plain bytes.Buffer
	gz := gzip.NewWriter(&plain)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		data []byte
	}{{"manifest.json", man}, {"ananas.db", dbData}, {"secret.key", key}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.data)), ModTime: now}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	h := header{KDF: "argon2id", Time: 3, Memory: 64 * 1024, Threads: 4, Salt: random(16), Nonce: random(12)}
	hdr, _ := json.Marshal(h)
	aead, err := newAEAD(passphrase, h)
	if err != nil {
		return nil, err
	}
	out := append([]byte(magic), append(hdr, '\n')...)
	return aead.Seal(out, h.Nonce, plain.Bytes(), hdr), nil
}

// Open decrypts a backup and returns its files.
func Open(data, passphrase []byte) (*Contents, error) {
	if !bytes.HasPrefix(data, []byte(magic)) {
		return nil, errors.New("not an anaNAS configuration backup")
	}
	r := bufio.NewReader(bytes.NewReader(data[len(magic):]))
	hdr, err := r.ReadBytes('\n')
	if err != nil {
		return nil, errors.New("damaged backup header")
	}
	hdr = hdr[:len(hdr)-1]
	var h header
	if json.Unmarshal(hdr, &h) != nil || h.KDF != "argon2id" || len(h.Salt) != 16 || len(h.Nonce) != 12 ||
		h.Memory > 1<<20 || h.Memory == 0 || h.Time > 16 || h.Time == 0 || h.Threads == 0 { // t=0 makes argon2 panic
		return nil, errors.New("damaged backup header")
	}
	sealed, _ := io.ReadAll(r)
	aead, err := newAEAD(passphrase, h)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, h.Nonce, sealed, hdr)
	if err != nil {
		return nil, ErrPassphrase
	}
	gz, err := gzip.NewReader(bytes.NewReader(plain))
	if err != nil {
		return nil, err
	}
	c := &Contents{}
	tr := tar.NewReader(gz)
	for {
		f, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(tr, 1<<30))
		if err != nil {
			return nil, err
		}
		switch f.Name {
		case "manifest.json":
			_ = json.Unmarshal(data, &c.Manifest)
		case "ananas.db":
			c.Database = data
		case "secret.key":
			c.SecretKey = data
		}
	}
	if len(c.Database) == 0 || len(c.SecretKey) == 0 {
		return nil, errors.New("the backup lacks the database or the secret key")
	}
	return c, nil
}

func newAEAD(passphrase []byte, h header) (cipher.AEAD, error) {
	block, err := aes.NewCipher(argon2.IDKey(passphrase, h.Salt, h.Time, h.Memory, h.Threads, 32))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}
