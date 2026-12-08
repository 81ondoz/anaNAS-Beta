-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the first run reopened by ananas-api recover sets the password and second factor of an
-- administrator again in place instead of deleting it and creating a new one, so its NAS account, its shares and
-- its history stay linked. setup_pending marks the administrator the first run is setting up: 1 a new one it
-- created (replaced by the next attempt with another name), 2 an existing one it is setting again (left as it was).
ALTER TABLE users ADD COLUMN setup_pending INTEGER NOT NULL DEFAULT 0;
UPDATE users SET setup_pending = 1
    WHERE role = 'admin' AND totp_confirmed = 0 AND nas_uid IS NULL AND last_login_at IS NULL;

-- +goose Down
ALTER TABLE users DROP COLUMN setup_pending;
