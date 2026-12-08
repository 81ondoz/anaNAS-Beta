// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/store"
)

func TestRetention(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	day := 24 * time.Hour.Milliseconds()
	ms := now.UnixMilli()
	for _, q := range []string{
		`INSERT INTO users (id, username, role, password_hash, created_at) VALUES (1, 'u', 'user', 'x', 0)`,
		`INSERT INTO sessions (token_hash, user_id, csrf_token, created_at, last_seen_at, expires_at) VALUES
			('expired', 1, 'c', 0, ?1, ?1 - 1), ('idle', 1, 'c', 0, ?1 - 2 * 3600000, ?1 + 3600000), ('live', 1, 'c', 0, ?1, ?1 + 3600000)`,
		`INSERT INTO events (time, level, kind, message) VALUES (?1 - 181 * ?2, 'info', 'x', 'old'), (?1, 'info', 'x', 'new')`,
	} {
		if _, err := db.Exec(q, ms, day); err != nil {
			t.Fatal(q, err)
		}
	}
	h := hub.New()
	if err := prune(ctx, now, db, jobs.New(db, h, 1), eventlog.New(db, h), auth.New(db, nil, auth.Options{})); err != nil {
		t.Fatal(err)
	}
	var sessions, events int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions)
	_ = db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&events)
	if sessions != 1 || events != 1 {
		t.Fatalf("kept %d sessions and %d events, want 1 and 1", sessions, events)
	}
}
