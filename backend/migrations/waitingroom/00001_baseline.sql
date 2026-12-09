-- +goose Up
-- Generated from the legacy chains public 31, waitingroom 6 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n waitingroom, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_waitingroom') THEN
    CREATE ROLE svc_waitingroom NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_waitingroom SET search_path = waitingroom;
CREATE SCHEMA IF NOT EXISTS waitingroom;
REVOKE ALL ON SCHEMA waitingroom FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA waitingroom TO svc_waitingroom;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;

CREATE TABLE waitingroom.waiting_room_session (
    id uuid NOT NULL,
    queue_id text DEFAULT 'main'::text NOT NULL,
    epoch integer NOT NULL,
    state text NOT NULL,
    prequeue_at timestamp with time zone NOT NULL,
    opens_at timestamp with time zone NOT NULL,
    closes_at timestamp with time zone,
    rate integer NOT NULL,
    burst integer,
    max_active integer,
    hold_rate integer DEFAULT 150 NOT NULL,
    hold_budget integer DEFAULT 6 NOT NULL,
    admission_ttl_s integer DEFAULT 900 NOT NULL,
    redeem_window_s integer DEFAULT 600 NOT NULL,
    auto_brake boolean DEFAULT true NOT NULL,
    hard_pause boolean DEFAULT false NOT NULL,
    require_phone_verified boolean DEFAULT true NOT NULL,
    turnstile_mode text DEFAULT 'managed'::text NOT NULL,
    message_vi text,
    message_en text,
    issued_ceiling bigint DEFAULT 0 NOT NULL,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    hard_pause_cleared_at timestamp with time zone,
    event_id uuid,
    hard_pause_auto boolean DEFAULT false NOT NULL,
    hard_pause_reason text,
    hard_pause_at timestamp with time zone,
    CONSTRAINT waiting_room_session_rate_check CHECK (((rate >= 1) AND (rate <= 2000))),
    CONSTRAINT waiting_room_session_state_check CHECK ((state = ANY (ARRAY['SCHEDULED'::text, 'PREQUEUE'::text, 'OPENING'::text, 'ACTIVE'::text, 'PAUSED'::text, 'DRAINING'::text, 'RECOVERING'::text, 'ENDED'::text]))),
    CONSTRAINT waiting_room_session_turnstile_mode_check CHECK ((turnstile_mode = ANY (ARRAY['managed'::text, 'strict'::text])))
);

-- +goose StatementBegin
CREATE FUNCTION waitingroom.add_session_state(s waitingroom.waiting_room_session) RETURNS void
    LANGUAGE sql
    SET search_path TO 'pg_catalog'
    AS $$
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', s.queue_id, 'waitingroom.session.state', jsonb_strip_nulls(jsonb_build_object(
    'queueId', s.queue_id, 'epoch', s.epoch::text, 'version', nextval('waitingroom.session_state_version')::text,
    'sessionId', s.id::text, 'eventId', s.event_id::text, 'state', s.state,
    'requirePhoneVerified', s.require_phone_verified, 'turnstileMode', s.turnstile_mode,
    'opensAt', waitingroom.json_ts(s.opens_at), 'closesAt', waitingroom.json_ts(s.closes_at),
    'prequeueAt', waitingroom.json_ts(s.prequeue_at), 'holdBudget', s.hold_budget, 'holdRate', s.hold_rate)))
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.emit_revocation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
  q  text;
  ep int;
  admission boolean := TG_TABLE_NAME = 'waiting_room_admission';
BEGIN
  SELECT queue_id, epoch INTO q, ep FROM waitingroom.waiting_room_session WHERE id = NEW.session_id;
  IF q IS NULL THEN
    RETURN NULL;
  END IF;
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', q,
    CASE WHEN admission THEN 'waitingroom.admission.revoked' ELSE 'waitingroom.customer.revoked' END,
    jsonb_strip_nulls(jsonb_build_object(
      'queueId', q, 'sessionId', NEW.session_id::text, 'customerId', NEW.customer_id::text, 'epoch', ep::text,
      'jti', CASE WHEN admission THEN to_jsonb(NEW) ->> 'jti' END,
      'reason', CASE WHEN admission THEN NULL ELSE to_jsonb(NEW) ->> 'reason' END,
      'revokedAt', waitingroom.json_ts(CASE WHEN admission THEN (to_jsonb(NEW) ->> 'revoked_at')::timestamptz
                                            ELSE (to_jsonb(NEW) ->> 'created_at')::timestamptz END),
      'expiresAt', CASE WHEN admission THEN waitingroom.json_ts((to_jsonb(NEW) ->> 'expires_at')::timestamptz) END)));
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.emit_session_state() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
  PERFORM waitingroom.add_session_state(NEW);
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.json_ts(t timestamp with time zone) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
  SELECT to_char(t AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.uuid_v7() RETURNS uuid
    LANGUAGE sql
    SET search_path TO 'pg_catalog'
    AS $$
  SELECT encode(set_bit(set_bit(overlay(uuid_send(gen_random_uuid())
    PLACING substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3) FROM 1 FOR 6),
    52, 1), 53, 1), 'hex')::uuid
$$;
-- +goose StatementEnd

CREATE TABLE waitingroom.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.carried_order (
    order_id uuid NOT NULL,
    event_id uuid,
    admission_jti uuid,
    expires_at timestamp with time zone NOT NULL,
    status text NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.event_availability (
    event_id uuid NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    version bigint DEFAULT 0 NOT NULL,
    as_of bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.event_state (
    event_id uuid NOT NULL,
    status text NOT NULL,
    first_sale_start timestamp with time zone,
    version bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.job (
    id bigint NOT NULL,
    queue text NOT NULL,
    dedupe_key text,
    payload jsonb NOT NULL,
    run_at timestamp with time zone NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 10 NOT NULL,
    locked_until timestamp with time zone,
    last_error text,
    done_at timestamp with time zone,
    claim_token uuid
);

CREATE SEQUENCE waitingroom.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE waitingroom.job_id_seq OWNED BY waitingroom.job.id;

CREATE TABLE waitingroom.outbox (
    id uuid NOT NULL,
    aggregate text NOT NULL,
    type text NOT NULL,
    payload jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    seq bigint NOT NULL,
    key text NOT NULL,
    traceparent text,
    published_at timestamp with time zone,
    topic text,
    parked_at timestamp with time zone,
    parked_reason text
);

CREATE SEQUENCE waitingroom.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE waitingroom.outbox_seq OWNED BY waitingroom.outbox.seq;

CREATE TABLE waitingroom.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

CREATE SEQUENCE waitingroom.session_state_version
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

CREATE TABLE waitingroom.waiting_room_admission (
    jti uuid NOT NULL,
    session_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    seq bigint NOT NULL,
    kid text NOT NULL,
    token text NOT NULL,
    redeemed_at timestamp with time zone NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    holds_used integer DEFAULT 0 NOT NULL,
    released_at timestamp with time zone,
    revoked_at timestamp with time zone
);

CREATE TABLE waitingroom.waiting_room_flag (
    id uuid NOT NULL,
    session_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    rule text NOT NULL,
    score integer NOT NULL,
    details jsonb NOT NULL,
    status text DEFAULT 'OPEN'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT waiting_room_flag_status_check CHECK ((status = ANY (ARRAY['OPEN'::text, 'REVOKED'::text, 'DISMISSED'::text])))
);

CREATE TABLE waitingroom.waiting_room_open_batch (
    session_id uuid NOT NULL,
    batch_no integer NOT NULL,
    base_seq bigint NOT NULL,
    size integer NOT NULL,
    seed bytea NOT NULL,
    status text NOT NULL,
    CONSTRAINT waiting_room_open_batch_status_check CHECK ((status = ANY (ARRAY['RESERVED'::text, 'ASSIGNED'::text])))
);

CREATE TABLE waitingroom.waiting_room_revocation (
    session_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    reason text NOT NULL,
    by_staff uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE waitingroom.waiting_room_serving_log (
    session_id uuid NOT NULL,
    active_clock_ms bigint NOT NULL,
    serving bigint NOT NULL,
    issued bigint NOT NULL,
    at timestamp with time zone NOT NULL
);

CREATE TABLE waitingroom.waiting_room_ticket (
    session_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    seq bigint,
    status text NOT NULL,
    first_try_at_clock bigint,
    joined_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    client_ip inet,
    device_hash text
);

ALTER TABLE ONLY waitingroom.job ALTER COLUMN id SET DEFAULT nextval('waitingroom.job_id_seq'::regclass);

ALTER TABLE ONLY waitingroom.outbox ALTER COLUMN seq SET DEFAULT nextval('waitingroom.outbox_seq'::regclass);

ALTER TABLE ONLY waitingroom.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY waitingroom.carried_order
    ADD CONSTRAINT carried_order_pkey PRIMARY KEY (order_id);

ALTER TABLE ONLY waitingroom.event_availability
    ADD CONSTRAINT event_availability_pkey PRIMARY KEY (event_id);

ALTER TABLE ONLY waitingroom.event_state
    ADD CONSTRAINT event_state_pkey PRIMARY KEY (event_id);

ALTER TABLE ONLY waitingroom.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY waitingroom.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY waitingroom.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY waitingroom.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY waitingroom.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

ALTER TABLE ONLY waitingroom.waiting_room_admission
    ADD CONSTRAINT waiting_room_admission_pkey PRIMARY KEY (jti);

ALTER TABLE ONLY waitingroom.waiting_room_admission
    ADD CONSTRAINT waiting_room_admission_session_id_customer_id_seq_key UNIQUE (session_id, customer_id, seq);

ALTER TABLE ONLY waitingroom.waiting_room_flag
    ADD CONSTRAINT waiting_room_flag_pkey PRIMARY KEY (id);

ALTER TABLE ONLY waitingroom.waiting_room_open_batch
    ADD CONSTRAINT waiting_room_open_batch_pkey PRIMARY KEY (session_id, batch_no);

ALTER TABLE ONLY waitingroom.waiting_room_revocation
    ADD CONSTRAINT waiting_room_revocation_pkey PRIMARY KEY (session_id, customer_id);

ALTER TABLE ONLY waitingroom.waiting_room_serving_log
    ADD CONSTRAINT waiting_room_serving_log_pkey PRIMARY KEY (session_id, active_clock_ms);

ALTER TABLE ONLY waitingroom.waiting_room_session
    ADD CONSTRAINT waiting_room_session_pkey PRIMARY KEY (id);

ALTER TABLE ONLY waitingroom.waiting_room_session
    ADD CONSTRAINT waiting_room_session_queue_id_epoch_key UNIQUE (queue_id, epoch);

ALTER TABLE ONLY waitingroom.waiting_room_ticket
    ADD CONSTRAINT waiting_room_ticket_pkey PRIMARY KEY (session_id, customer_id);

CREATE INDEX audit_log_target ON waitingroom.audit_log USING btree (target, created_at);

CREATE INDEX carried_order_live ON waitingroom.carried_order USING btree (event_id, expires_at) WHERE (status = 'PENDING_PAYMENT'::text);

CREATE INDEX carried_order_updated ON waitingroom.carried_order USING btree (updated_at);

CREATE INDEX inbox_received ON waitingroom.inbox USING btree (received_at);

CREATE INDEX job_due ON waitingroom.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX outbox_parked ON waitingroom.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON waitingroom.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON waitingroom.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON waitingroom.outbox USING btree (seq) WHERE (published_at IS NULL);

CREATE UNIQUE INDEX wrf_one_per_rule ON waitingroom.waiting_room_flag USING btree (session_id, customer_id, rule);

CREATE INDEX wrf_session_status ON waitingroom.waiting_room_flag USING btree (session_id, status);

CREATE INDEX wrs_event_idx ON waitingroom.waiting_room_session USING btree (event_id, epoch DESC) WHERE (event_id IS NOT NULL);

CREATE UNIQUE INDEX wrs_one_live ON waitingroom.waiting_room_session USING btree (queue_id) WHERE (state <> 'ENDED'::text);

CREATE INDEX wrt_session_seq ON waitingroom.waiting_room_ticket USING btree (session_id, seq);

CREATE TRIGGER admission_revoked_insert AFTER INSERT ON waitingroom.waiting_room_admission FOR EACH ROW WHEN ((new.revoked_at IS NOT NULL)) EXECUTE FUNCTION waitingroom.emit_revocation();

CREATE TRIGGER admission_revoked_update AFTER UPDATE OF revoked_at ON waitingroom.waiting_room_admission FOR EACH ROW WHEN (((old.revoked_at IS NULL) AND (new.revoked_at IS NOT NULL))) EXECUTE FUNCTION waitingroom.emit_revocation();

CREATE TRIGGER customer_revoked AFTER INSERT ON waitingroom.waiting_room_revocation FOR EACH ROW EXECUTE FUNCTION waitingroom.emit_revocation();

CREATE TRIGGER session_state_insert AFTER INSERT ON waitingroom.waiting_room_session FOR EACH ROW EXECUTE FUNCTION waitingroom.emit_session_state();

CREATE TRIGGER session_state_update AFTER UPDATE ON waitingroom.waiting_room_session FOR EACH ROW WHEN ((((((((((((old.state IS DISTINCT FROM new.state) OR (old.prequeue_at IS DISTINCT FROM new.prequeue_at)) OR (old.opens_at IS DISTINCT FROM new.opens_at)) OR (old.closes_at IS DISTINCT FROM new.closes_at)) OR (old.epoch IS DISTINCT FROM new.epoch)) OR (old.hold_budget IS DISTINCT FROM new.hold_budget)) OR (old.hold_rate IS DISTINCT FROM new.hold_rate)) OR (old.require_phone_verified IS DISTINCT FROM new.require_phone_verified)) OR (old.turnstile_mode IS DISTINCT FROM new.turnstile_mode)) OR (old.event_id IS DISTINCT FROM new.event_id)) OR (old.queue_id IS DISTINCT FROM new.queue_id))) EXECUTE FUNCTION waitingroom.emit_session_state();

ALTER TABLE ONLY waitingroom.waiting_room_admission
    ADD CONSTRAINT waiting_room_admission_session_id_fkey FOREIGN KEY (session_id) REFERENCES waitingroom.waiting_room_session(id);

ALTER TABLE ONLY waitingroom.waiting_room_ticket
    ADD CONSTRAINT waiting_room_ticket_session_id_fkey FOREIGN KEY (session_id) REFERENCES waitingroom.waiting_room_session(id);

GRANT ALL ON SCHEMA waitingroom TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_session TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.audit_log TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.carried_order TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.event_availability TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.event_state TO svc_waitingroom;

GRANT SELECT ON TABLE waitingroom.goose_db_version TO svc_waitingroom;

GRANT ALL ON SEQUENCE waitingroom.goose_db_version_id_seq TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.inbox TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.job TO svc_waitingroom;

GRANT ALL ON SEQUENCE waitingroom.job_id_seq TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.outbox TO svc_waitingroom;

GRANT ALL ON SEQUENCE waitingroom.outbox_seq TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.periodic_lease TO svc_waitingroom;

GRANT ALL ON SEQUENCE waitingroom.session_state_version TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_admission TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_flag TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_open_batch TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_revocation TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_serving_log TO svc_waitingroom;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE waitingroom.waiting_room_ticket TO svc_waitingroom;

ALTER DEFAULT PRIVILEGES IN SCHEMA waitingroom GRANT ALL ON SEQUENCES TO svc_waitingroom;

ALTER DEFAULT PRIVILEGES IN SCHEMA waitingroom GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_waitingroom;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
