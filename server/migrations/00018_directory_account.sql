-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- an interface user made at the first sign-in of a directory (domain) account keeps that account,
-- WORKGROUP\name as the directory spells it. NULL for every local user. Unique whatever the case, as Windows names.
ALTER TABLE users ADD COLUMN directory_account TEXT;
CREATE UNIQUE INDEX users_directory_account ON users (directory_account COLLATE NOCASE) WHERE directory_account IS NOT NULL;

-- +goose Down
DROP INDEX users_directory_account;
ALTER TABLE users DROP COLUMN directory_account;
