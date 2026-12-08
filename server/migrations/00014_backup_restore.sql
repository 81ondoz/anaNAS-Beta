-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the restore of a version of an iPhone backup to the device. A backup and a restore of one device
-- share last_job and last_state (one job per device); last_kind says which one it was, last_reason why a restore
-- failed (find_my, password, locked, or empty). The backup password of an encrypted backup is never stored.

ALTER TABLE ios_devices ADD COLUMN last_kind TEXT NOT NULL DEFAULT '';   -- '', backup or restore
ALTER TABLE ios_devices ADD COLUMN last_reason TEXT NOT NULL DEFAULT '';

INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('ios-restore-failed', 'backup.ios.restore_failed', 'error', 0);

-- +goose Down
DELETE FROM notify_rules WHERE id = 'ios-restore-failed';
ALTER TABLE ios_devices DROP COLUMN last_reason;
ALTER TABLE ios_devices DROP COLUMN last_kind;
