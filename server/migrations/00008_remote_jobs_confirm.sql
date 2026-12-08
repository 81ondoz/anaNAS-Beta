-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- a backend job can track a job of the agent; a session remembers when the user last
-- confirmed with the password or a second-factor code.
ALTER TABLE jobs ADD COLUMN remote_id TEXT;
ALTER TABLE sessions ADD COLUMN confirmed_at INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE sessions DROP COLUMN confirmed_at;
ALTER TABLE jobs DROP COLUMN remote_id;
