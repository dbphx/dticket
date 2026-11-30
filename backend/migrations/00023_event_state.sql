-- +goose NO TRANSACTION
-- +goose Up
-- Catalog event-state snapshots and commerce's sale projection (plan services-split Task 9, shadow mode).
--
-- event.state_version grows by one with every catalog admin write of the event, its shows or its ticket types
-- (catalog.EmitEventState, in the write's transaction, after lockEvent): the version of the
-- catalog.event.state snapshot written to the outbox in that transaction. Existing rows start at 1, the
-- version that cmd/migrate -backfill-event-state publishes for them; a new event is inserted at 0 and its
-- first snapshot is 1.
--
-- commerce.sale_event / commerce.sale_show are commerce's rows of an event and its shows. Two kinds of
-- columns:
--   * sale state, owned by commerce (SaleStateService: stop, resume, cancel): sale_event.sale_stopped,
--     sale_event.cancelled (with status CANCELLED) and sale_show.status CANCELLED. A snapshot never writes
--     them once the row exists.
--   * descriptive, projected from catalog.event.state (ApplyEventState, version guard): the rest.
-- A command for an event or show commerce has not seen yet inserts its row with the sale state and version 0
-- (descriptive columns NULL until the next snapshot). Until SALE_STATE_SOURCE=projection (Task 10) nothing
-- on the buy path reads them; the drift job (catalog.projection.drift) compares them with the catalog tables.
-- Until commerce has its own role in use (Task 12) the monolith's owner role writes them.
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short transaction under
-- lock_timeout 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * ADD COLUMN ... NOT NULL DEFAULT 1: a constant default is catalog only (no rewrite), ACCESS EXCLUSIVE on
--     event for an instant.
--   * CREATE TABLE in commerce: new, empty tables, no lock on an existing one.

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE public.event ADD COLUMN IF NOT EXISTS state_version bigint NOT NULL DEFAULT 1;
END $$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS commerce.sale_event (
  id                        uuid PRIMARY KEY,
  status                    text,
  sale_stopped              boolean NOT NULL DEFAULT false,
  cancelled                 boolean NOT NULL DEFAULT false,
  title                     text,
  slug                      text,
  hold_ttl_seconds          int,
  max_per_customer_per_show int,
  version                   bigint NOT NULL
);

CREATE TABLE IF NOT EXISTS commerce.sale_show (
  id               uuid PRIMARY KEY,
  event_id         uuid NOT NULL,
  status           text,
  starts_at        timestamptz,
  venue_name       text,
  venue_address    text,
  max_per_customer int,
  seatmap_view_box jsonb
);
CREATE INDEX IF NOT EXISTS sale_show_event ON commerce.sale_show (event_id, id);

-- DML for the service role (also covered by the schema's default privileges; explicit, re-runnable).
GRANT SELECT, INSERT, UPDATE, DELETE ON commerce.sale_event, commerce.sale_show TO svc_commerce;

-- +goose Down
-- The projection is rebuilt from the compacted topic (or the backfill), but the sale state columns are
-- commerce's own: run Down only while SALE_STATE_SOURCE=catalog (the catalog tables still carry the same state,
-- recorded after each command). Re-applying Up restarts every event at version 1 while the compacted topic
-- still holds the higher versions: delete dticket.catalog.event-state.v1 and recreate it (cmd/kafkatopics),
-- then run cmd/migrate -backfill-event-state.
DROP TABLE IF EXISTS commerce.sale_show;
DROP TABLE IF EXISTS commerce.sale_event;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE public.event DROP COLUMN IF EXISTS state_version;
END $$;
-- +goose StatementEnd
