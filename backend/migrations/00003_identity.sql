-- +goose Up
-- Identity tables (spec 04 §4.6): customer, session, otp_challenge. Only the columns the API uses.
-- ids come from the application (UUIDv7); gen_random_uuid() is the fallback default.
CREATE EXTENSION IF NOT EXISTS citext;

CREATE TABLE customer (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email             citext UNIQUE,
  email_verified_at timestamptz,
  phone             text UNIQUE,
  phone_verified_at timestamptz,
  google_sub        text UNIQUE,
  full_name         text,
  date_of_birth     date,
  gender            text CHECK (gender IN ('male','female','other','undisclosed')),
  locale            text NOT NULL DEFAULT 'vi',
  status            text NOT NULL DEFAULT 'active' CHECK (status IN ('active','locked','deletion_pending','deleted')),
  deleted_at        timestamptz,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT customer_has_identifier
    CHECK (status = 'deleted' OR email IS NOT NULL OR phone IS NOT NULL OR google_sub IS NOT NULL)
);

CREATE TABLE session (
  id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  subject_type        text NOT NULL CHECK (subject_type IN ('customer','staff')),
  subject_id          uuid NOT NULL,
  family_id           uuid NOT NULL,
  refresh_token_hash  bytea NOT NULL UNIQUE,
  rotated_at          timestamptz,
  parent_session_id   uuid,
  auth_method         text NOT NULL CHECK (auth_method IN ('otp_email','otp_sms','google','password_totp')),
  step_up_at          timestamptz,
  user_agent          text,
  ip                  inet,
  last_used_at        timestamptz NOT NULL DEFAULT now(),
  expires_at          timestamptz NOT NULL,
  absolute_expires_at timestamptz NOT NULL,
  revoked_at          timestamptz,
  revoke_reason       text CHECK (revoke_reason IN ('logout','logout_all','reuse_detected','admin','expired')),
  created_at          timestamptz NOT NULL DEFAULT now(),
  updated_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX session_subject_active ON session (subject_type, subject_id) WHERE revoked_at IS NULL;
CREATE INDEX session_family ON session (family_id);

CREATE TABLE otp_challenge (
  id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  channel            text NOT NULL CHECK (channel IN ('email','sms')),
  destination_hash   bytea NOT NULL,
  destination_masked text NOT NULL,
  purpose            text NOT NULL CHECK (purpose IN ('login','verify_phone','verify_email','change_contact','deletion_confirm')),
  customer_id        uuid REFERENCES customer(id),
  code_hash          bytea NOT NULL,
  attempts           int NOT NULL DEFAULT 0,
  max_attempts       int NOT NULL DEFAULT 5,
  expires_at         timestamptz NOT NULL,
  consumed_at        timestamptz,
  ip                 inet,
  user_agent         text,
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX otp_challenge_dest ON otp_challenge (destination_hash, created_at DESC);

-- +goose Down
SELECT 1;
