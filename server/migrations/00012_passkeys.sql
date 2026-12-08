-- SPDX-License-Identifier: AGPL-3.0-only
-- +goose Up
-- passkeys (WebAuthn) and the phones enrolled for the QR sign-in approval.

-- webauthn_handle is the random user handle of the passkeys of a user (never the name or the id).
ALTER TABLE users ADD COLUMN webauthn_handle BLOB;

CREATE TABLE passkeys (
    id             INTEGER PRIMARY KEY,
    user_id        INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    credential_id  BLOB    NOT NULL UNIQUE,
    public_key     BLOB    NOT NULL,              -- PKIX DER
    alg            INTEGER NOT NULL,              -- COSE algorithm: -7 ES256, -8 EdDSA, -257 RS256
    sign_count     INTEGER NOT NULL DEFAULT 0,
    name           TEXT    NOT NULL,
    created_at     INTEGER NOT NULL,
    last_used_at   INTEGER
);
CREATE INDEX passkeys_user ON passkeys (user_id);

-- A phone that approves sign-ins: its ECDSA P-256 key lives in the phone's browser (WebCrypto, not extractable).
CREATE TABLE approval_devices (
    id            INTEGER PRIMARY KEY,
    user_id       INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name          TEXT    NOT NULL,
    public_key    BLOB    NOT NULL,               -- PKIX DER
    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER
);
CREATE INDEX approval_devices_user ON approval_devices (user_id);

-- An ACME certificate that could not be issued or renewed is put back by nothing: the user must look.
INSERT INTO notify_rules (id, pattern, min_severity, rate_minutes) VALUES
    ('network-certificate', 'network.certificate.failed', 'warning', 0);

-- +goose Down
DELETE FROM notify_rules WHERE id = 'network-certificate';
DROP TABLE approval_devices;
DROP TABLE passkeys;
ALTER TABLE users DROP COLUMN webauthn_handle;
