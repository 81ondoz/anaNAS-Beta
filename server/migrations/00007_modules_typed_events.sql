-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- one row per module that has a feature switch or a settings document (JSON, validated by the module).
CREATE TABLE module_settings (
    module   TEXT    PRIMARY KEY,
    enabled  INTEGER NOT NULL DEFAULT 1,
    settings TEXT                                   -- NULL: the module's defaults
);

-- typed events {type, actor, object, severity, data}; type is the old kind, severity the old level.
-- The object is what the event is about, for example share/Team; empty for events about no single object.
ALTER TABLE events ADD COLUMN object_type TEXT NOT NULL DEFAULT '';
ALTER TABLE events ADD COLUMN object_id   TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE events DROP COLUMN object_id;
ALTER TABLE events DROP COLUMN object_type;
DROP TABLE module_settings;
