-- +goose Up
-- Generated from the legacy chains public 31, identity 3 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n identity, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_identity') THEN
    CREATE ROLE svc_identity NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_identity SET search_path = identity;
CREATE SCHEMA IF NOT EXISTS identity;
REVOKE ALL ON SCHEMA identity FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA identity TO svc_identity;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;
CREATE EXTENSION IF NOT EXISTS citext WITH SCHEMA identity;

CREATE TABLE identity.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE identity.customer (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    email identity.citext,
    email_verified_at timestamp with time zone,
    phone text,
    phone_verified_at timestamp with time zone,
    google_sub text,
    full_name text,
    date_of_birth date,
    gender text,
    locale text DEFAULT 'vi'::text NOT NULL,
    status text DEFAULT 'active'::text NOT NULL,
    deleted_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    username identity.citext,
    password_hash text,
    password_set_at timestamp with time zone,
    profile_completed_at timestamp with time zone,
    contact_email identity.citext,
    state_version bigint DEFAULT 1 NOT NULL,
    CONSTRAINT customer_contact_email_length CHECK ((length((contact_email)::text) <= 254)),
    CONSTRAINT customer_gender_check CHECK ((gender = ANY (ARRAY['male'::text, 'female'::text, 'other'::text, 'undisclosed'::text]))),
    CONSTRAINT customer_has_identifier CHECK (((status = 'deleted'::text) OR (email IS NOT NULL) OR (phone IS NOT NULL) OR (google_sub IS NOT NULL))),
    CONSTRAINT customer_status_check CHECK ((status = ANY (ARRAY['active'::text, 'locked'::text, 'deletion_pending'::text, 'deleted'::text])))
);

CREATE TABLE identity.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE identity.job (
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

CREATE SEQUENCE identity.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE identity.job_id_seq OWNED BY identity.job.id;

CREATE TABLE identity.otp_challenge (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    channel text NOT NULL,
    destination_hash bytea NOT NULL,
    destination_masked text NOT NULL,
    purpose text NOT NULL,
    customer_id uuid,
    code_hash bytea NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    max_attempts integer DEFAULT 5 NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    consumed_at timestamp with time zone,
    ip inet,
    user_agent text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT otp_challenge_channel_check CHECK ((channel = ANY (ARRAY['email'::text, 'sms'::text]))),
    CONSTRAINT otp_challenge_purpose_check CHECK ((purpose = ANY (ARRAY['login'::text, 'verify_phone'::text, 'verify_email'::text, 'change_contact'::text, 'deletion_confirm'::text])))
);

CREATE TABLE identity.outbox (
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

CREATE SEQUENCE identity.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE identity.outbox_seq OWNED BY identity.outbox.seq;

CREATE TABLE identity.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

CREATE TABLE identity.session (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    subject_type text NOT NULL,
    subject_id uuid NOT NULL,
    family_id uuid NOT NULL,
    refresh_token_hash bytea NOT NULL,
    rotated_at timestamp with time zone,
    parent_session_id uuid,
    auth_method text NOT NULL,
    step_up_at timestamp with time zone,
    user_agent text,
    ip inet,
    last_used_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    absolute_expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    revoke_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT session_revoke_reason_check CHECK ((revoke_reason = ANY (ARRAY['logout'::text, 'logout_all'::text, 'reuse_detected'::text, 'admin'::text, 'expired'::text]))),
    CONSTRAINT session_subject_type_check CHECK ((subject_type = ANY (ARRAY['customer'::text, 'staff'::text])))
);

ALTER TABLE ONLY identity.job ALTER COLUMN id SET DEFAULT nextval('identity.job_id_seq'::regclass);

ALTER TABLE ONLY identity.outbox ALTER COLUMN seq SET DEFAULT nextval('identity.outbox_seq'::regclass);

ALTER TABLE ONLY identity.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY identity.customer
    ADD CONSTRAINT customer_email_key UNIQUE (email);

ALTER TABLE ONLY identity.customer
    ADD CONSTRAINT customer_google_sub_key UNIQUE (google_sub);

ALTER TABLE identity.customer
    ADD CONSTRAINT customer_password_hash_format CHECK ((password_hash ~~ '$argon2id$%'::text)) NOT VALID;

ALTER TABLE ONLY identity.customer
    ADD CONSTRAINT customer_phone_key UNIQUE (phone);

ALTER TABLE ONLY identity.customer
    ADD CONSTRAINT customer_pkey PRIMARY KEY (id);

ALTER TABLE identity.customer
    ADD CONSTRAINT customer_username_format CHECK (((username)::text ~ '^[a-z][a-z0-9._]{2,29}$'::text)) NOT VALID;

ALTER TABLE ONLY identity.customer
    ADD CONSTRAINT customer_username_key UNIQUE (username);

ALTER TABLE ONLY identity.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY identity.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY identity.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY identity.otp_challenge
    ADD CONSTRAINT otp_challenge_pkey PRIMARY KEY (id);

ALTER TABLE ONLY identity.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY identity.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

ALTER TABLE identity.session
    ADD CONSTRAINT session_auth_method_check CHECK ((auth_method = ANY (ARRAY['otp_email'::text, 'otp_sms'::text, 'google'::text, 'password_totp'::text, 'password'::text]))) NOT VALID;

ALTER TABLE ONLY identity.session
    ADD CONSTRAINT session_pkey PRIMARY KEY (id);

ALTER TABLE ONLY identity.session
    ADD CONSTRAINT session_refresh_token_hash_key UNIQUE (refresh_token_hash);

CREATE INDEX audit_log_target ON identity.audit_log USING btree (target, created_at);

CREATE INDEX customer_locked_idx ON identity.customer USING btree (id) WHERE (status = 'locked'::text);

CREATE INDEX inbox_received ON identity.inbox USING btree (received_at);

CREATE INDEX job_due ON identity.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX otp_challenge_dest ON identity.otp_challenge USING btree (destination_hash, created_at DESC);

CREATE INDEX outbox_parked ON identity.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON identity.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON identity.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON identity.outbox USING btree (seq) WHERE (published_at IS NULL);

CREATE INDEX session_family ON identity.session USING btree (family_id);

CREATE INDEX session_subject_active ON identity.session USING btree (subject_type, subject_id) WHERE (revoked_at IS NULL);

ALTER TABLE ONLY identity.otp_challenge
    ADD CONSTRAINT otp_challenge_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES identity.customer(id);

GRANT ALL ON SCHEMA identity TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.audit_log TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.customer TO svc_identity;

GRANT SELECT ON TABLE identity.goose_db_version TO svc_identity;

GRANT ALL ON SEQUENCE identity.goose_db_version_id_seq TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.inbox TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.job TO svc_identity;

GRANT ALL ON SEQUENCE identity.job_id_seq TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.otp_challenge TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.outbox TO svc_identity;

GRANT ALL ON SEQUENCE identity.outbox_seq TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.periodic_lease TO svc_identity;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE identity.session TO svc_identity;

ALTER DEFAULT PRIVILEGES IN SCHEMA identity GRANT ALL ON SEQUENCES TO svc_identity;

ALTER DEFAULT PRIVILEGES IN SCHEMA identity GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_identity;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
