-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- (invariant 11,): a database that never applied refuses Samba, NFS and account writes over a host
-- that has anaNAS state until it is restored or the user adopts the host. A database that already holds what it
-- applied (shares, groups, NAS users, or counters that moved) is the host's own: it is marked adopted here.
INSERT INTO system_kv (key, value)
SELECT 'host_adopted', '1'
WHERE EXISTS (SELECT 1 FROM shares)
   OR EXISTS (SELECT 1 FROM nas_groups)
   OR EXISTS (SELECT 1 FROM users WHERE nas_uid IS NOT NULL)
   OR EXISTS (SELECT 1 FROM id_counters WHERE next > 2000)
ON CONFLICT(key) DO NOTHING;

-- +goose Down
DELETE FROM system_kv WHERE key = 'host_adopted';
