-- +goose Up
-- Schema-local infrastructure tables of catalog (same columns as the legacy public ones, explicit DDL so that
-- the schema owns its outbox_seq sequence). Empty until the extraction of the service moves its rows here.
-- New, empty tables: no lock on any existing table.
CREATE SEQUENCE catalog.outbox_seq;
CREATE TABLE catalog.outbox (
  id            uuid PRIMARY KEY,
  aggregate     text NOT NULL,
  type          text NOT NULL,
  payload       jsonb NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  seq           bigint NOT NULL DEFAULT nextval('catalog.outbox_seq'),
  key           text NOT NULL,
  traceparent   text,
  published_at  timestamptz,
  topic         text,
  parked_at     timestamptz,
  parked_reason text
);
ALTER SEQUENCE catalog.outbox_seq OWNED BY catalog.outbox.seq;
CREATE INDEX outbox_type_created ON catalog.outbox (type, created_at, id);
CREATE INDEX outbox_unpublished ON catalog.outbox (seq) WHERE published_at IS NULL;
CREATE INDEX outbox_published ON catalog.outbox (published_at) WHERE published_at IS NOT NULL;
CREATE INDEX outbox_parked ON catalog.outbox (key, seq) WHERE parked_at IS NOT NULL AND published_at IS NULL;

CREATE TABLE catalog.inbox (
  consumer    text NOT NULL,
  event_id    uuid NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer, event_id)
);
CREATE INDEX inbox_received ON catalog.inbox (received_at);

CREATE TABLE catalog.job (
  id           bigserial PRIMARY KEY,
  queue        text NOT NULL,
  dedupe_key   text UNIQUE,
  payload      jsonb NOT NULL,
  run_at       timestamptz NOT NULL,
  attempts     int NOT NULL DEFAULT 0,
  max_attempts int NOT NULL DEFAULT 10,
  locked_until timestamptz,
  last_error   text,
  done_at      timestamptz
);
CREATE INDEX job_due ON catalog.job (queue, run_at) WHERE done_at IS NULL;

CREATE TABLE catalog.periodic_lease (
  name   text PRIMARY KEY,
  holder text,
  until  timestamptz NOT NULL
);

CREATE TABLE catalog.audit_log (
  id         uuid PRIMARY KEY,
  actor      uuid NOT NULL,
  action     text NOT NULL,
  target     text NOT NULL,
  details    jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_target ON catalog.audit_log (target, created_at);

-- DML for the service role (re-runnable; also covered by the schema's default privileges), never on the
-- migration bookkeeping.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA catalog TO svc_catalog;
GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA catalog TO svc_catalog;
REVOKE INSERT, UPDATE, DELETE ON catalog.goose_db_version FROM svc_catalog;

-- +goose Down
DROP TABLE IF EXISTS catalog.audit_log, catalog.periodic_lease, catalog.job, catalog.inbox, catalog.outbox;
DROP SEQUENCE IF EXISTS catalog.outbox_seq;
