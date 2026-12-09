-- +goose Up
-- Generated from the legacy chains public 31, notification 3 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n notification, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_notification') THEN
    CREATE ROLE svc_notification NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_notification SET search_path = notification;
CREATE SCHEMA IF NOT EXISTS notification;
REVOKE ALL ON SCHEMA notification FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA notification TO svc_notification;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;

CREATE TABLE notification.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE notification.email_message (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    to_addr text NOT NULL,
    subject text NOT NULL,
    html text NOT NULL,
    text text NOT NULL,
    status text DEFAULT 'QUEUED'::text NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    last_error text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    sent_at timestamp with time zone,
    event_id uuid,
    ticket_codes text[] DEFAULT '{}'::text[] NOT NULL,
    CONSTRAINT email_message_status_check CHECK ((status = ANY (ARRAY['QUEUED'::text, 'SENT'::text, 'LOGGED'::text, 'FAILED'::text])))
);

CREATE TABLE notification.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE notification.job (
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

CREATE SEQUENCE notification.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE notification.job_id_seq OWNED BY notification.job.id;

CREATE TABLE notification.outbox (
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

CREATE SEQUENCE notification.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE notification.outbox_seq OWNED BY notification.outbox.seq;

CREATE TABLE notification.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

ALTER TABLE ONLY notification.job ALTER COLUMN id SET DEFAULT nextval('notification.job_id_seq'::regclass);

ALTER TABLE ONLY notification.outbox ALTER COLUMN seq SET DEFAULT nextval('notification.outbox_seq'::regclass);

ALTER TABLE ONLY notification.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY notification.email_message
    ADD CONSTRAINT email_message_pkey PRIMARY KEY (id);

ALTER TABLE ONLY notification.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY notification.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY notification.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY notification.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY notification.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

CREATE INDEX audit_log_target ON notification.audit_log USING btree (target, created_at);

CREATE INDEX email_message_created_idx ON notification.email_message USING btree (created_at DESC, id);

CREATE INDEX email_message_event_idx ON notification.email_message USING btree (event_id, created_at DESC, id);

CREATE UNIQUE INDEX email_message_order_uq ON notification.email_message USING btree (order_id);

CREATE INDEX inbox_received ON notification.inbox USING btree (received_at);

CREATE INDEX job_due ON notification.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX outbox_parked ON notification.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON notification.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON notification.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON notification.outbox USING btree (seq) WHERE (published_at IS NULL);

GRANT ALL ON SCHEMA notification TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.audit_log TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.email_message TO svc_notification;

GRANT SELECT ON TABLE notification.goose_db_version TO svc_notification;

GRANT ALL ON SEQUENCE notification.goose_db_version_id_seq TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.inbox TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.job TO svc_notification;

GRANT ALL ON SEQUENCE notification.job_id_seq TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.outbox TO svc_notification;

GRANT ALL ON SEQUENCE notification.outbox_seq TO svc_notification;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE notification.periodic_lease TO svc_notification;

ALTER DEFAULT PRIVILEGES IN SCHEMA notification GRANT ALL ON SEQUENCES TO svc_notification;

ALTER DEFAULT PRIVILEGES IN SCHEMA notification GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_notification;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
