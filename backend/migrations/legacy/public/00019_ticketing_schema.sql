-- +goose NO TRANSACTION
-- +goose Up
-- Ticketing extraction (plan services-split Task 5): ticket moves to the ticketing schema, ticketing gets the
-- order data it issues from (order_snapshot from order.paid, order_state from the order events), and the
-- cross-schema foreign keys of ticket go (ticketing reads nothing of commerce or catalog: the ids are copied
-- from the order.paid snapshot). The pending tickets.issue jobs move in migrations/ticketing/00002 (the
-- ticketing job table comes from the ticketing chain, which runs after this one).
--
-- Lock cost. The file runs WITHOUT a transaction: each step is its own short transaction (a DO block), so no
-- lock outlives its step, and every step is idempotent (re-run the migration after a lock timeout).
--   * Dropping a foreign key removes its triggers on the referenced table too, and that takes ACCESS
--     EXCLUSIVE on the referenced table (checked on postgres 16: pg_locks shows AccessExclusiveLock on orders
--     for DROP CONSTRAINT ticket_order_id_fkey), so for that instant every read and write of orders,
--     order_item, event or show waits. Hence one FK per step, each referenced table locked explicitly
--     before ticket (the application's order: event → show → orders → … → ticket, so no deadlock with a
--     tickets.issue of an old api), under lock_timeout 2 s: behind a long transaction the step gives up
--     instead of holding the hot table's queue for long (cmd/migrate retries the run on 55P03, 5 tries with
--     jitter). No scan, no rewrite.
--   * ALTER TABLE … SET SCHEMA: a catalog update (its indexes and constraints move along), ACCESS EXCLUSIVE
--     on ticket only, for that instant; ticket is written by tickets.issue and read by the backoffice e-mail
--     list.
--   * CREATE TABLE of two new, empty tables; GRANT (catalog only).
-- An api still running the old code (rolling deploy) then fails its unqualified ticket statements; its
-- tickets.issue jobs retry in public.job until the new api hands them to ticketing
-- (payments.AdoptLegacyTicketJobs, every 30 s).
--
-- search_path: the dev owner role keeps public first (00018). The monolith reads ticket in one place only
-- (the backoffice e-mail list: the codes of each message), and that query names ticketing.ticket, so the
-- monolith needs no unqualified access and ticketing does not move in front of public. An unqualified
-- ticket in a psql session still resolves (public has none left; ticketing is on the role's path).

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  LOCK TABLE public.orders IN ACCESS EXCLUSIVE MODE;
  ALTER TABLE IF EXISTS public.ticket DROP CONSTRAINT IF EXISTS ticket_order_id_fkey;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  LOCK TABLE public.order_item IN ACCESS EXCLUSIVE MODE;
  ALTER TABLE IF EXISTS public.ticket DROP CONSTRAINT IF EXISTS ticket_order_item_id_fkey;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  LOCK TABLE public.event IN ACCESS EXCLUSIVE MODE;
  ALTER TABLE IF EXISTS public.ticket DROP CONSTRAINT IF EXISTS ticket_event_id_fkey;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
  ALTER TABLE IF EXISTS public.ticket DROP CONSTRAINT IF EXISTS ticket_show_id_fkey;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.ticket SET SCHEMA ticketing;
END $$;
-- +goose StatementEnd

-- The order.paid snapshot (dticket.events.v1.OrderSnapshot, protojson), once per order.
CREATE TABLE IF NOT EXISTS ticketing.order_snapshot (
  order_id    uuid PRIMARY KEY,
  payload     jsonb NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now()
);
-- The order's status as the order events left it; version_seq is the outbox seq (dt-seq) of the last event
-- applied: a record of a lower or equal seq never changes it.
CREATE TABLE IF NOT EXISTS ticketing.order_state (
  order_id    uuid PRIMARY KEY,
  status      text NOT NULL,
  version_seq bigint NOT NULL,
  updated_at  timestamptz NOT NULL DEFAULT now()
);

-- DML for the service role (the new tables also get it from the schema's default privileges; the moved one
-- does not). The owner (dticket) keeps everything: the monolith's TICKETING_MODE=inprocess writes these
-- tables and its backoffice reads ticket.
GRANT SELECT, INSERT, UPDATE, DELETE ON ticketing.ticket, ticketing.order_snapshot, ticketing.order_state TO svc_ticketing;

-- +goose Down
-- Never drops data: refused (nothing changes) while ticketing holds an order snapshot or state; ticket goes
-- back with its rows. The foreign keys come back NOT VALID (no scan under the lock).
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('ticketing.order_snapshot') IS NOT NULL AND (EXISTS (SELECT 1 FROM ticketing.order_snapshot)
     OR EXISTS (SELECT 1 FROM ticketing.order_state)) THEN
    RAISE EXCEPTION 'ticketing.order_snapshot / order_state hold rows: not rolled back (that would drop them)';
  END IF;
END $$;
-- +goose StatementEnd
-- Same lock discipline as Up: each step its own short transaction under lock_timeout 2 s (the FK re-adds lock
-- the referenced tables: SHARE ROW EXCLUSIVE, NOT VALID: no scan); cmd/migrate retries a step on 55P03.
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  DROP TABLE IF EXISTS ticketing.order_snapshot, ticketing.order_state;
  ALTER TABLE IF EXISTS ticketing.ticket SET SCHEMA public;
END $$;
-- +goose StatementEnd
REVOKE ALL ON public.ticket FROM svc_ticketing;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ticket_order_id_fkey') THEN
    ALTER TABLE public.ticket
      ADD CONSTRAINT ticket_order_id_fkey FOREIGN KEY (order_id) REFERENCES orders(id) ON DELETE RESTRICT NOT VALID,
      ADD CONSTRAINT ticket_order_item_id_fkey FOREIGN KEY (order_item_id) REFERENCES order_item(id) ON DELETE RESTRICT NOT VALID,
      ADD CONSTRAINT ticket_event_id_fkey FOREIGN KEY (event_id) REFERENCES event(id) NOT VALID,
      ADD CONSTRAINT ticket_show_id_fkey FOREIGN KEY (show_id) REFERENCES show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
