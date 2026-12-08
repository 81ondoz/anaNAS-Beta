-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- default notification rules of the module network. A change nobody confirmed and a change its own check
-- refused were both put back by the host; the shares that could not follow a confirmed change keep the old limits.
INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('network-expired', 'network.change.expired', 'warning', 0),
    ('network-failed', 'network.change.failed', 'warning', 0),
    ('network-shares', 'network.shares.failed', 'warning', 0);

-- +goose Down
DELETE FROM notify_rules WHERE id IN ('network-expired', 'network-failed', 'network-shares');
