-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the second factor is optional. totp_secret is the active secret (NULL when off) and totp_pending the
-- secret of an enrolment not yet confirmed with a code. For an administrator totp_confirmed keeps meaning
-- "first run completed".
ALTER TABLE users ADD COLUMN totp_pending BLOB;

-- +goose Down
ALTER TABLE users DROP COLUMN totp_pending;
