-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- NAS accounts, shares and exports: the desired state the backend sends to the host agent.

-- UID of the host account of a NAS user; NULL for a user who only signs in to the interface.
ALTER TABLE users ADD COLUMN nas_uid INTEGER;

CREATE TABLE nas_groups (
    name TEXT PRIMARY KEY
);

CREATE TABLE user_groups (
    user_id    INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    group_name TEXT    NOT NULL REFERENCES nas_groups (name) ON DELETE CASCADE,
    PRIMARY KEY (user_id, group_name)
);

-- config is the share or export as the agent contract describes it (JSON), stored whole.
CREATE TABLE shares (
    name    TEXT PRIMARY KEY COLLATE NOCASE,
    dataset TEXT NOT NULL,
    config  TEXT NOT NULL
);

CREATE TABLE nfs_exports (
    dataset TEXT PRIMARY KEY,
    config  TEXT NOT NULL
);

-- +goose Down
DROP TABLE nfs_exports;
DROP TABLE shares;
DROP TABLE user_groups;
DROP TABLE nas_groups;
ALTER TABLE users DROP COLUMN nas_uid;
