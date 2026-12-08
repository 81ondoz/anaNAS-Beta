-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- the ransomware guard disables the interface user linked to a blocked NAS account, an
-- administrator too. blocked_by names the incident, so its release enables exactly the users it disabled and the
-- console recovery (ananas-api recover) enables the administrators again.
ALTER TABLE users ADD COLUMN blocked_by TEXT NOT NULL DEFAULT '';

-- An incident notifies on every channel; the other guard events stay in the event log.
INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('guard-incident', 'guard.incident.opened', 'warning', 0),
    ('guard-apply', 'guard.apply.failed', 'warning', 60);

-- +goose Down
DELETE FROM notify_rules WHERE id IN ('guard-incident', 'guard-apply');
ALTER TABLE users DROP COLUMN blocked_by;
