-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- Interface preferences of a user (language, theme, window positions, widget layout): one opaque JSON object.
CREATE TABLE user_prefs (
    user_id    INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    data       TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);

-- One capacity sample per pool and day (UTC, "2006-01-02"), for the fill trend and its forecast.
CREATE TABLE pool_capacity (
    pool            TEXT    NOT NULL,
    day             TEXT    NOT NULL,
    size_bytes      INTEGER NOT NULL,
    allocated_bytes INTEGER NOT NULL,
    PRIMARY KEY (pool, day)
);

-- +goose Down
DROP TABLE pool_capacity;
DROP TABLE user_prefs;
