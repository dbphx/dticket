-- +goose Up
-- Generated from the legacy chains public 31, catalog 3 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n catalog, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_catalog') THEN
    CREATE ROLE svc_catalog NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_catalog SET search_path = catalog;
CREATE SCHEMA IF NOT EXISTS catalog;
REVOKE ALL ON SCHEMA catalog FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA catalog TO svc_catalog;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;

CREATE TYPE catalog.event_status AS ENUM (
    'DRAFT',
    'PUBLISHED',
    'ON_SALE',
    'SOLD_OUT',
    'ENDED',
    'CANCELLED'
);

CREATE TYPE catalog.inventory_mode AS ENUM (
    'GA',
    'SEATED'
);

CREATE TYPE catalog.show_status AS ENUM (
    'SCHEDULED',
    'CANCELLED',
    'ENDED'
);

CREATE TABLE catalog.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE catalog.availability_proj (
    show_id uuid NOT NULL,
    event_id uuid NOT NULL,
    as_of bigint NOT NULL,
    ticket_types jsonb NOT NULL,
    seats_available integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE catalog.category (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE catalog.event (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    slug text NOT NULL,
    title text NOT NULL,
    title_en text,
    summary text DEFAULT ''::text NOT NULL,
    description_html text DEFAULT ''::text NOT NULL,
    category_id uuid NOT NULL,
    tags text[] DEFAULT '{}'::text[] NOT NULL,
    organizer_name text NOT NULL,
    age_min smallint,
    seo_title text,
    seo_description text,
    status catalog.event_status DEFAULT 'DRAFT'::catalog.event_status NOT NULL,
    is_listed boolean DEFAULT true NOT NULL,
    sale_opens_at timestamp with time zone,
    first_show_at timestamp with time zone,
    last_show_ends_at timestamp with time zone,
    province_code text,
    hold_ttl_seconds integer DEFAULT 600 NOT NULL,
    max_tickets_per_customer_per_show integer DEFAULT 10 NOT NULL,
    published_at timestamp with time zone,
    cancelled_at timestamp with time zone,
    cancel_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    cover_media_id uuid,
    sale_stopped_at timestamp with time zone,
    state_version bigint DEFAULT 1 NOT NULL,
    CONSTRAINT event_age_min_check CHECK (((age_min >= 0) AND (age_min <= 21))),
    CONSTRAINT event_hold_ttl_seconds_check CHECK (((hold_ttl_seconds >= 120) AND (hold_ttl_seconds <= 1800))),
    CONSTRAINT event_max_tickets_per_customer_per_show_check CHECK (((max_tickets_per_customer_per_show >= 1) AND (max_tickets_per_customer_per_show <= 100))),
    CONSTRAINT event_slug_check CHECK ((slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'::text)),
    CONSTRAINT event_title_check CHECK (((length(title) >= 3) AND (length(title) <= 200)))
);

CREATE TABLE catalog.event_slug_history (
    old_slug text NOT NULL,
    event_id uuid NOT NULL,
    changed_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT event_slug_history_old_slug_check CHECK ((old_slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$'::text))
);

CREATE TABLE catalog.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE catalog.job (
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

CREATE SEQUENCE catalog.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE catalog.job_id_seq OWNED BY catalog.job.id;

CREATE TABLE catalog.media_asset (
    id uuid NOT NULL,
    kind text DEFAULT 'IMAGE'::text NOT NULL,
    s3_key text NOT NULL,
    mime text NOT NULL,
    bytes integer NOT NULL,
    width integer,
    height integer,
    variants jsonb DEFAULT '{}'::jsonb NOT NULL,
    status text DEFAULT 'PENDING'::text NOT NULL,
    error text,
    created_by uuid NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT media_asset_bytes_check CHECK (((bytes > 0) AND (bytes <= 10485760))),
    CONSTRAINT media_asset_error_check CHECK (((error IS NULL) OR (error = ANY (ARRAY['MEDIA_INVALID'::text, 'MEDIA_TOO_LARGE'::text, 'MEDIA_TYPE'::text, 'MEDIA_ABANDONED'::text])))),
    CONSTRAINT media_asset_kind_check CHECK ((kind = ANY (ARRAY['IMAGE'::text, 'SVG'::text]))),
    CONSTRAINT media_asset_mime_check CHECK ((mime = ANY (ARRAY['image/jpeg'::text, 'image/png'::text, 'image/webp'::text]))),
    CONSTRAINT media_asset_status_check CHECK ((status = ANY (ARRAY['PENDING'::text, 'READY'::text, 'FAILED'::text])))
);

CREATE TABLE catalog.outbox (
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

CREATE SEQUENCE catalog.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE catalog.outbox_seq OWNED BY catalog.outbox.seq;

CREATE TABLE catalog.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

CREATE TABLE catalog.seat (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    venue_id uuid NOT NULL,
    section_id uuid NOT NULL,
    row_label text NOT NULL,
    seat_number text NOT NULL,
    row_order integer NOT NULL,
    pos_in_row integer NOT NULL,
    attributes jsonb DEFAULT '{}'::jsonb NOT NULL,
    is_deleted boolean DEFAULT false NOT NULL,
    x numeric,
    y numeric
);

CREATE TABLE catalog.show (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    event_id uuid NOT NULL,
    venue_id uuid NOT NULL,
    name text,
    starts_at timestamp with time zone NOT NULL,
    ends_at timestamp with time zone NOT NULL,
    doors_open_at timestamp with time zone,
    status catalog.show_status DEFAULT 'SCHEDULED'::catalog.show_status NOT NULL,
    max_tickets_per_customer integer,
    rescheduled_from timestamp with time zone,
    ticket_type_seq smallint DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    has_seating boolean DEFAULT false NOT NULL,
    seats_materialized_at timestamp with time zone,
    seatmap_view_box integer[],
    CONSTRAINT show_check CHECK ((ends_at > starts_at)),
    CONSTRAINT show_seatmap_view_box_check CHECK (((seatmap_view_box IS NULL) OR (cardinality(seatmap_view_box) = 4)))
);

CREATE TABLE catalog.ticket_type (
    id uuid NOT NULL,
    show_id uuid NOT NULL,
    seq_no smallint NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    description text DEFAULT ''::text NOT NULL,
    price bigint NOT NULL,
    mode catalog.inventory_mode NOT NULL,
    zone_code text,
    status text DEFAULT 'ACTIVE'::text NOT NULL,
    sale_starts_at timestamp with time zone NOT NULL,
    sale_ends_at timestamp with time zone NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    min_per_order smallint DEFAULT 1 NOT NULL,
    max_per_order smallint DEFAULT 10 NOT NULL,
    initial_capacity integer,
    inventory_buckets smallint DEFAULT 1 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT catalog_ticket_type_def_check CHECK ((sale_ends_at > sale_starts_at)),
    CONSTRAINT catalog_ticket_type_def_check1 CHECK (((min_per_order >= 1) AND (max_per_order >= min_per_order) AND (max_per_order <= 50))),
    CONSTRAINT catalog_ticket_type_def_check2 CHECK ((((mode = 'GA'::catalog.inventory_mode) AND (initial_capacity IS NOT NULL) AND (initial_capacity >= 0)) OR ((mode = 'SEATED'::catalog.inventory_mode) AND (initial_capacity IS NULL)))),
    CONSTRAINT catalog_ticket_type_def_check3 CHECK (((zone_code IS NULL) OR (mode = 'GA'::catalog.inventory_mode))),
    CONSTRAINT catalog_ticket_type_def_inventory_buckets_check CHECK (((inventory_buckets >= 1) AND (inventory_buckets <= 64))),
    CONSTRAINT catalog_ticket_type_def_price_check CHECK ((price >= 0)),
    CONSTRAINT catalog_ticket_type_def_seq_no_check CHECK ((seq_no >= 1)),
    CONSTRAINT catalog_ticket_type_def_status_check CHECK ((status = ANY (ARRAY['ACTIVE'::text, 'PAUSED'::text, 'HIDDEN'::text])))
);

CREATE TABLE catalog.venue (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    name text NOT NULL,
    province_code text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    seatmap_view_box integer[],
    seatmap_version integer DEFAULT 0 NOT NULL,
    CONSTRAINT venue_seatmap_view_box_check CHECK (((seatmap_view_box IS NULL) OR (cardinality(seatmap_view_box) = 4)))
);

CREATE TABLE catalog.venue_section (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    venue_id uuid NOT NULL,
    name text NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    priority integer DEFAULT 100 NOT NULL,
    code text,
    geometry text,
    color text,
    is_zone boolean DEFAULT false NOT NULL,
    CONSTRAINT venue_section_color_check CHECK (((color IS NULL) OR (color ~ '^#[0-9a-fA-F]{6}$'::text)))
);

ALTER TABLE ONLY catalog.job ALTER COLUMN id SET DEFAULT nextval('catalog.job_id_seq'::regclass);

ALTER TABLE ONLY catalog.outbox ALTER COLUMN seq SET DEFAULT nextval('catalog.outbox_seq'::regclass);

ALTER TABLE ONLY catalog.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.availability_proj
    ADD CONSTRAINT availability_proj_pkey PRIMARY KEY (show_id);

ALTER TABLE ONLY catalog.ticket_type
    ADD CONSTRAINT catalog_ticket_type_def_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.ticket_type
    ADD CONSTRAINT catalog_ticket_type_def_show_id_code_key UNIQUE (show_id, code);

ALTER TABLE ONLY catalog.ticket_type
    ADD CONSTRAINT catalog_ticket_type_def_show_id_seq_no_key UNIQUE (show_id, seq_no);

ALTER TABLE ONLY catalog.category
    ADD CONSTRAINT category_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.event
    ADD CONSTRAINT event_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.event_slug_history
    ADD CONSTRAINT event_slug_history_pkey PRIMARY KEY (old_slug);

ALTER TABLE ONLY catalog.event
    ADD CONSTRAINT event_slug_key UNIQUE (slug);

ALTER TABLE ONLY catalog.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY catalog.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY catalog.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.media_asset
    ADD CONSTRAINT media_asset_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.media_asset
    ADD CONSTRAINT media_asset_s3_key_key UNIQUE (s3_key);

ALTER TABLE ONLY catalog.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

ALTER TABLE ONLY catalog.seat
    ADD CONSTRAINT seat_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.show
    ADD CONSTRAINT show_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.venue
    ADD CONSTRAINT venue_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.venue_section
    ADD CONSTRAINT venue_section_pkey PRIMARY KEY (id);

ALTER TABLE ONLY catalog.venue_section
    ADD CONSTRAINT venue_section_venue_code_key UNIQUE (venue_id, code);

CREATE INDEX audit_log_target ON catalog.audit_log USING btree (target, created_at);

CREATE INDEX availability_proj_event ON catalog.availability_proj USING btree (event_id);

CREATE INDEX catalog_ticket_type_def_show_idx ON catalog.ticket_type USING btree (show_id, sort_order);

CREATE UNIQUE INDEX catalog_ticket_type_def_show_zone_uq ON catalog.ticket_type USING btree (show_id, zone_code) WHERE (zone_code IS NOT NULL);

CREATE INDEX event_category_idx ON catalog.event USING btree (category_id, first_show_at) WHERE is_listed;

CREATE INDEX event_listing_idx ON catalog.event USING btree (status, first_show_at) WHERE is_listed;

CREATE INDEX event_slug_history_event_idx ON catalog.event_slug_history USING btree (event_id);

CREATE INDEX inbox_received ON catalog.inbox USING btree (received_at);

CREATE INDEX job_due ON catalog.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX outbox_parked ON catalog.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON catalog.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON catalog.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON catalog.outbox USING btree (seq) WHERE (published_at IS NULL);

CREATE UNIQUE INDEX seat_live_number_uq ON catalog.seat USING btree (section_id, row_label, seat_number) WHERE (NOT is_deleted);

CREATE UNIQUE INDEX seat_live_pos_uq ON catalog.seat USING btree (section_id, row_label, pos_in_row) WHERE (NOT is_deleted);

CREATE INDEX seat_venue_idx ON catalog.seat USING btree (venue_id) WHERE (NOT is_deleted);

CREATE INDEX show_event_idx ON catalog.show USING btree (event_id, starts_at);

CREATE INDEX venue_section_venue_idx ON catalog.venue_section USING btree (venue_id, sort_order);

ALTER TABLE ONLY catalog.ticket_type
    ADD CONSTRAINT catalog_ticket_type_def_show_id_fkey FOREIGN KEY (show_id) REFERENCES catalog.show(id);

ALTER TABLE ONLY catalog.event
    ADD CONSTRAINT event_category_id_fkey FOREIGN KEY (category_id) REFERENCES catalog.category(id);

ALTER TABLE ONLY catalog.event
    ADD CONSTRAINT event_cover_media_id_fkey FOREIGN KEY (cover_media_id) REFERENCES catalog.media_asset(id);

ALTER TABLE ONLY catalog.event_slug_history
    ADD CONSTRAINT event_slug_history_event_id_fkey FOREIGN KEY (event_id) REFERENCES catalog.event(id);

ALTER TABLE ONLY catalog.seat
    ADD CONSTRAINT seat_section_id_fkey FOREIGN KEY (section_id) REFERENCES catalog.venue_section(id) ON DELETE RESTRICT;

ALTER TABLE ONLY catalog.seat
    ADD CONSTRAINT seat_venue_id_fkey FOREIGN KEY (venue_id) REFERENCES catalog.venue(id);

ALTER TABLE ONLY catalog.show
    ADD CONSTRAINT show_event_id_fkey FOREIGN KEY (event_id) REFERENCES catalog.event(id);

ALTER TABLE ONLY catalog.show
    ADD CONSTRAINT show_venue_id_fkey FOREIGN KEY (venue_id) REFERENCES catalog.venue(id);

ALTER TABLE ONLY catalog.venue_section
    ADD CONSTRAINT venue_section_venue_id_fkey FOREIGN KEY (venue_id) REFERENCES catalog.venue(id) ON DELETE CASCADE;

GRANT ALL ON SCHEMA catalog TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.audit_log TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.availability_proj TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.category TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.event TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.event_slug_history TO svc_catalog;

GRANT SELECT ON TABLE catalog.goose_db_version TO svc_catalog;

GRANT ALL ON SEQUENCE catalog.goose_db_version_id_seq TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.inbox TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.job TO svc_catalog;

GRANT ALL ON SEQUENCE catalog.job_id_seq TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.media_asset TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.outbox TO svc_catalog;

GRANT ALL ON SEQUENCE catalog.outbox_seq TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.periodic_lease TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.seat TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.show TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.ticket_type TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.venue TO svc_catalog;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE catalog.venue_section TO svc_catalog;

ALTER DEFAULT PRIVILEGES IN SCHEMA catalog GRANT ALL ON SEQUENCES TO svc_catalog;

ALTER DEFAULT PRIVILEGES IN SCHEMA catalog GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_catalog;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
