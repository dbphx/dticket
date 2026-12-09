-- +goose Up
-- Generated from the legacy chains public 31, ticketing 8 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n ticketing, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_ticketing') THEN
    CREATE ROLE svc_ticketing NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_ticketing SET search_path = ticketing;
CREATE SCHEMA IF NOT EXISTS ticketing;
REVOKE ALL ON SCHEMA ticketing FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA ticketing TO svc_ticketing;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;

-- +goose StatementBegin
CREATE FUNCTION ticketing.ticket_change_xid() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP = 'INSERT' OR NEW.change_seq IS DISTINCT FROM OLD.change_seq THEN
    NEW.change_xid := pg_current_xact_id();
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TABLE ticketing.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE ticketing.checkin_device (
    id uuid NOT NULL,
    label text NOT NULL,
    show_id uuid NOT NULL,
    gate_id uuid,
    status text DEFAULT 'PENDING'::text NOT NULL,
    enroll_code_hash bytea,
    enroll_expires_at timestamp with time zone,
    token_hash bytea,
    device_public_key jsonb,
    expires_at timestamp with time zone,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    enrolled_by uuid,
    enrolled_at timestamp with time zone,
    revoked_by uuid,
    revoked_at timestamp with time zone,
    revoked_reason text,
    last_seen_at timestamp with time zone,
    last_sync_seq bigint,
    pending_scan_count integer,
    app_version text,
    user_agent text,
    battery_level smallint,
    CONSTRAINT checkin_device_battery_level_check CHECK (((battery_level >= 0) AND (battery_level <= 100))),
    CONSTRAINT checkin_device_check CHECK (((gate_id IS NOT NULL) OR (status = ANY (ARRAY['REVOKED'::text, 'EXPIRED'::text])))),
    CONSTRAINT checkin_device_check1 CHECK (((status <> 'ACTIVE'::text) OR ((token_hash IS NOT NULL) AND (device_public_key IS NOT NULL) AND (expires_at IS NOT NULL)))),
    CONSTRAINT checkin_device_enroll_code_hash_check CHECK ((length(enroll_code_hash) = 32)),
    CONSTRAINT checkin_device_label_check CHECK (((length(label) >= 1) AND (length(label) <= 40))),
    CONSTRAINT checkin_device_status_check CHECK ((status = ANY (ARRAY['PENDING'::text, 'ACTIVE'::text, 'REVOKED'::text, 'EXPIRED'::text]))),
    CONSTRAINT checkin_device_token_hash_check CHECK ((length(token_hash) = 32))
);

CREATE TABLE ticketing.checkin_gate (
    id uuid NOT NULL,
    show_id uuid NOT NULL,
    name text NOT NULL,
    allowed_ticket_type_ids uuid[] DEFAULT '{}'::uuid[] NOT NULL,
    allowed_zone_codes text[] DEFAULT '{}'::text[] NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT checkin_gate_name_check CHECK (((length(name) >= 1) AND (length(name) <= 60)))
);

CREATE TABLE ticketing.checkin_scan (
    id uuid NOT NULL,
    show_id uuid NOT NULL,
    gate_id uuid,
    device_id uuid NOT NULL,
    operator_label text,
    ticket_id uuid,
    ticket_version smallint,
    raw_hash bytea,
    method text NOT NULL,
    direction text DEFAULT 'IN'::text NOT NULL,
    device_result text NOT NULL,
    server_result text NOT NULL,
    scanned_at timestamp with time zone NOT NULL,
    clock_offset_ms integer,
    was_offline boolean DEFAULT false NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    conflict boolean DEFAULT false NOT NULL,
    CONSTRAINT checkin_scan_direction_check CHECK ((direction = 'IN'::text)),
    CONSTRAINT checkin_scan_method_check CHECK ((method = ANY (ARRAY['QR'::text, 'MANUAL_CODE'::text]))),
    CONSTRAINT checkin_scan_operator_label_check CHECK ((length(operator_label) <= 40)),
    CONSTRAINT checkin_scan_raw_hash_check CHECK ((length(raw_hash) = 32))
);

CREATE TABLE ticketing.checkin_scan_rejected (
    id uuid NOT NULL,
    device_id uuid,
    body jsonb NOT NULL,
    reason text NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE ticketing.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE ticketing.job (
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

CREATE SEQUENCE ticketing.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE ticketing.job_id_seq OWNED BY ticketing.job.id;

CREATE TABLE ticketing.order_snapshot (
    order_id uuid NOT NULL,
    payload jsonb NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE ticketing.order_state (
    order_id uuid NOT NULL,
    status text NOT NULL,
    version_seq bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    version_src text DEFAULT ''::text NOT NULL
);

CREATE TABLE ticketing.outbox (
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

CREATE SEQUENCE ticketing.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE ticketing.outbox_seq OWNED BY ticketing.outbox.seq;

CREATE TABLE ticketing.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

CREATE TABLE ticketing.show_schedule (
    show_id uuid NOT NULL,
    event_id uuid NOT NULL,
    starts_at timestamp with time zone NOT NULL,
    version bigint NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT show_schedule_version_check CHECK ((version > 0))
);

CREATE TABLE ticketing.ticket (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    order_item_id uuid NOT NULL,
    event_id uuid NOT NULL,
    show_id uuid NOT NULL,
    code text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    status text DEFAULT 'VALID'::text NOT NULL,
    version smallint DEFAULT 1 NOT NULL,
    owner_customer_id uuid,
    ticket_type_id uuid,
    ticket_type_no smallint,
    ticket_type_name text,
    show_seat_id uuid,
    seat_label text,
    zone_code text,
    signing_kid smallint,
    qr_payload text,
    issued_at timestamp with time zone DEFAULT now() NOT NULL,
    checked_in_at timestamp with time zone,
    first_scan_id uuid,
    voided_at timestamp with time zone,
    void_reason text,
    change_seq bigint NOT NULL,
    change_xid xid8 DEFAULT '0'::xid8 NOT NULL,
    CONSTRAINT ticket_status_check CHECK ((status = ANY (ARRAY['VALID'::text, 'CHECKED_IN'::text, 'VOID'::text]))),
    CONSTRAINT ticket_void_reason_check CHECK ((void_reason = ANY (ARRAY['REFUND'::text, 'SHOW_CANCELLED'::text, 'ADMIN'::text])))
);

CREATE SEQUENCE ticketing.ticket_change_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE ticketing.ticket_change_seq OWNED BY ticketing.ticket.change_seq;

CREATE TABLE ticketing.ticket_signing_key (
    kid smallint NOT NULL,
    algorithm text DEFAULT 'Ed25519'::text NOT NULL,
    public_key bytea NOT NULL,
    status text NOT NULL,
    activated_at timestamp with time zone,
    retired_at timestamp with time zone,
    revoked_at timestamp with time zone,
    revoked_reason text,
    CONSTRAINT ticket_signing_key_algorithm_check CHECK ((algorithm = 'Ed25519'::text)),
    CONSTRAINT ticket_signing_key_kid_check CHECK ((kid > 0)),
    CONSTRAINT ticket_signing_key_public_key_check CHECK ((length(public_key) = 32)),
    CONSTRAINT ticket_signing_key_status_check CHECK ((status = ANY (ARRAY['ACTIVE'::text, 'RETIRED'::text, 'REVOKED'::text])))
);

ALTER TABLE ONLY ticketing.job ALTER COLUMN id SET DEFAULT nextval('ticketing.job_id_seq'::regclass);

ALTER TABLE ONLY ticketing.outbox ALTER COLUMN seq SET DEFAULT nextval('ticketing.outbox_seq'::regclass);

ALTER TABLE ONLY ticketing.ticket ALTER COLUMN change_seq SET DEFAULT nextval('ticketing.ticket_change_seq'::regclass);

ALTER TABLE ONLY ticketing.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.checkin_device
    ADD CONSTRAINT checkin_device_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.checkin_gate
    ADD CONSTRAINT checkin_gate_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.checkin_scan
    ADD CONSTRAINT checkin_scan_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.checkin_scan_rejected
    ADD CONSTRAINT checkin_scan_rejected_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY ticketing.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY ticketing.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.order_snapshot
    ADD CONSTRAINT order_snapshot_pkey PRIMARY KEY (order_id);

ALTER TABLE ONLY ticketing.order_state
    ADD CONSTRAINT order_state_pkey PRIMARY KEY (order_id);

ALTER TABLE ONLY ticketing.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

ALTER TABLE ONLY ticketing.show_schedule
    ADD CONSTRAINT show_schedule_pkey PRIMARY KEY (show_id);

ALTER TABLE ONLY ticketing.ticket
    ADD CONSTRAINT ticket_code_key UNIQUE (code);

ALTER TABLE ONLY ticketing.ticket
    ADD CONSTRAINT ticket_pkey PRIMARY KEY (id);

ALTER TABLE ONLY ticketing.ticket_signing_key
    ADD CONSTRAINT ticket_signing_key_pkey PRIMARY KEY (kid);

CREATE INDEX audit_log_target ON ticketing.audit_log USING btree (target, created_at);

CREATE UNIQUE INDEX checkin_device_enroll_code ON ticketing.checkin_device USING btree (enroll_code_hash) WHERE (status = 'PENDING'::text);

CREATE INDEX checkin_device_gate ON ticketing.checkin_device USING btree (gate_id);

CREATE INDEX checkin_device_show ON ticketing.checkin_device USING btree (show_id, created_at);

CREATE UNIQUE INDEX checkin_device_token ON ticketing.checkin_device USING btree (token_hash);

CREATE UNIQUE INDEX checkin_gate_show_name ON ticketing.checkin_gate USING btree (show_id, lower(name));

CREATE INDEX checkin_scan_gate_time ON ticketing.checkin_scan USING btree (show_id, gate_id, scanned_at);

CREATE INDEX checkin_scan_rejected_device ON ticketing.checkin_scan_rejected USING btree (device_id, received_at);

CREATE INDEX checkin_scan_show_time ON ticketing.checkin_scan USING btree (show_id, scanned_at);

CREATE INDEX checkin_scan_ticket_time ON ticketing.checkin_scan USING btree (ticket_id, scanned_at);

CREATE INDEX inbox_received ON ticketing.inbox USING btree (received_at);

CREATE INDEX job_due ON ticketing.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX outbox_parked ON ticketing.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON ticketing.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON ticketing.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON ticketing.outbox USING btree (seq) WHERE (published_at IS NULL);

CREATE INDEX ticket_order_idx ON ticketing.ticket USING btree (order_id);

CREATE UNIQUE INDEX ticket_order_item_live ON ticketing.ticket USING btree (order_item_id) WHERE (status = ANY (ARRAY['VALID'::text, 'CHECKED_IN'::text]));

CREATE INDEX ticket_owner_show ON ticketing.ticket USING btree (owner_customer_id, show_id);

CREATE INDEX ticket_show_change ON ticketing.ticket USING btree (show_id, change_seq);

CREATE INDEX ticket_show_change_xid ON ticketing.ticket USING btree (show_id, change_xid);

CREATE INDEX ticket_unsigned ON ticketing.ticket USING btree (id) WHERE (qr_payload IS NULL);

CREATE TRIGGER ticket_change_xid BEFORE INSERT OR UPDATE ON ticketing.ticket FOR EACH ROW EXECUTE FUNCTION ticketing.ticket_change_xid();

ALTER TABLE ONLY ticketing.checkin_device
    ADD CONSTRAINT checkin_device_gate_id_fkey FOREIGN KEY (gate_id) REFERENCES ticketing.checkin_gate(id) ON DELETE SET NULL;

GRANT ALL ON SCHEMA ticketing TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.audit_log TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.checkin_device TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.checkin_gate TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.checkin_scan TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.checkin_scan_rejected TO svc_ticketing;

GRANT SELECT ON TABLE ticketing.goose_db_version TO svc_ticketing;

GRANT ALL ON SEQUENCE ticketing.goose_db_version_id_seq TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.inbox TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.job TO svc_ticketing;

GRANT ALL ON SEQUENCE ticketing.job_id_seq TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.order_snapshot TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.order_state TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.outbox TO svc_ticketing;

GRANT ALL ON SEQUENCE ticketing.outbox_seq TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.periodic_lease TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.show_schedule TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.ticket TO svc_ticketing;

GRANT ALL ON SEQUENCE ticketing.ticket_change_seq TO svc_ticketing;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE ticketing.ticket_signing_key TO svc_ticketing;

ALTER DEFAULT PRIVILEGES IN SCHEMA ticketing GRANT ALL ON SEQUENCES TO svc_ticketing;

ALTER DEFAULT PRIVILEGES IN SCHEMA ticketing GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_ticketing;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
