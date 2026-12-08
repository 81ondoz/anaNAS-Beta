// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/cfgbackup"
	"github.com/81ondoz/ananas/server/internal/store"
	"github.com/81ondoz/ananas/server/internal/system"
)

// Restore puts a configuration backup in place of the database and the secret key: from a file (for
// example the one downloaded from the recovery folder of a cloud account) or from the host
// ("host:latest" or "host:<name>", read through the agent). The passphrase comes from ANANAS_BACKUP_PASSPHRASE
// or the first line of standard input, never from the command line. A database that already has users is
// replaced only with force; the replaced files are kept beside it. Run it with the service stopped.
func Restore(ctx context.Context, cfg *Config, source string, force bool, in io.Reader, w io.Writer) error {
	if source == "" {
		return errors.New("usage: ananas-api restore [-config file] [-force] <file | host:latest | host:<name>>")
	}
	if serving(cfg.Listen) {
		return fmt.Errorf("something answers on %s: stop ananas-api before a restore (systemctl stop ananas-api)", cfg.Listen)
	}
	var data []byte
	var err error
	if name, ok := strings.CutPrefix(source, "host:"); ok {
		data, err = fetchBackup(ctx, cfg, name)
	} else {
		data, err = os.ReadFile(source)
	}
	if err != nil {
		return err
	}
	pass := os.Getenv("ANANAS_BACKUP_PASSPHRASE")
	if pass == "" {
		fmt.Fprint(w, "Backup passphrase: ")
		line, _ := bufio.NewReader(in).ReadString('\n')
		pass = strings.TrimRight(line, "\r\n")
	}
	c, err := cfgbackup.Open(data, []byte(pass))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	dbPath, keyPath := filepath.Join(cfg.DataDir, "ananas.db"), filepath.Join(cfg.DataDir, "secret.key")
	if !force && hasUsers(ctx, dbPath) {
		return errors.New("the current database has users: add -force to replace it (it is kept beside it)")
	}
	// Check the restored database (and bring it to this version's schema) before anything is replaced.
	tmp := dbPath + ".restore"
	_ = os.Remove(tmp)
	if err := os.WriteFile(tmp, c.Database, 0o600); err != nil {
		return err
	}
	db, err := store.Open(ctx, tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("the restored database does not open: %w", err)
	}
	counts := map[string]int{}
	for _, t := range []string{"users", "nas_groups", "shares", "nfs_exports", "cloud_remotes", "cloud_tasks"} {
		var n int
		_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t).Scan(&n)
		counts[t] = n
	}
	if err := system.MarkRestored(ctx, db, time.Now(), filepath.Base(source)); err != nil {
		db.Close()
		_ = os.Remove(tmp)
		return err
	}
	db.Close()
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", keyPath} {
		if _, err := os.Stat(p); err == nil {
			if err := os.Rename(p, p+".pre-restore-"+stamp); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		return err
	}
	_ = os.Remove(tmp + "-wal")
	_ = os.Remove(tmp + "-shm")
	if err := os.WriteFile(keyPath, c.SecretKey, 0o600); err != nil {
		return err
	}
	if err := chownService(cfg.DataDir, dbPath, keyPath); err != nil {
		return err
	}
	fmt.Fprintf(w, "Restored the backup of %s (anaNAS %s): %d users, %d groups, %d shares, %d NFS exports, %d cloud accounts, %d cloud tasks.\n",
		c.Manifest.Created.Format(time.RFC3339), c.Manifest.Version, counts["users"], counts["nas_groups"], counts["shares"],
		counts["nfs_exports"], counts["cloud_remotes"], counts["cloud_tasks"])
	fmt.Fprintln(w, "Start the service (systemctl start ananas-api), then use \"Re-apply configuration\" if the host lost its shares.")
	return nil
}

func hasUsers(ctx context.Context, dbPath string) bool {
	if _, err := os.Stat(dbPath); err != nil {
		return false
	}
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		return true // unreadable: never replaced without force
	}
	defer db.Close()
	var n int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n > 0
}

func fetchBackup(ctx context.Context, cfg *Config, name string) ([]byte, error) {
	if cfg.Agent == nil {
		return nil, errors.New("no agent configured: give the backup as a file")
	}
	ac, err := agentclient.New(agentclient.Config{URL: cfg.Agent.URL, CAFile: cfg.Agent.CAFile, CertFile: cfg.Agent.CertFile, KeyFile: cfg.Agent.KeyFile})
	if err != nil {
		return nil, err
	}
	_, body, err := ac.Fetch(ctx, "restore", "sys.backup.get", map[string]any{"name": name})
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(io.LimitReader(body, 64<<20))
}

// chownService gives the restored files to the service user "ananas" when it exists (the LXC); elsewhere
// (development) they stay with the current user.
func chownService(paths ...string) error {
	u, err := user.Lookup("ananas")
	if err != nil || runtime.GOOS != "linux" {
		return nil
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	for _, p := range paths {
		if err := os.Chown(p, uid, gid); err != nil {
			return err
		}
	}
	return nil
}

// serving tells whether the configured listen address answers, that is the service is still running. A dial,
// not a listen: it needs no privilege for port 443.
func serving(listen string) bool {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
