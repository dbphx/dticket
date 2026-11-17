-- +goose Up
-- Waiting room schema (spec 06-waiting-room §5.4, §5.5)

CREATE TABLE waiting_room_session (
  id uuid PRIMARY KEY,
  queue_id text NOT NULL DEFAULT 'main',
  epoch int NOT NULL,
  state text NOT NULL CHECK (state IN ('SCHEDULED','PREQUEUE','OPENING','ACTIVE','PAUSED','DRAINING','RECOVERING','ENDED')),
  prequeue_at timestamptz NOT NULL, opens_at timestamptz NOT NULL, closes_at timestamptz,
  rate int NOT NULL CHECK (rate BETWEEN 1 AND 2000),
  burst int, max_active int,                    -- NULL = derived from rate
  hold_rate int NOT NULL DEFAULT 150, hold_budget int NOT NULL DEFAULT 6,
  admission_ttl_s int NOT NULL DEFAULT 900, redeem_window_s int NOT NULL DEFAULT 600,
  auto_brake boolean NOT NULL DEFAULT true, hard_pause boolean NOT NULL DEFAULT false,
  require_phone_verified boolean NOT NULL DEFAULT true,
  turnstile_mode text NOT NULL DEFAULT 'managed' CHECK (turnstile_mode IN ('managed','strict')),
  message_vi text, message_en text,
  issued_ceiling bigint NOT NULL DEFAULT 0,     -- §5.5
  created_by uuid NOT NULL,                     -- FK tới staff_user khi có identity
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (queue_id, epoch)
);
CREATE UNIQUE INDEX wrs_one_live ON waiting_room_session(queue_id) WHERE state <> 'ENDED';

CREATE TABLE waiting_room_ticket (
  session_id uuid NOT NULL REFERENCES waiting_room_session(id),
  customer_id uuid NOT NULL,
  seq bigint,                                   -- NULL = pre-queue group not yet assigned
  status text NOT NULL,
  first_try_at_clock bigint,
  joined_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
  client_ip inet, device_hash text,
  PRIMARY KEY (session_id, customer_id)
);
CREATE INDEX wrt_session_seq ON waiting_room_ticket(session_id, seq);

CREATE TABLE waiting_room_admission (
  jti uuid PRIMARY KEY,
  session_id uuid NOT NULL REFERENCES waiting_room_session(id),
  customer_id uuid NOT NULL, seq bigint NOT NULL, kid text NOT NULL,
  token text NOT NULL,                          -- JWT, to rebuild e:{cid}.admJwt
  redeemed_at timestamptz NOT NULL, expires_at timestamptz NOT NULL,
  holds_used int NOT NULL DEFAULT 0,
  released_at timestamptz, revoked_at timestamptz,
  UNIQUE (session_id, customer_id, seq)
);

CREATE TABLE waiting_room_revocation (
  session_id uuid NOT NULL, customer_id uuid NOT NULL,
  reason text NOT NULL, by_staff uuid NOT NULL, -- FK tới staff_user khi có identity
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, customer_id)
);

CREATE TABLE waiting_room_serving_log (
  session_id uuid NOT NULL, active_clock_ms bigint NOT NULL,
  serving bigint NOT NULL, issued bigint NOT NULL, at timestamptz NOT NULL,
  PRIMARY KEY (session_id, active_clock_ms)
);

CREATE TABLE waiting_room_open_batch (
  session_id uuid NOT NULL, batch_no int NOT NULL,
  base_seq bigint NOT NULL, size int NOT NULL, seed bytea NOT NULL,
  status text NOT NULL CHECK (status IN ('RESERVED','ASSIGNED')),
  PRIMARY KEY (session_id, batch_no)
);

CREATE TABLE waiting_room_flag (
  id uuid PRIMARY KEY, session_id uuid NOT NULL, customer_id uuid NOT NULL,
  rule text NOT NULL, score int NOT NULL, details jsonb NOT NULL,
  status text NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','REVOKED','DISMISSED')),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE outbox (
  id uuid PRIMARY KEY,
  aggregate text NOT NULL,
  type text NOT NULL,
  payload jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE waiting_room_outbox_cursor (
  consumer text PRIMARY KEY,
  last_id uuid,
  last_created_at timestamptz
);

CREATE TABLE audit_log (
  id uuid PRIMARY KEY,
  actor uuid NOT NULL,
  action text NOT NULL,
  target text NOT NULL,
  details jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
SELECT 1;
