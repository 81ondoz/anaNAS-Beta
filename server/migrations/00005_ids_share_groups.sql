-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- UIDs and GIDs are chosen here from counters that only grow; a number is never handed out twice.
-- every share has two host groups, <share>-rw and <share>-ro, with their own GIDs.
CREATE TABLE id_counters (
    kind TEXT PRIMARY KEY CHECK (kind IN ('uid', 'gid')),
    next INTEGER NOT NULL
);
-- Numbers already given by the host before contract 1.3 are skipped.
INSERT INTO id_counters (kind, next) VALUES
    ('uid', MAX(2000, COALESCE((SELECT MAX(nas_uid) + 1 FROM users), 2000))),
    ('gid', 2000);

ALTER TABLE nas_groups ADD COLUMN gid INTEGER;
ALTER TABLE shares ADD COLUMN rw_gid INTEGER;
ALTER TABLE shares ADD COLUMN ro_gid INTEGER;
-- The supplementary groups last applied to the host account, as a JSON list: a change ends the SMB sessions.
ALTER TABLE users ADD COLUMN host_groups TEXT;
-- Shares stored before used bare names: none exists on a deployed instance, drop any left in development.
DELETE FROM shares;

-- +goose Down
ALTER TABLE users DROP COLUMN host_groups;
ALTER TABLE shares DROP COLUMN ro_gid;
ALTER TABLE shares DROP COLUMN rw_gid;
ALTER TABLE nas_groups DROP COLUMN gid;
DROP TABLE id_counters;
