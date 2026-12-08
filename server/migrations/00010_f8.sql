-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- notifications, monitoring state, SMART history.

-- A channel is one way out (e-mail, Telegram, ntfy, webhook). config holds what the interface shows; secret is
-- the password, bot token, access token or HMAC key, sealed with the secret key and never returned.
CREATE TABLE notify_channels (
    id          TEXT PRIMARY KEY,
    type        TEXT NOT NULL,
    label       TEXT NOT NULL,
    config      TEXT NOT NULL DEFAULT '{}',
    secret      BLOB,
    enabled     INTEGER NOT NULL DEFAULT 1,
    last_sent   INTEGER NOT NULL DEFAULT 0,
    last_error  TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
-- A rule matches an event type (exact, a prefix ending with a dot, or *) at or above a severity.
CREATE TABLE notify_rules (
    id            TEXT PRIMARY KEY,
    pattern       TEXT NOT NULL,
    min_severity  TEXT NOT NULL,
    channels      TEXT NOT NULL DEFAULT '[]',
    enabled       INTEGER NOT NULL DEFAULT 1,
    rate_minutes  INTEGER NOT NULL DEFAULT 0,
    last_sent     INTEGER NOT NULL DEFAULT 0
);
INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('pool-degraded', 'storage.pool.degraded', 'warning', 0),
    ('disk-removed', 'storage.disk.removed', 'warning', 0),
    ('smart-worse', 'storage.smart.worse', 'warning', 0),
    ('pool-capacity', 'storage.pool.capacity', 'warning', 0),
    ('scrub-errors', 'storage.scrub.errors', 'warning', 0),
    ('temperature', 'system.temperature.high', 'warning', 60),
    ('backup-failed', 'cloudsync.backup.failed', 'error', 0),
    ('sync-failed', 'cloudsync.sync.failed', 'warning', 60),
    ('cloud-session', 'cloudsync.session.', 'warning', 0),
    ('sign-in', 'auth.locked', 'warning', 15),
    ('drift', 'system.drift.detected', 'warning', 0),
    ('certificate', 'system.certificate.expiring', 'warning', 0),
    ('ups', 'system.ups.', 'warning', 0),
    ('update', 'system.update.available', 'info', 0);
-- One delivery per event and channel.
CREATE TABLE notify_deliveries (
    event_id    INTEGER NOT NULL,
    channel     TEXT NOT NULL,
    state       TEXT NOT NULL,
    attempts    INTEGER NOT NULL DEFAULT 0,
    error       TEXT NOT NULL DEFAULT '',
    at          INTEGER NOT NULL,
    PRIMARY KEY (event_id, channel)
);
-- The notification centre: one item per event a rule matched, read or unread per user.
CREATE TABLE notifications (
    event_id    INTEGER PRIMARY KEY,
    time        INTEGER NOT NULL
);
CREATE TABLE notification_reads (
    event_id    INTEGER NOT NULL REFERENCES notifications (event_id) ON DELETE CASCADE,
    username    TEXT NOT NULL,
    PRIMARY KEY (event_id, username)
);

-- State the loops of the system module keep (last eid, pool states, drift), and its host configuration (UPS,
-- spindown). secret is sealed with the secret key.
CREATE TABLE system_kv (
    key     TEXT PRIMARY KEY,
    value   TEXT NOT NULL,
    secret  BLOB
);
-- One SMART sample per disk and day.
CREATE TABLE smart_history (
    disk  TEXT NOT NULL,
    day   TEXT NOT NULL,
    data  TEXT NOT NULL,
    PRIMARY KEY (disk, day)
);

-- +goose Down
DROP TABLE smart_history;
DROP TABLE system_kv;
DROP TABLE notification_reads;
DROP TABLE notifications;
DROP TABLE notify_deliveries;
DROP TABLE notify_rules;
DROP TABLE notify_channels;
