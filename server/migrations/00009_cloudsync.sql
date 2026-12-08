-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the Cloud app. The credentials stay on the host: a remote row holds only
-- what the interface shows. A task row keeps the definition sent to the agent (spec) and the scheduling state.
CREATE TABLE cloud_remotes (
    id          TEXT PRIMARY KEY,
    type        TEXT NOT NULL,
    label       TEXT NOT NULL,
    recovery    INTEGER NOT NULL DEFAULT 0,
    warned_at   INTEGER NOT NULL DEFAULT 0,
    created_at  INTEGER NOT NULL
);
CREATE TABLE cloud_tasks (
    id               TEXT PRIMARY KEY,
    label            TEXT NOT NULL,
    remote           TEXT NOT NULL REFERENCES cloud_remotes (id),
    dataset          TEXT NOT NULL,
    spec             TEXT NOT NULL,
    schedule_minutes INTEGER NOT NULL DEFAULT 0,
    enabled          INTEGER NOT NULL DEFAULT 1,
    disabled_reason  TEXT NOT NULL DEFAULT '',
    dry_run_ok       INTEGER NOT NULL DEFAULT 0,
    last_job         TEXT,
    last_run_at      INTEGER NOT NULL DEFAULT 0,
    last_state       TEXT NOT NULL DEFAULT '',
    last_error       TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL,
    created_at       INTEGER NOT NULL
);
CREATE TABLE cloud_conflicts (
    task        TEXT NOT NULL REFERENCES cloud_tasks (id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    found_at    INTEGER NOT NULL,
    resolved_at INTEGER,
    PRIMARY KEY (task, path)
);
-- The configuration backup: one row, the passphrase sealed with the secret key.
CREATE TABLE config_backup (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    passphrase  BLOB,
    last_name   TEXT NOT NULL DEFAULT '',
    last_at     INTEGER NOT NULL DEFAULT 0,
    last_error  TEXT NOT NULL DEFAULT '',
    last_upload TEXT NOT NULL DEFAULT ''
);
INSERT INTO config_backup (id) VALUES (1);

-- +goose Down
DROP TABLE config_backup;
DROP TABLE cloud_conflicts;
DROP TABLE cloud_tasks;
DROP TABLE cloud_remotes;
