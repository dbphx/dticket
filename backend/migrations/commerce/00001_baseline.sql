-- +goose Up
-- Generated from the legacy chains public 31, commerce 13 by
--   go test -tags int ./migrations/legacy -run TestGenerateBaselines -update
-- (pg_dump --schema-only --no-owner -n commerce, normalised by schemadump.Baseline). Never edit it by hand: a fix
-- is a forward migration 00002_* (spec 2026-12-09-db-per-service §3.2).
-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_commerce') THEN
    CREATE ROLE svc_commerce NOLOGIN;
  END IF;
END $$;
-- +goose StatementEnd
ALTER ROLE svc_commerce SET search_path = commerce;
CREATE SCHEMA IF NOT EXISTS commerce;
REVOKE ALL ON SCHEMA commerce FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA commerce TO svc_commerce;
REVOKE ALL ON SCHEMA public FROM PUBLIC;
SET LOCAL check_function_bodies = false;

CREATE TYPE commerce.attempt_status AS ENUM (
    'CREATED',
    'PENDING',
    'SUCCEEDED',
    'FAILED',
    'EXPIRED',
    'AMOUNT_MISMATCH'
);

CREATE TYPE commerce.hold_status AS ENUM (
    'ACTIVE',
    'CONVERTED',
    'RELEASED',
    'EXPIRED'
);

CREATE TYPE commerce.inventory_mode AS ENUM (
    'GA',
    'SEATED'
);

CREATE TYPE commerce.order_channel AS ENUM (
    'web',
    'admin_comp',
    'box_office'
);

CREATE TYPE commerce.order_status AS ENUM (
    'PENDING_PAYMENT',
    'PAID',
    'FULFILLED',
    'EXPIRED',
    'CANCELLED',
    'PARTIALLY_REFUNDED',
    'REFUNDED'
);

CREATE TYPE commerce.payment_provider AS ENUM (
    'VNPAY',
    'MOMO',
    'ZALOPAY',
    'FREE',
    'OFFLINE',
    'MOCK'
);

CREATE TYPE commerce.refund_kind AS ENUM (
    'CUSTOMER',
    'EVENT_CANCELLED',
    'LATE_PAYMENT',
    'DUPLICATE_PAYMENT',
    'AMOUNT_MISMATCH',
    'SALE_CANCELLED'
);

CREATE TYPE commerce.refund_method AS ENUM (
    'PROVIDER_API',
    'BANK_TRANSFER'
);

CREATE TYPE commerce.refund_status AS ENUM (
    'REQUESTED',
    'APPROVED',
    'PROCESSING',
    'SUCCEEDED',
    'FAILED',
    'MANUAL_REQUIRED',
    'REJECTED'
);

CREATE TYPE commerce.show_seat_status AS ENUM (
    'available',
    'held',
    'sold',
    'blocked'
);

CREATE TABLE commerce.audit_log (
    id uuid NOT NULL,
    actor uuid NOT NULL,
    action text NOT NULL,
    target text NOT NULL,
    details jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE commerce.customer_proj (
    customer_id uuid NOT NULL,
    status text NOT NULL,
    phone_verified boolean NOT NULL,
    full_name text,
    email text,
    phone text,
    version bigint NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE commerce.customer_show_quota (
    show_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    held_qty integer DEFAULT 0 NOT NULL,
    sold_qty integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT customer_show_quota_held_qty_check CHECK ((held_qty >= 0)),
    CONSTRAINT customer_show_quota_sold_qty_check CHECK ((sold_qty >= 0))
);

CREATE TABLE commerce.hold (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    show_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    status commerce.hold_status DEFAULT 'ACTIVE'::commerce.hold_status NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    total_qty integer NOT NULL,
    ended_at timestamp with time zone,
    end_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT hold_check CHECK (((status = 'ACTIVE'::commerce.hold_status) = (ended_at IS NULL))),
    CONSTRAINT hold_total_qty_check CHECK ((total_qty > 0))
);

CREATE TABLE commerce.hold_line (
    hold_id uuid NOT NULL,
    ticket_type_id uuid NOT NULL,
    qty integer NOT NULL,
    bucket_no smallint DEFAULT 0 NOT NULL,
    CONSTRAINT hold_line_qty_check CHECK ((qty > 0))
);

CREATE TABLE commerce.idempotency_key (
    scope text NOT NULL,
    key text NOT NULL,
    route text NOT NULL,
    request_hash bytea NOT NULL,
    status text DEFAULT 'IN_PROGRESS'::text NOT NULL,
    response_status integer,
    response_body jsonb,
    locked_until timestamp with time zone DEFAULT (now() + '00:00:30'::interval) NOT NULL,
    lease uuid DEFAULT gen_random_uuid() NOT NULL,
    expires_at timestamp with time zone DEFAULT (now() + '24:00:00'::interval) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT idempotency_key_status_check CHECK ((status = ANY (ARRAY['IN_PROGRESS'::text, 'COMPLETED'::text])))
);

CREATE TABLE commerce.inbox (
    consumer text NOT NULL,
    event_id uuid NOT NULL,
    received_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE commerce.instance_heartbeat (
    instance_id text NOT NULL,
    seen_at timestamp with time zone NOT NULL
);

CREATE TABLE commerce.job (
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

CREATE SEQUENCE commerce.job_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE commerce.job_id_seq OWNED BY commerce.job.id;

CREATE TABLE commerce.order_item (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    ticket_type_id uuid NOT NULL,
    show_seat_id uuid,
    seat_label text,
    unit_price bigint NOT NULL,
    discount_amount bigint DEFAULT 0 NOT NULL,
    service_fee_amount bigint DEFAULT 0 NOT NULL,
    refunded_amount bigint DEFAULT 0 NOT NULL,
    status text DEFAULT 'ACTIVE'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT order_item_check CHECK (((discount_amount >= 0) AND (discount_amount <= unit_price))),
    CONSTRAINT order_item_refunded_amount_check CHECK ((refunded_amount >= 0)),
    CONSTRAINT order_item_service_fee_amount_check CHECK ((service_fee_amount >= 0)),
    CONSTRAINT order_item_status_check CHECK ((status = ANY (ARRAY['ACTIVE'::text, 'REFUND_PENDING'::text, 'REFUNDED'::text]))),
    CONSTRAINT order_item_unit_price_check CHECK ((unit_price >= 0))
);

CREATE TABLE commerce.order_status_history (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    from_status commerce.order_status,
    to_status commerce.order_status NOT NULL,
    reason text,
    actor_type text DEFAULT 'SYSTEM'::text NOT NULL,
    actor_id uuid,
    metadata jsonb,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT order_status_history_actor_type_check CHECK ((actor_type = ANY (ARRAY['SYSTEM'::text, 'CUSTOMER'::text, 'STAFF'::text, 'PROVIDER'::text])))
);

CREATE TABLE commerce.orders (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    code text NOT NULL,
    customer_id uuid NOT NULL,
    event_id uuid NOT NULL,
    show_id uuid NOT NULL,
    status commerce.order_status DEFAULT 'PENDING_PAYMENT'::commerce.order_status NOT NULL,
    hold_id uuid,
    currency character(3) DEFAULT 'VND'::bpchar NOT NULL,
    subtotal_amount bigint NOT NULL,
    discount_amount bigint DEFAULT 0 NOT NULL,
    service_fee_amount bigint DEFAULT 0 NOT NULL,
    payment_fee_amount bigint DEFAULT 0 NOT NULL,
    total_amount bigint NOT NULL,
    refunded_amount bigint DEFAULT 0 NOT NULL,
    pricing_locked boolean DEFAULT false NOT NULL,
    pricing_snapshot jsonb NOT NULL,
    paid_attempt_id uuid,
    buyer_name text,
    buyer_email text,
    buyer_phone text,
    invoice_request jsonb,
    expires_at timestamp with time zone,
    paid_at timestamp with time zone,
    fulfilled_at timestamp with time zone,
    expired_at timestamp with time zone,
    cancelled_at timestamp with time zone,
    channel commerce.order_channel DEFAULT 'web'::commerce.order_channel NOT NULL,
    attribution jsonb,
    admission_jti text,
    version integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    admission_dup boolean DEFAULT false NOT NULL,
    CONSTRAINT orders_check CHECK (((discount_amount >= 0) AND (discount_amount <= subtotal_amount))),
    CONSTRAINT orders_check1 CHECK ((total_amount = (((subtotal_amount - discount_amount) + service_fee_amount) + payment_fee_amount))),
    CONSTRAINT orders_check2 CHECK (((refunded_amount >= 0) AND (refunded_amount <= total_amount))),
    CONSTRAINT orders_currency_check CHECK ((currency = 'VND'::bpchar)),
    CONSTRAINT orders_payment_fee_amount_check CHECK ((payment_fee_amount >= 0)),
    CONSTRAINT orders_service_fee_amount_check CHECK ((service_fee_amount >= 0)),
    CONSTRAINT orders_subtotal_amount_check CHECK ((subtotal_amount >= 0))
);

COMMENT ON COLUMN commerce.orders.admission_dup IS 'GO-API-124: a live order created before orders_one_live_per_admission while another live order of the same admission existed (kept, out of the index)';

CREATE TABLE commerce.outbox (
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

CREATE SEQUENCE commerce.outbox_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE commerce.outbox_seq OWNED BY commerce.outbox.seq;

CREATE TABLE commerce.payment_attempt (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    seq integer NOT NULL,
    provider commerce.payment_provider NOT NULL,
    method text NOT NULL,
    provider_ref text NOT NULL,
    provider_request_id text,
    provider_txn_id text,
    amount bigint NOT NULL,
    payment_fee_amount bigint DEFAULT 0 NOT NULL,
    provider_fee_estimate bigint DEFAULT 0 NOT NULL,
    pricing_snapshot jsonb NOT NULL,
    status commerce.attempt_status DEFAULT 'CREATED'::commerce.attempt_status NOT NULL,
    result_code text,
    result_message text,
    result_source text,
    pay_url text,
    provider_created_at timestamp with time zone,
    expires_at timestamp with time zone,
    succeeded_at timestamp with time zone,
    failed_at timestamp with time zone,
    query_count integer DEFAULT 0 NOT NULL,
    last_queried_at timestamp with time zone,
    client_ip text,
    user_agent text,
    payer_fingerprint text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    pending_code text,
    handback_since timestamp with time zone,
    CONSTRAINT payment_attempt_check CHECK (((amount >= 0) AND ((amount > 0) OR (provider = 'FREE'::commerce.payment_provider)))),
    CONSTRAINT payment_attempt_result_source_check CHECK ((result_source = ANY (ARRAY['IPN'::text, 'QUERY'::text, 'RECONCILIATION'::text, 'RETURN_QUERY'::text])))
);

CREATE TABLE commerce.payment_callback_log (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    provider commerce.payment_provider NOT NULL,
    channel text NOT NULL,
    provider_ref text,
    payload jsonb NOT NULL,
    signature_valid boolean NOT NULL,
    outcome text NOT NULL,
    response_body text,
    received_at timestamp with time zone DEFAULT now() NOT NULL,
    remote_ip inet,
    CONSTRAINT payment_callback_log_channel_check CHECK ((channel = ANY (ARRAY['IPN'::text, 'RETURN'::text, 'QUERY_RESPONSE'::text, 'REFUND_RESPONSE'::text]))),
    CONSTRAINT payment_callback_log_outcome_check CHECK ((outcome = ANY (ARRAY['APPLIED'::text, 'DUPLICATE'::text, 'REJECTED_SIGNATURE'::text, 'AMOUNT_MISMATCH'::text, 'NOT_FOUND'::text, 'ERROR'::text])))
);

CREATE TABLE commerce.payment_gateway_health (
    provider text NOT NULL,
    bucket timestamp with time zone NOT NULL,
    shard smallint NOT NULL,
    failures integer DEFAULT 0 NOT NULL,
    successes integer DEFAULT 0 NOT NULL
);

CREATE TABLE commerce.payment_incident (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid,
    attempt_id uuid,
    type text NOT NULL,
    status text DEFAULT 'OPEN'::text NOT NULL,
    details jsonb DEFAULT '{}'::jsonb NOT NULL,
    resolved_by uuid,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT payment_incident_status_check CHECK ((status = ANY (ARRAY['OPEN'::text, 'RESOLVED'::text]))),
    CONSTRAINT payment_incident_type_check CHECK ((type = ANY (ARRAY['LATE_PAYMENT_NO_INVENTORY'::text, 'DUPLICATE_PAYMENT'::text, 'AMOUNT_MISMATCH'::text, 'SIGNATURE_FAILURE_BURST'::text, 'RECON_DIFF'::text, 'REFUND_FAILED'::text, 'REFUND_STALLED'::text, 'PAYMENT_UNCONFIRMED'::text, 'GATEWAY_API_DOWN'::text, 'GATEWAY_NO_WORKER'::text])))
);

CREATE TABLE commerce.payment_method_config (
    method text NOT NULL,
    provider commerce.payment_provider NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    fee_bps integer DEFAULT 0 NOT NULL,
    fee_fixed bigint DEFAULT 0 NOT NULL,
    min_amount bigint,
    max_amount bigint,
    label text DEFAULT ''::text NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT payment_method_config_fee_bps_check CHECK (((fee_bps >= 0) AND (fee_bps <= 10000))),
    CONSTRAINT payment_method_config_fee_fixed_check CHECK ((fee_fixed >= 0)),
    CONSTRAINT payment_method_config_max_amount_check CHECK ((max_amount >= 0)),
    CONSTRAINT payment_method_config_min_amount_check CHECK ((min_amount >= 0))
);

CREATE TABLE commerce.periodic_lease (
    name text NOT NULL,
    holder text,
    until timestamp with time zone NOT NULL
);

CREATE TABLE commerce.refund (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    order_id uuid NOT NULL,
    payment_attempt_id uuid NOT NULL,
    batch_id uuid,
    kind commerce.refund_kind NOT NULL,
    status commerce.refund_status DEFAULT 'REQUESTED'::commerce.refund_status NOT NULL,
    method commerce.refund_method DEFAULT 'PROVIDER_API'::commerce.refund_method NOT NULL,
    amount bigint NOT NULL,
    fee_retained_amount bigint DEFAULT 0 NOT NULL,
    reason text,
    provider_refund_ref text,
    provider_refund_txn_id text,
    bank_account bytea,
    transfer_proof_key text,
    source text DEFAULT 'SYSTEM'::text NOT NULL,
    requested_by uuid,
    approved_by uuid,
    completed_by uuid,
    approved_at timestamp with time zone,
    completed_at timestamp with time zone,
    attempt_count integer DEFAULT 0 NOT NULL,
    failure_reason text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    gateway_errors integer DEFAULT 0 NOT NULL,
    handback_since timestamp with time zone,
    CONSTRAINT refund_amount_check CHECK ((amount > 0)),
    CONSTRAINT refund_check CHECK (((approved_by IS NULL) OR (approved_by <> requested_by))),
    CONSTRAINT refund_fee_retained_amount_check CHECK ((fee_retained_amount >= 0)),
    CONSTRAINT refund_source_check CHECK ((source = ANY (ARRAY['CUSTOMER_REQUEST'::text, 'ADMIN'::text, 'SYSTEM'::text])))
);

CREATE TABLE commerce.refund_batch (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    show_id uuid NOT NULL,
    trigger text NOT NULL,
    status text DEFAULT 'RUNNING'::text NOT NULL,
    total_orders integer DEFAULT 0 NOT NULL,
    succeeded integer DEFAULT 0 NOT NULL,
    failed integer DEFAULT 0 NOT NULL,
    created_by uuid,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT refund_batch_status_check CHECK ((status = ANY (ARRAY['RUNNING'::text, 'COMPLETED'::text, 'COMPLETED_WITH_ERRORS'::text]))),
    CONSTRAINT refund_batch_trigger_check CHECK ((trigger = ANY (ARRAY['SHOW_CANCELLED'::text, 'MANUAL'::text])))
);

CREATE TABLE commerce.refund_item (
    refund_id uuid NOT NULL,
    order_item_id uuid NOT NULL,
    amount bigint NOT NULL,
    CONSTRAINT refund_item_amount_check CHECK ((amount > 0))
);

CREATE TABLE commerce.risk_checkout_event (
    order_id uuid NOT NULL,
    customer_id uuid NOT NULL,
    show_id uuid NOT NULL,
    ip inet,
    device_hash text,
    created_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE commerce.risk_flag (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    customer_id uuid NOT NULL,
    show_id uuid NOT NULL,
    order_id uuid,
    rule text NOT NULL,
    score integer NOT NULL,
    details jsonb DEFAULT '{}'::jsonb NOT NULL,
    status text DEFAULT 'OPEN'::text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    resolved_at timestamp with time zone,
    resolved_by uuid,
    CONSTRAINT risk_flag_rule_check CHECK ((rule = ANY (ARRAY['SUPERHUMAN_CHECKOUT'::text, 'TYPE_SWEEP'::text, 'IP_FANOUT_ORDER'::text, 'DEVICE_FANOUT_ORDER'::text, 'PAYMENT_FANOUT'::text, 'TURNSTILE_LOWSCORE'::text]))),
    CONSTRAINT risk_flag_score_check CHECK ((score >= 0)),
    CONSTRAINT risk_flag_status_check CHECK ((status = ANY (ARRAY['OPEN'::text, 'DISMISSED'::text, 'ACTIONED'::text])))
);

CREATE TABLE commerce.sale_event (
    id uuid NOT NULL,
    status text,
    sale_stopped boolean DEFAULT false NOT NULL,
    cancelled boolean DEFAULT false NOT NULL,
    title text,
    slug text,
    hold_ttl_seconds integer,
    max_per_customer_per_show integer,
    version bigint NOT NULL
);

CREATE TABLE commerce.sale_show (
    id uuid NOT NULL,
    event_id uuid NOT NULL,
    status text,
    starts_at timestamp with time zone,
    venue_name text,
    venue_address text,
    max_per_customer integer,
    seatmap_view_box jsonb,
    venue_id uuid,
    name text
);

CREATE TABLE commerce.show_seat (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    show_id uuid NOT NULL,
    seat_id uuid NOT NULL,
    idx integer NOT NULL,
    section_id uuid NOT NULL,
    row_label text NOT NULL,
    seat_number text NOT NULL,
    row_order integer NOT NULL,
    pos_in_row integer NOT NULL,
    rank integer NOT NULL,
    ticket_type_id uuid,
    status commerce.show_seat_status DEFAULT 'blocked'::commerce.show_seat_status NOT NULL,
    block_reason text,
    hold_id uuid,
    order_id uuid,
    version integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    x numeric,
    y numeric,
    CONSTRAINT show_seat_block_reason_check CHECK ((block_reason = ANY (ARRAY['KILL'::text, 'HOUSE'::text, 'UNASSIGNED'::text, 'ADMIN'::text]))),
    CONSTRAINT show_seat_check CHECK (((status = 'held'::commerce.show_seat_status) = (hold_id IS NOT NULL))),
    CONSTRAINT show_seat_check1 CHECK (((status = 'sold'::commerce.show_seat_status) = (order_id IS NOT NULL))),
    CONSTRAINT show_seat_check2 CHECK (((status = 'blocked'::commerce.show_seat_status) = (block_reason IS NOT NULL))),
    CONSTRAINT show_seat_check3 CHECK (((status <> ALL (ARRAY['available'::commerce.show_seat_status, 'held'::commerce.show_seat_status, 'sold'::commerce.show_seat_status])) OR (ticket_type_id IS NOT NULL)))
);

CREATE TABLE commerce.show_section (
    show_id uuid NOT NULL,
    section_id uuid NOT NULL,
    code text,
    name text NOT NULL,
    geometry text,
    color text,
    sort_order integer DEFAULT 0 NOT NULL,
    is_zone boolean DEFAULT false NOT NULL
);

CREATE TABLE commerce.ticket_type (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    show_id uuid NOT NULL,
    seq_no smallint NOT NULL,
    code text NOT NULL,
    name text NOT NULL,
    name_en text,
    description text DEFAULT ''::text NOT NULL,
    price bigint NOT NULL,
    color text DEFAULT '#888888'::text NOT NULL,
    mode commerce.inventory_mode NOT NULL,
    capacity integer,
    held_count integer DEFAULT 0 NOT NULL,
    sold_count integer DEFAULT 0 NOT NULL,
    inventory_buckets smallint DEFAULT 1 NOT NULL,
    min_per_order smallint DEFAULT 1 NOT NULL,
    max_per_order smallint DEFAULT 10 NOT NULL,
    sale_starts_at timestamp with time zone NOT NULL,
    sale_ends_at timestamp with time zone NOT NULL,
    status text DEFAULT 'ACTIVE'::text NOT NULL,
    sort_order integer DEFAULT 0 NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    zone_code text,
    CONSTRAINT ticket_type_check CHECK ((sale_ends_at > sale_starts_at)),
    CONSTRAINT ticket_type_check1 CHECK (((min_per_order >= 1) AND (max_per_order >= min_per_order) AND (max_per_order <= 50))),
    CONSTRAINT ticket_type_check2 CHECK ((((mode = 'GA'::commerce.inventory_mode) AND (capacity IS NOT NULL) AND (capacity >= 0)) OR ((mode = 'SEATED'::commerce.inventory_mode) AND (capacity IS NULL)))),
    CONSTRAINT ticket_type_check3 CHECK (((mode = 'GA'::commerce.inventory_mode) OR ((held_count = 0) AND (sold_count = 0)))),
    CONSTRAINT ticket_type_inventory_buckets_check CHECK (((inventory_buckets >= 1) AND (inventory_buckets <= 64))),
    CONSTRAINT ticket_type_no_oversell CHECK (((held_count >= 0) AND (sold_count >= 0) AND ((held_count + sold_count) <= capacity))),
    CONSTRAINT ticket_type_price_check CHECK ((price >= 0)),
    CONSTRAINT ticket_type_seq_no_check CHECK ((seq_no >= 1)),
    CONSTRAINT ticket_type_status_check CHECK ((status = ANY (ARRAY['ACTIVE'::text, 'PAUSED'::text, 'HIDDEN'::text]))),
    CONSTRAINT ticket_type_zone_ga CHECK (((zone_code IS NULL) OR (mode = 'GA'::commerce.inventory_mode)))
);

CREATE TABLE commerce.ticket_type_bucket (
    ticket_type_id uuid NOT NULL,
    bucket_no smallint NOT NULL,
    capacity integer NOT NULL,
    held_count integer DEFAULT 0 NOT NULL,
    sold_count integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ticket_type_bucket_capacity_check CHECK ((capacity >= 0)),
    CONSTRAINT ticket_type_bucket_no_oversell CHECK (((held_count >= 0) AND (sold_count >= 0) AND ((held_count + sold_count) <= capacity)))
);

CREATE TABLE commerce.wr_queue (
    queue_id text NOT NULL,
    session_id uuid NOT NULL,
    event_id uuid,
    state text NOT NULL,
    prequeue_at timestamp with time zone NOT NULL,
    opens_at timestamp with time zone NOT NULL,
    closes_at timestamp with time zone,
    epoch bigint NOT NULL,
    hold_budget integer NOT NULL,
    hold_rate integer NOT NULL,
    version bigint NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE commerce.wr_revocation (
    session_id uuid NOT NULL,
    kind text NOT NULL,
    subject uuid NOT NULL,
    queue_id text NOT NULL,
    epoch bigint NOT NULL,
    revoked_at timestamp with time zone NOT NULL,
    applied_at timestamp with time zone DEFAULT now() NOT NULL,
    expires_at timestamp with time zone,
    CONSTRAINT wr_revocation_kind_check CHECK ((kind = ANY (ARRAY['customer'::text, 'admission'::text])))
);

ALTER TABLE ONLY commerce.job ALTER COLUMN id SET DEFAULT nextval('commerce.job_id_seq'::regclass);

ALTER TABLE ONLY commerce.outbox ALTER COLUMN seq SET DEFAULT nextval('commerce.outbox_seq'::regclass);

ALTER TABLE ONLY commerce.audit_log
    ADD CONSTRAINT audit_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.customer_proj
    ADD CONSTRAINT customer_proj_pkey PRIMARY KEY (customer_id);

ALTER TABLE ONLY commerce.customer_show_quota
    ADD CONSTRAINT customer_show_quota_pkey PRIMARY KEY (show_id, customer_id);

ALTER TABLE ONLY commerce.hold_line
    ADD CONSTRAINT hold_line_hold_id_ticket_type_id_key UNIQUE (hold_id, ticket_type_id);

ALTER TABLE ONLY commerce.hold
    ADD CONSTRAINT hold_order_id_key UNIQUE (order_id);

ALTER TABLE ONLY commerce.hold
    ADD CONSTRAINT hold_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.idempotency_key
    ADD CONSTRAINT idempotency_key_pkey PRIMARY KEY (scope, key);

ALTER TABLE ONLY commerce.inbox
    ADD CONSTRAINT inbox_pkey PRIMARY KEY (consumer, event_id);

ALTER TABLE ONLY commerce.instance_heartbeat
    ADD CONSTRAINT instance_heartbeat_pkey PRIMARY KEY (instance_id);

ALTER TABLE ONLY commerce.job
    ADD CONSTRAINT job_dedupe_key_key UNIQUE (dedupe_key);

ALTER TABLE ONLY commerce.job
    ADD CONSTRAINT job_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.order_item
    ADD CONSTRAINT order_item_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.order_status_history
    ADD CONSTRAINT order_status_history_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.orders
    ADD CONSTRAINT orders_code_key UNIQUE (code);

ALTER TABLE ONLY commerce.orders
    ADD CONSTRAINT orders_hold_id_key UNIQUE (hold_id);

ALTER TABLE ONLY commerce.orders
    ADD CONSTRAINT orders_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.outbox
    ADD CONSTRAINT outbox_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.payment_attempt
    ADD CONSTRAINT payment_attempt_order_id_seq_key UNIQUE (order_id, seq);

ALTER TABLE ONLY commerce.payment_attempt
    ADD CONSTRAINT payment_attempt_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.payment_callback_log
    ADD CONSTRAINT payment_callback_log_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.payment_gateway_health
    ADD CONSTRAINT payment_gateway_health_pkey PRIMARY KEY (provider, bucket, shard);

ALTER TABLE ONLY commerce.payment_incident
    ADD CONSTRAINT payment_incident_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.payment_method_config
    ADD CONSTRAINT payment_method_config_pkey PRIMARY KEY (method);

ALTER TABLE ONLY commerce.periodic_lease
    ADD CONSTRAINT periodic_lease_pkey PRIMARY KEY (name);

ALTER TABLE ONLY commerce.refund_batch
    ADD CONSTRAINT refund_batch_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.refund_item
    ADD CONSTRAINT refund_item_refund_id_order_item_id_key UNIQUE (refund_id, order_item_id);

ALTER TABLE ONLY commerce.refund
    ADD CONSTRAINT refund_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.refund
    ADD CONSTRAINT refund_provider_refund_ref_key UNIQUE (provider_refund_ref);

ALTER TABLE ONLY commerce.risk_checkout_event
    ADD CONSTRAINT risk_checkout_event_pkey PRIMARY KEY (order_id);

ALTER TABLE ONLY commerce.risk_flag
    ADD CONSTRAINT risk_flag_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.sale_event
    ADD CONSTRAINT sale_event_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.sale_show
    ADD CONSTRAINT sale_show_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.show_seat
    ADD CONSTRAINT show_seat_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.show_seat
    ADD CONSTRAINT show_seat_show_id_idx_key UNIQUE (show_id, idx);

ALTER TABLE ONLY commerce.show_seat
    ADD CONSTRAINT show_seat_show_id_seat_id_key UNIQUE (show_id, seat_id);

ALTER TABLE ONLY commerce.show_section
    ADD CONSTRAINT show_section_pkey PRIMARY KEY (show_id, section_id);

ALTER TABLE ONLY commerce.ticket_type_bucket
    ADD CONSTRAINT ticket_type_bucket_pkey PRIMARY KEY (ticket_type_id, bucket_no);

ALTER TABLE ONLY commerce.ticket_type
    ADD CONSTRAINT ticket_type_pkey PRIMARY KEY (id);

ALTER TABLE ONLY commerce.ticket_type
    ADD CONSTRAINT ticket_type_show_id_code_key UNIQUE (show_id, code);

ALTER TABLE ONLY commerce.ticket_type
    ADD CONSTRAINT ticket_type_show_id_seq_no_key UNIQUE (show_id, seq_no);

ALTER TABLE ONLY commerce.wr_queue
    ADD CONSTRAINT wr_queue_pkey PRIMARY KEY (queue_id);

ALTER TABLE ONLY commerce.wr_revocation
    ADD CONSTRAINT wr_revocation_pkey PRIMARY KEY (session_id, kind, subject);

CREATE INDEX audit_log_target ON commerce.audit_log USING btree (target, created_at);

CREATE INDEX hold_expiry_idx ON commerce.hold USING btree (expires_at) WHERE (status = 'ACTIVE'::commerce.hold_status);

CREATE UNIQUE INDEX hold_one_active_per_customer_show ON commerce.hold USING btree (show_id, customer_id) WHERE (status = 'ACTIVE'::commerce.hold_status);

CREATE INDEX idempotency_key_expires ON commerce.idempotency_key USING btree (expires_at);

CREATE INDEX inbox_received ON commerce.inbox USING btree (received_at);

CREATE INDEX job_due ON commerce.job USING btree (queue, run_at) WHERE (done_at IS NULL);

CREATE INDEX order_item_order ON commerce.order_item USING btree (order_id);

CREATE UNIQUE INDEX order_item_seat_uq ON commerce.order_item USING btree (order_id, show_seat_id) WHERE (show_seat_id IS NOT NULL);

CREATE INDEX order_status_history_order ON commerce.order_status_history USING btree (order_id, created_at);

CREATE INDEX orders_buyer_email ON commerce.orders USING btree (lower(buyer_email)) WHERE (buyer_email IS NOT NULL);

CREATE INDEX orders_buyer_phone ON commerce.orders USING btree (buyer_phone) WHERE (buyer_phone IS NOT NULL);

CREATE INDEX orders_channel_paid ON commerce.orders USING btree (channel, paid_at) WHERE (paid_at IS NOT NULL);

CREATE INDEX orders_customer_created ON commerce.orders USING btree (customer_id, created_at DESC);

CREATE INDEX orders_event_status ON commerce.orders USING btree (event_id, status);

CREATE UNIQUE INDEX orders_one_live_per_admission ON commerce.orders USING btree (admission_jti) WHERE ((admission_jti IS NOT NULL) AND (status <> ALL (ARRAY['EXPIRED'::commerce.order_status, 'CANCELLED'::commerce.order_status])) AND (NOT admission_dup));

CREATE INDEX orders_paid_at ON commerce.orders USING btree (paid_at) WHERE (paid_at IS NOT NULL);

CREATE INDEX orders_pending_expiry ON commerce.orders USING btree (expires_at) WHERE (status = 'PENDING_PAYMENT'::commerce.order_status);

CREATE INDEX orders_show_status ON commerce.orders USING btree (show_id, status);

CREATE INDEX outbox_parked ON commerce.outbox USING btree (key, seq) WHERE ((parked_at IS NOT NULL) AND (published_at IS NULL));

CREATE INDEX outbox_published ON commerce.outbox USING btree (published_at) WHERE (published_at IS NOT NULL);

CREATE INDEX outbox_type_created ON commerce.outbox USING btree (type, created_at, id);

CREATE INDEX outbox_unpublished ON commerce.outbox USING btree (seq) WHERE (published_at IS NULL);

CREATE INDEX pa_awaiting_result ON commerce.payment_attempt USING btree (created_at) WHERE ((status = ANY (ARRAY['CREATED'::commerce.attempt_status, 'PENDING'::commerce.attempt_status])) OR ((status = 'EXPIRED'::commerce.attempt_status) AND (result_source IS NULL)));

CREATE INDEX pa_handed_back ON commerce.payment_attempt USING btree (provider) WHERE (handback_since IS NOT NULL);

CREATE INDEX pa_order ON commerce.payment_attempt USING btree (order_id);

CREATE INDEX pa_payer_fingerprint ON commerce.payment_attempt USING btree (payer_fingerprint) WHERE ((payer_fingerprint IS NOT NULL) AND (status = 'SUCCEEDED'::commerce.attempt_status));

CREATE INDEX pa_pending ON commerce.payment_attempt USING btree (created_at) WHERE (status = ANY (ARRAY['CREATED'::commerce.attempt_status, 'PENDING'::commerce.attempt_status]));

CREATE UNIQUE INDEX pa_provider_ref_uq ON commerce.payment_attempt USING btree (provider, provider_ref);

CREATE UNIQUE INDEX pa_provider_txn_uq ON commerce.payment_attempt USING btree (provider, provider_txn_id) WHERE (provider_txn_id IS NOT NULL);

CREATE INDEX payment_callback_log_ref ON commerce.payment_callback_log USING btree (provider, provider_ref, received_at);

CREATE INDEX payment_callback_log_rejected ON commerce.payment_callback_log USING btree (provider, received_at) WHERE (outcome = 'REJECTED_SIGNATURE'::text);

CREATE UNIQUE INDEX payment_incident_gateway_open ON commerce.payment_incident USING btree (type, ((details ->> 'provider'::text))) WHERE ((status = 'OPEN'::text) AND (type = ANY (ARRAY['GATEWAY_API_DOWN'::text, 'GATEWAY_NO_WORKER'::text])));

CREATE UNIQUE INDEX payment_incident_refund_stalled_open ON commerce.payment_incident USING btree (((details ->> 'refundId'::text))) WHERE ((type = 'REFUND_STALLED'::text) AND (status = 'OPEN'::text));

CREATE INDEX payment_incident_status ON commerce.payment_incident USING btree (status, created_at);

CREATE UNIQUE INDEX payment_incident_unconfirmed_once ON commerce.payment_incident USING btree (attempt_id) WHERE (type = 'PAYMENT_UNCONFIRMED'::text);

CREATE UNIQUE INDEX refund_auto_uq ON commerce.refund USING btree (payment_attempt_id, kind) WHERE ((kind = ANY (ARRAY['LATE_PAYMENT'::commerce.refund_kind, 'DUPLICATE_PAYMENT'::commerce.refund_kind, 'SALE_CANCELLED'::commerce.refund_kind, 'AMOUNT_MISMATCH'::commerce.refund_kind])) AND (status <> 'REJECTED'::commerce.refund_status));

CREATE INDEX refund_handed_back ON commerce.refund USING btree (payment_attempt_id) WHERE (handback_since IS NOT NULL);

CREATE INDEX refund_order ON commerce.refund USING btree (order_id);

CREATE INDEX refund_status_idx ON commerce.refund USING btree (status, created_at) WHERE (status = ANY (ARRAY['APPROVED'::commerce.refund_status, 'PROCESSING'::commerce.refund_status, 'FAILED'::commerce.refund_status, 'MANUAL_REQUIRED'::commerce.refund_status]));

CREATE INDEX risk_checkout_event_device ON commerce.risk_checkout_event USING btree (show_id, device_hash, created_at) WHERE (device_hash IS NOT NULL);

CREATE INDEX risk_checkout_event_ip ON commerce.risk_checkout_event USING btree (show_id, ip, created_at) WHERE (ip IS NOT NULL);

CREATE INDEX risk_flag_score ON commerce.risk_flag USING btree (customer_id, show_id, status, created_at);

CREATE INDEX risk_flag_show ON commerce.risk_flag USING btree (show_id, status, created_at DESC);

CREATE INDEX sale_show_event ON commerce.sale_show USING btree (event_id, id);

CREATE INDEX show_seat_avail_idx ON commerce.show_seat USING btree (show_id, ticket_type_id, section_id, row_order, pos_in_row) WHERE (status = 'available'::commerce.show_seat_status);

CREATE INDEX show_seat_hold_idx ON commerce.show_seat USING btree (hold_id) WHERE (hold_id IS NOT NULL);

CREATE INDEX show_seat_order_idx ON commerce.show_seat USING btree (order_id) WHERE (order_id IS NOT NULL);

CREATE INDEX show_seat_seat_idx ON commerce.show_seat USING btree (seat_id);

CREATE INDEX show_seat_updated_idx ON commerce.show_seat USING btree (updated_at);

CREATE INDEX ticket_type_bucket_updated_idx ON commerce.ticket_type_bucket USING btree (updated_at);

CREATE INDEX ticket_type_show_idx ON commerce.ticket_type USING btree (show_id, sort_order);

CREATE UNIQUE INDEX ticket_type_show_zone_uq ON commerce.ticket_type USING btree (show_id, zone_code) WHERE (zone_code IS NOT NULL);

CREATE INDEX wr_revocation_expires ON commerce.wr_revocation USING btree (expires_at) WHERE (expires_at IS NOT NULL);

CREATE INDEX wr_revocation_revoked ON commerce.wr_revocation USING btree (revoked_at);

ALTER TABLE ONLY commerce.hold_line
    ADD CONSTRAINT hold_line_hold_id_fkey FOREIGN KEY (hold_id) REFERENCES commerce.hold(id);

ALTER TABLE ONLY commerce.hold_line
    ADD CONSTRAINT hold_line_ticket_type_id_fkey FOREIGN KEY (ticket_type_id) REFERENCES commerce.ticket_type(id);

ALTER TABLE ONLY commerce.order_item
    ADD CONSTRAINT order_item_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id) ON DELETE RESTRICT;

ALTER TABLE ONLY commerce.order_item
    ADD CONSTRAINT order_item_show_seat_id_fkey FOREIGN KEY (show_seat_id) REFERENCES commerce.show_seat(id);

ALTER TABLE ONLY commerce.order_item
    ADD CONSTRAINT order_item_ticket_type_id_fkey FOREIGN KEY (ticket_type_id) REFERENCES commerce.ticket_type(id);

ALTER TABLE ONLY commerce.order_status_history
    ADD CONSTRAINT order_status_history_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id);

ALTER TABLE ONLY commerce.orders
    ADD CONSTRAINT orders_paid_attempt_fk FOREIGN KEY (paid_attempt_id) REFERENCES commerce.payment_attempt(id);

ALTER TABLE ONLY commerce.payment_attempt
    ADD CONSTRAINT payment_attempt_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id);

ALTER TABLE ONLY commerce.refund
    ADD CONSTRAINT refund_batch_id_fkey FOREIGN KEY (batch_id) REFERENCES commerce.refund_batch(id);

ALTER TABLE ONLY commerce.refund_item
    ADD CONSTRAINT refund_item_order_item_id_fkey FOREIGN KEY (order_item_id) REFERENCES commerce.order_item(id);

ALTER TABLE ONLY commerce.refund_item
    ADD CONSTRAINT refund_item_refund_id_fkey FOREIGN KEY (refund_id) REFERENCES commerce.refund(id);

ALTER TABLE ONLY commerce.refund
    ADD CONSTRAINT refund_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id);

ALTER TABLE ONLY commerce.refund
    ADD CONSTRAINT refund_payment_attempt_id_fkey FOREIGN KEY (payment_attempt_id) REFERENCES commerce.payment_attempt(id);

ALTER TABLE ONLY commerce.risk_checkout_event
    ADD CONSTRAINT risk_checkout_event_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id);

ALTER TABLE ONLY commerce.risk_flag
    ADD CONSTRAINT risk_flag_order_id_fkey FOREIGN KEY (order_id) REFERENCES commerce.orders(id);

ALTER TABLE ONLY commerce.show_seat
    ADD CONSTRAINT show_seat_hold_id_fkey FOREIGN KEY (hold_id) REFERENCES commerce.hold(id);

ALTER TABLE ONLY commerce.show_seat
    ADD CONSTRAINT show_seat_ticket_type_id_fkey FOREIGN KEY (ticket_type_id) REFERENCES commerce.ticket_type(id);

ALTER TABLE ONLY commerce.ticket_type_bucket
    ADD CONSTRAINT ticket_type_bucket_ticket_type_id_fkey FOREIGN KEY (ticket_type_id) REFERENCES commerce.ticket_type(id);

GRANT ALL ON SCHEMA commerce TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.audit_log TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.customer_proj TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.customer_show_quota TO svc_commerce;

GRANT SELECT ON TABLE commerce.goose_db_version TO svc_commerce;

GRANT ALL ON SEQUENCE commerce.goose_db_version_id_seq TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.hold TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.hold_line TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.idempotency_key TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.inbox TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.instance_heartbeat TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.job TO svc_commerce;

GRANT ALL ON SEQUENCE commerce.job_id_seq TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.order_item TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.order_status_history TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.orders TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.outbox TO svc_commerce;

GRANT ALL ON SEQUENCE commerce.outbox_seq TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.payment_attempt TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.payment_callback_log TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.payment_gateway_health TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.payment_incident TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.payment_method_config TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.periodic_lease TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.refund TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.refund_batch TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.refund_item TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.risk_checkout_event TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.risk_flag TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.sale_event TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.sale_show TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.show_seat TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.show_section TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.ticket_type TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.ticket_type_bucket TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.wr_queue TO svc_commerce;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE commerce.wr_revocation TO svc_commerce;

ALTER DEFAULT PRIVILEGES IN SCHEMA commerce GRANT ALL ON SEQUENCES TO svc_commerce;

ALTER DEFAULT PRIVILEGES IN SCHEMA commerce GRANT SELECT,INSERT,DELETE,UPDATE ON TABLES TO svc_commerce;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  RAISE EXCEPTION 'the baseline is not reversible: drop the database';
END $$;
-- +goose StatementEnd
