// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/logs"
	"github.com/81ondoz/ananas/server/internal/notifications"
)

// prune applies the retention of the logs module settings once (the container disk is 8 GB).
func prune(ctx context.Context, now time.Time, db *sql.DB, jm *jobs.Manager, events *eventlog.Log, a *auth.Service) error {
	cutoff := now.Add(-logs.Retention(ctx, db))
	if err := jm.Prune(ctx, cutoff); err != nil {
		return err
	}
	if err := notifications.Prune(ctx, db, cutoff); err != nil {
		return err
	}
	if err := events.Prune(ctx, cutoff); err != nil {
		return err
	}
	return a.PruneSessions(ctx)
}

// retentionLoop prunes at start and then every hour until ctx is cancelled.
func retentionLoop(ctx context.Context, db *sql.DB, jm *jobs.Manager, events *eventlog.Log, a *auth.Service, log *slog.Logger) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if err := prune(ctx, time.Now(), db, jm, events, a); err != nil && ctx.Err() == nil {
			log.Warn("retention failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
