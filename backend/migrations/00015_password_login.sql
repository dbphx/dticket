-- +goose Up
-- goose runs this in one transaction: SET LOCAL ends with it. A busy table must not make the ALTERs queue
-- (and block every reader behind them) for long: give up after 5 s and let the deploy retry.
SET LOCAL lock_timeout = '5s';

-- Password login and the one-time profile: a customer may hold a username (unique, case-insensitive, set once)
-- and an argon2id password hash (PHC string); profile_completed_at is set once, when the profile first
-- becomes complete. Sessions opened by a password login record auth_method = 'password'.
-- All three CHECKs are added NOT VALID (no scan of the table under an exclusive lock; they still apply to
-- every new or updated row). VALIDATE is not needed: the customer columns are new and all NULL, and the new
-- session set is a superset of the old one, so every existing row already satisfies them.
ALTER TABLE customer
  ADD COLUMN username             citext UNIQUE,
  ADD COLUMN password_hash        text,
  ADD COLUMN password_set_at      timestamptz,
  ADD COLUMN profile_completed_at timestamptz,
  ADD CONSTRAINT customer_username_format CHECK (username::text ~ '^[a-z][a-z0-9._]{2,29}$') NOT VALID,
  ADD CONSTRAINT customer_password_hash_format CHECK (password_hash LIKE '$argon2id$%') NOT VALID;

ALTER TABLE session DROP CONSTRAINT session_auth_method_check;
ALTER TABLE session ADD CONSTRAINT session_auth_method_check
  CHECK (auth_method IN ('otp_email','otp_sms','google','password_totp','password')) NOT VALID;

-- +goose Down
DELETE FROM session WHERE auth_method = 'password';
ALTER TABLE session DROP CONSTRAINT session_auth_method_check;
ALTER TABLE session ADD CONSTRAINT session_auth_method_check
  CHECK (auth_method IN ('otp_email','otp_sms','google','password_totp'));
ALTER TABLE customer
  DROP COLUMN profile_completed_at,
  DROP COLUMN password_set_at,
  DROP COLUMN password_hash,
  DROP COLUMN username;
