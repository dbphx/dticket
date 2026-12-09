-- +goose Up
-- Schema-local infrastructure tables of commerce (same columns as the legacy public ones, explicit DDL so that
-- the schema owns its outbox_seq sequence). Empty until the extraction of the service moves its rows here.
-- New, empty tables: no lock on any existing table.
CREATE SEQUENCE commerce.outbox_seq;
CREATE TABLE commerce.outbox (
  id            uuid PRIMARY KEY,
  aggregate     text NOT NULL,
  type          text NOT NULL,
  payload       jsonb NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  seq           bigint NOT NULL DEFAULT nextval('commerce.outbox_seq'),
  key           text NOT NULL,
  traceparent   text,
  published_at  timestamptz,
  topic         text,
  parked_at     timestamptz,
  parked_reason text
);
ALTER SEQUENCE commerce.outbox_seq OWNED BY commerce.outbox.seq;
CREATE INDEX outbox_type_created ON commerce.outbox (type, created_at, id);
CREATE INDEX outbox_unpublished ON commerce.outbox (seq) WHERE published_at IS NULL;
CREATE INDEX outbox_published ON commerce.outbox (published_at) WHERE published_at IS NOT NULL;
CREATE INDEX outbox_parked ON commerce.outbox (key, seq) WHERE parked_at IS NOT NULL AND published_at IS NULL;

CREATE TABLE commerce.inbox (
  consumer    text NOT NULL,
  event_id    uuid NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer, event_id)
);
CREATE INDEX inbox_received ON commerce.inbox (received_at);

CREATE TABLE commerce.job (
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
CREATE INDEX job_due ON commerce.job (queue, run_at) WHERE done_at IS NULL;

CREATE TABLE commerce.periodic_lease (
  name   text PRIMARY KEY,
  holder text,
  until  timestamptz NOT NULL
);

CREATE TABLE commerce.audit_log (
  id         uuid PRIMARY KEY,
  actor      uuid NOT NULL,
  action     text NOT NULL,
  target     text NOT NULL,
  details    jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_target ON commerce.audit_log (target, created_at);

-- DML for the service role (re-runnable; also covered by the schema's default privileges), never on the
-- migration bookkeeping.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA commerce TO svc_commerce;
GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA commerce TO svc_commerce;
REVOKE INSERT, UPDATE, DELETE ON commerce.goose_db_version FROM svc_commerce;

-- +goose Down
DROP TABLE IF EXISTS commerce.audit_log, commerce.periodic_lease, commerce.job, commerce.inbox, commerce.outbox;
DROP SEQUENCE IF EXISTS commerce.outbox_seq;
