-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- Times are Unix milliseconds (UTC). Booleans are 0/1.

CREATE TABLE users (
    id              INTEGER PRIMARY KEY,
    username        TEXT    NOT NULL UNIQUE,
    role            TEXT    NOT NULL CHECK (role IN ('admin', 'user')),
    password_hash   TEXT    NOT NULL,              -- Argon2id, PHC string
    totp_secret     BLOB,                          -- sealed with the secret key file; NULL when TOTP is off
    totp_confirmed  INTEGER NOT NULL DEFAULT 0,
    totp_last_step  INTEGER NOT NULL DEFAULT 0,    -- last accepted time step, against code replay
    failed_logins   INTEGER NOT NULL DEFAULT 0,
    locked_until    INTEGER NOT NULL DEFAULT 0,
    disabled        INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    last_login_at   INTEGER
);

CREATE TABLE recovery_codes (
    id        INTEGER PRIMARY KEY,
    user_id   INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code_hash TEXT    NOT NULL,                    -- SHA-256 of a random 60-bit code
    used_at   INTEGER
);
CREATE INDEX recovery_codes_user ON recovery_codes (user_id);

CREATE TABLE sessions (
    token_hash   TEXT    PRIMARY KEY,              -- SHA-256 of the cookie value
    user_id      INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    csrf_token   TEXT    NOT NULL,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL,                 -- absolute lifetime
    remote       TEXT    NOT NULL DEFAULT '',
    user_agent   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions (user_id);

CREATE TABLE jobs (
    id          TEXT    PRIMARY KEY,
    kind        TEXT    NOT NULL,
    state       TEXT    NOT NULL CHECK (state IN
                    ('queued', 'running', 'succeeded', 'failed', 'cancelled', 'interrupted')),
    title       TEXT    NOT NULL DEFAULT '',
    progress    INTEGER NOT NULL DEFAULT 0 CHECK (progress BETWEEN 0 AND 100),
    message     TEXT    NOT NULL DEFAULT '',
    params      TEXT    NOT NULL DEFAULT '{}',     -- JSON
    result      TEXT,                              -- JSON
    error       TEXT    NOT NULL DEFAULT '',
    created_by  TEXT    NOT NULL,
    created_at  INTEGER NOT NULL,
    started_at  INTEGER,
    finished_at INTEGER
);
CREATE INDEX jobs_state ON jobs (state, created_at);
CREATE INDEX jobs_created ON jobs (created_at);

CREATE TABLE job_logs (
    job_id  TEXT    NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    seq     INTEGER NOT NULL,
    time    INTEGER NOT NULL,
    level   TEXT    NOT NULL CHECK (level IN ('info', 'warning', 'error')),
    message TEXT    NOT NULL,
    PRIMARY KEY (job_id, seq)
);

CREATE TABLE events (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    time    INTEGER NOT NULL,
    level   TEXT    NOT NULL CHECK (level IN ('info', 'warning', 'error')),
    kind    TEXT    NOT NULL,                      -- for example auth.login, job.failed, agent.down
    actor   TEXT    NOT NULL DEFAULT '',           -- web user, or "system"
    message TEXT    NOT NULL,
    data    TEXT    NOT NULL DEFAULT '{}'          -- JSON
);
CREATE INDEX events_time ON events (time);

-- +goose Down
DROP TABLE events;
DROP TABLE job_logs;
DROP TABLE jobs;
DROP TABLE sessions;
DROP TABLE recovery_codes;
DROP TABLE users;
