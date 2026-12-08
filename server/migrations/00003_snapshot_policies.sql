-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- Scheduled snapshots: one policy per dataset, retention counts per class (0 = class off).
CREATE TABLE snapshot_policies (
    dataset    TEXT    PRIMARY KEY,
    recursive  INTEGER NOT NULL,
    enabled    INTEGER NOT NULL,
    hourly     INTEGER NOT NULL,
    daily      INTEGER NOT NULL,
    weekly     INTEGER NOT NULL,
    monthly    INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

-- +goose Down
DROP TABLE snapshot_policies;
