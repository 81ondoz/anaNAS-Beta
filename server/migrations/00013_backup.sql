-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the iPhone backup of the module backup. One row per device the host has listed; the
-- versions are the snapshots of the device dataset (no second store), and the backup password is never stored.

CREATE TABLE ios_devices (
    udid             TEXT PRIMARY KEY,              -- exactly as ios.devices.list gives it (case included)
    name             TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    ios_version      TEXT NOT NULL DEFAULT '',
    pool             TEXT NOT NULL DEFAULT '',      -- the NAS pool the user chose; '' until then
    dataset          TEXT NOT NULL DEFAULT '',      -- <pool>/backup/ios/<udid>, once created
    keep             INTEGER NOT NULL DEFAULT 0,    -- versions kept; 0 keeps all
    stale_days       INTEGER NOT NULL DEFAULT 7,    -- backup.ios.stale after this many days without a version; 0 never
    encryption       TEXT NOT NULL DEFAULT '',      -- '', on or off: what anaNAS last set (the device does not say)
    last_job         TEXT,
    last_state       TEXT NOT NULL DEFAULT '',      -- '', starting, or the state of last_job
    last_error       TEXT NOT NULL DEFAULT '',
    last_version     TEXT NOT NULL DEFAULT '',      -- the snapshot of the last successful backup
    last_success_at  INTEGER NOT NULL DEFAULT 0,
    configured_at    INTEGER NOT NULL DEFAULT 0,    -- when a pool was chosen: the start of the stale rule
    stale_sent_at    INTEGER NOT NULL DEFAULT 0,
    first_seen       INTEGER NOT NULL,
    last_seen        INTEGER NOT NULL
);

INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('ios-backup-done', 'backup.ios.done', 'info', 0),
    ('ios-backup-failed', 'backup.ios.failed', 'error', 0),
    ('ios-backup-stale', 'backup.ios.stale', 'warning', 0);

-- +goose Down
DELETE FROM notify_rules WHERE id IN ('ios-backup-done', 'ios-backup-failed', 'ios-backup-stale');
DROP TABLE ios_devices;
