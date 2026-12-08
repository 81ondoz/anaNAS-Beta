// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/nas"
	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/store"
)

// Reapply sends the shares and exports stored in the database to the host agent, as "Re-apply configuration"
// in the interface does. It is safe to run while the service is up.
func Reapply(ctx context.Context, cfg *Config, w io.Writer) error {
	if cfg.Agent == nil {
		return errors.New("no host agent is configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "ananas.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	ac, err := agentclient.New(agentclient.Config{
		URL: cfg.Agent.URL, CAFile: cfg.Agent.CAFile, CertFile: cfg.Agent.CertFile, KeyFile: cfg.Agent.KeyFile,
	})
	if err != nil {
		return err
	}
	call := func(ctx context.Context, op string, params any) (json.RawMessage, error) {
		raw, err := ac.Call(ctx, "ananas-cli", op, params)
		if err == nil {
			fmt.Fprintf(w, "ok    %s %s\n", op, raw)
		}
		return raw, err
	}
	return nas.Apply(ctx, db, call, true)
}

// Recover lets a locked-out administrator in again: it makes every administrator pending, so the next start of
// the service opens the first run behind a new setup token. Users, shares and settings are untouched.
func Recover(ctx context.Context, cfg *Config, w io.Writer) error {
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "ananas.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	box, err := secrets.LoadOrCreate(filepath.Join(cfg.DataDir, "secret.key"))
	if err != nil {
		return err
	}
	n, err := auth.New(db, box, auth.Options{}).ResetSetup(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%d administrator(s) reset. Restart the service (systemctl restart ananas-api), read the setup token in\n%s and open the interface to create the administrator again.\n",
		n, filepath.Join(cfg.DataDir, "setup-token"))
	return nil
}

// AddAdmin adds an administrator with a generated password and no second factor (the development
// administrator). Only the password goes to out, so it can be redirected into a file unseen; the note goes to
// msg.
func AddAdmin(ctx context.Context, cfg *Config, name string, out, msg io.Writer) error {
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "ananas.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	box, err := secrets.LoadOrCreate(filepath.Join(cfg.DataDir, "secret.key"))
	if err != nil {
		return err
	}
	password, err := auth.New(db, box, auth.Options{}).AddAdmin(ctx, name)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, password)
	fmt.Fprintf(msg, "Administrator %s added without a second factor. Remove it before release.\n", name)
	return nil
}
