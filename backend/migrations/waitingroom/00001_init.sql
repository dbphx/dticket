-- +goose Up
-- Schema-local infrastructure tables of waitingroom (same columns as the legacy public ones, explicit DDL so that
-- the schema owns its outbox_seq sequence). Empty until the extraction of the service moves its rows here.
-- New, empty tables: no lock on any existing table.
CREATE SEQUENCE waitingroom.outbox_seq;
CREATE TABLE waitingroom.outbox (
  id            uuid PRIMARY KEY,
  aggregate     text NOT NULL,
  type          text NOT NULL,
  payload       jsonb NOT NULL,
  created_at    timestamptz NOT NULL DEFAULT now(),
  seq           bigint NOT NULL DEFAULT nextval('waitingroom.outbox_seq'),
  key           text NOT NULL,
  traceparent   text,
  published_at  timestamptz,
  topic         text,
  parked_at     timestamptz,
  parked_reason text
);
ALTER SEQUENCE waitingroom.outbox_seq OWNED BY waitingroom.outbox.seq;
CREATE INDEX outbox_type_created ON waitingroom.outbox (type, created_at, id);
CREATE INDEX outbox_unpublished ON waitingroom.outbox (seq) WHERE published_at IS NULL;
CREATE INDEX outbox_published ON waitingroom.outbox (published_at) WHERE published_at IS NOT NULL;
CREATE INDEX outbox_parked ON waitingroom.outbox (key, seq) WHERE parked_at IS NOT NULL AND published_at IS NULL;

CREATE TABLE waitingroom.inbox (
  consumer    text NOT NULL,
  event_id    uuid NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer, event_id)
);
CREATE INDEX inbox_received ON waitingroom.inbox (received_at);

CREATE TABLE waitingroom.job (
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
CREATE INDEX job_due ON waitingroom.job (queue, run_at) WHERE done_at IS NULL;

CREATE TABLE waitingroom.periodic_lease (
  name   text PRIMARY KEY,
  holder text,
  until  timestamptz NOT NULL
);

CREATE TABLE waitingroom.audit_log (
  id         uuid PRIMARY KEY,
  actor      uuid NOT NULL,
  action     text NOT NULL,
  target     text NOT NULL,
  details    jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_target ON waitingroom.audit_log (target, created_at);

-- DML for the service role (re-runnable; also covered by the schema's default privileges), never on the
-- migration bookkeeping.
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA waitingroom TO svc_waitingroom;
GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA waitingroom TO svc_waitingroom;
REVOKE INSERT, UPDATE, DELETE ON waitingroom.goose_db_version FROM svc_waitingroom;

-- +goose Down
DROP TABLE IF EXISTS waitingroom.audit_log, waitingroom.periodic_lease, waitingroom.job, waitingroom.inbox, waitingroom.outbox;
DROP SEQUENCE IF EXISTS waitingroom.outbox_seq;
