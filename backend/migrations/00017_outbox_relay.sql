-- +goose NO TRANSACTION
-- +goose Up
-- Outbox v2 (plan services-split, "Outbox and relay"): the relay (internal/platform/outboxrelay) publishes
-- unpublished rows to Kafka in seq order and marks them published_at; topic is the topic it went to (NULL for
-- an unrouted type, dropped). key is the Kafka record key (the aggregate id of the topic table).
--
-- Lock cost, on a large outbox with the api running: the file runs WITHOUT a transaction, one statement at
-- a time, so no lock outlives its statement.
--   * ADD COLUMN (no default) + SET DEFAULT nextval: ACCESS EXCLUSIVE for a catalog change only (no table
--     rewrite: a column default applies to future inserts), under lock_timeout 5s: it fails instead of
--     queueing writers behind a long reader; re-run the migration (every step is idempotent).
--   * Backfill: batches of 10 000 rows by primary key, one COMMIT per batch: row locks only (inserts go on),
--     no long transaction holding back vacuum.
--   * NOT NULL: CHECK … NOT VALID (instant), VALIDATE (SHARE UPDATE EXCLUSIVE: reads and writes go on during
--     the scan), then SET NOT NULL, which uses the validated CHECK instead of scanning (PG ≥ 12).
--   * The partial index is built CONCURRENTLY.
-- Rows written before the migration are history: they get published_at = now() and are never replayed.
-- Rows an old api writes while this runs (rolling deploy) get seq from the default and key from the
-- outbox_fill_key trigger, and are published.

CREATE SEQUENCE IF NOT EXISTS outbox_seq;

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '5s';
  ALTER TABLE outbox
    ADD COLUMN IF NOT EXISTS seq bigint,
    ALTER COLUMN seq SET DEFAULT nextval('outbox_seq'),
    ADD COLUMN IF NOT EXISTS key text,
    ADD COLUMN IF NOT EXISTS traceparent text,
    ADD COLUMN IF NOT EXISTS published_at timestamptz,
    ADD COLUMN IF NOT EXISTS topic text;
  ALTER SEQUENCE outbox_seq OWNED BY outbox.seq;
END $$;
-- +goose StatementEnd

-- A writer that does not set key (an old api during the deploy, tools/dev scripts) gets the backfill rule.
-- outbox.Add always sets it, so the trigger body never runs on the hot path (WHEN NEW.key IS NULL).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION outbox_fill_key() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.key := coalesce(NEW.payload->>'orderId', NEW.payload->>'eventId', NEW.aggregate);
  RETURN NEW;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '5s';
  DROP TRIGGER IF EXISTS outbox_fill_key ON outbox;
  CREATE TRIGGER outbox_fill_key BEFORE INSERT ON outbox FOR EACH ROW WHEN (NEW.key IS NULL)
    EXECUTE FUNCTION outbox_fill_key();
END $$;
-- +goose StatementEnd

-- Backfill in primary-key batches (index range scans, never a full scan per batch).
-- +goose StatementBegin
DO $$
DECLARE
  last uuid := '00000000-0000-0000-0000-000000000000';
  nxt uuid;
BEGIN
  LOOP
    SELECT id INTO nxt FROM outbox WHERE id > last ORDER BY id OFFSET 9999 LIMIT 1;
    UPDATE outbox SET
        published_at = CASE WHEN seq IS NULL THEN coalesce(published_at, now()) ELSE published_at END,
        seq = coalesce(seq, nextval('outbox_seq')),
        key = coalesce(key, payload->>'orderId', payload->>'eventId', aggregate)
      WHERE id > last AND (nxt IS NULL OR id <= nxt) AND (seq IS NULL OR key IS NULL);
    COMMIT;
    EXIT WHEN nxt IS NULL;
    last := nxt;
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'outbox_seq_nn') THEN
    SET LOCAL lock_timeout = '5s';
    ALTER TABLE outbox ADD CONSTRAINT outbox_seq_nn CHECK (seq IS NOT NULL) NOT VALID,
                       ADD CONSTRAINT outbox_key_nn CHECK (key IS NOT NULL) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE outbox VALIDATE CONSTRAINT outbox_seq_nn;

ALTER TABLE outbox VALIDATE CONSTRAINT outbox_key_nn;

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '5s';
  ALTER TABLE outbox ALTER COLUMN seq SET NOT NULL, ALTER COLUMN key SET NOT NULL;
  ALTER TABLE outbox DROP CONSTRAINT outbox_seq_nn, DROP CONSTRAINT outbox_key_nn;
END $$;
-- +goose StatementEnd

-- The relay's read: SELECT … WHERE published_at IS NULL ORDER BY seq LIMIT 500.
CREATE INDEX CONCURRENTLY IF NOT EXISTS outbox_unpublished ON outbox (seq) WHERE published_at IS NULL;

-- Wakes the relay (LISTEN <schema>_outbox) at commit; one notification per statement, merged per transaction.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION outbox_notify() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify(TG_TABLE_SCHEMA || '_outbox', '');
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '5s';
  DROP TRIGGER IF EXISTS outbox_notify ON outbox;
  CREATE TRIGGER outbox_notify AFTER INSERT ON outbox FOR EACH STATEMENT EXECUTE FUNCTION outbox_notify();
END $$;
-- +goose StatementEnd

-- Consumer dedupe (kafkax.Inbox): one row per (consumer, dt-event-id), written in the effect's transaction.
-- Deleted after 14 days (inbox.cleanup), longer than any topic's retention (7 d).
CREATE TABLE IF NOT EXISTS inbox (
  consumer    text NOT NULL,
  event_id    uuid NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer, event_id)
);

CREATE INDEX IF NOT EXISTS inbox_received ON inbox (received_at);

-- +goose Down
DROP TABLE IF EXISTS inbox;

DROP TRIGGER IF EXISTS outbox_notify ON outbox;

DROP FUNCTION IF EXISTS outbox_notify();

DROP TRIGGER IF EXISTS outbox_fill_key ON outbox;

DROP FUNCTION IF EXISTS outbox_fill_key();

DROP INDEX IF EXISTS outbox_unpublished;

ALTER TABLE outbox DROP COLUMN IF EXISTS seq, DROP COLUMN IF EXISTS key, DROP COLUMN IF EXISTS traceparent,
  DROP COLUMN IF EXISTS published_at, DROP COLUMN IF EXISTS topic;

DROP SEQUENCE IF EXISTS outbox_seq;
