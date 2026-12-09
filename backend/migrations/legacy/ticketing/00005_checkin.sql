-- +goose Up
-- Check-in setup of spec 03 §4.1, §4.2 (plan tickets-qr-and-checkin Task 5): the gates of a show and the gate
-- devices (enroll code, device token, device public key). Both are owned by ticketing (internal/checkin); a show
-- id is any uuid staff give (no lookup in catalog), so a show with no ticket yet can have gates and devices.
--
-- checkin_gate: allowed_ticket_type_ids / allowed_zone_codes empty = every ticket type / every zone (the
-- device's SAI KHU check, spec 03 §4.5).
-- checkin_device: PENDING (enroll code issued, 15 min) → ACTIVE (enrolled: token + public key) → REVOKED
-- (staff) or EXPIRED. enroll_code_hash and token_hash are SHA-256 of the code / token: neither is stored.
-- gate_id is set null when its gate is deleted, which the API allows only when no PENDING / ACTIVE device
-- is on it (the CHECK keeps a live device on a gate).
CREATE TABLE ticketing.checkin_gate (
  id                      uuid PRIMARY KEY,
  show_id                 uuid NOT NULL,
  name                    text NOT NULL CHECK (length(name) BETWEEN 1 AND 60),
  allowed_ticket_type_ids uuid[] NOT NULL DEFAULT '{}',
  allowed_zone_codes      text[] NOT NULL DEFAULT '{}',
  created_at              timestamptz NOT NULL DEFAULT now(),
  updated_at              timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX checkin_gate_show_name ON ticketing.checkin_gate (show_id, lower(name));

CREATE TABLE ticketing.checkin_device (
  id                 uuid PRIMARY KEY,
  label              text NOT NULL CHECK (length(label) BETWEEN 1 AND 40),
  show_id            uuid NOT NULL,
  gate_id            uuid REFERENCES ticketing.checkin_gate (id) ON DELETE SET NULL,
  status             text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'ACTIVE', 'REVOKED', 'EXPIRED')),
  enroll_code_hash   bytea CHECK (length(enroll_code_hash) = 32),
  enroll_expires_at  timestamptz,
  token_hash         bytea CHECK (length(token_hash) = 32),
  device_public_key  jsonb,
  expires_at         timestamptz,
  created_by         uuid NOT NULL,
  created_at         timestamptz NOT NULL DEFAULT now(),
  enrolled_by        uuid,
  enrolled_at        timestamptz,
  revoked_by         uuid,
  revoked_at         timestamptz,
  revoked_reason     text,
  last_seen_at       timestamptz,
  last_sync_seq      bigint,
  pending_scan_count integer,
  app_version        text,
  user_agent         text,
  battery_level      smallint CHECK (battery_level BETWEEN 0 AND 100),
  CHECK (gate_id IS NOT NULL OR status IN ('REVOKED', 'EXPIRED')),
  CHECK (status <> 'ACTIVE' OR (token_hash IS NOT NULL AND device_public_key IS NOT NULL AND expires_at IS NOT NULL))
);
CREATE UNIQUE INDEX checkin_device_enroll_code ON ticketing.checkin_device (enroll_code_hash) WHERE status = 'PENDING';
CREATE UNIQUE INDEX checkin_device_token ON ticketing.checkin_device (token_hash);
CREATE INDEX checkin_device_show ON ticketing.checkin_device (show_id, created_at);
CREATE INDEX checkin_device_gate ON ticketing.checkin_device (gate_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON ticketing.checkin_gate, ticketing.checkin_device TO svc_ticketing;

-- +goose Down
DROP TABLE IF EXISTS ticketing.checkin_device, ticketing.checkin_gate;
