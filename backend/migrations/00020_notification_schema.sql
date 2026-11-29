-- +goose NO TRANSACTION
-- +goose Up
-- Notification extraction (plan services-split Task 6): email_message moves to the notification schema, its
-- foreign key to orders goes (notification reads nothing of commerce: the order's status comes from
-- commerce.v1.OrderQueryService/GetOrderStatus), and it gains the two columns the backoffice list read through
-- joins until now: event_id (was orders.event_id) and ticket_codes (was the codes of ticketing.ticket). New
-- rows take both from tickets.issued; the existing rows are backfilled here, as the owner, which still reads
-- public.orders and ticketing.ticket. The pending email.send jobs move in migrations/notification/00002 (the
-- notification job table comes from the notification chain, which runs after this one).
--
-- Lock cost (same discipline as 00019). The file runs WITHOUT a transaction; each step is its own short
-- transaction under lock_timeout 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * DROP CONSTRAINT email_message_order_id_fkey removes its triggers on orders too: ACCESS EXCLUSIVE on
--     orders for an instant, so orders is locked explicitly first (the application's order: orders before the
--     e-mail row). One FK, one step.
--   * SET SCHEMA: a catalog update, ACCESS EXCLUSIVE on email_message only, for an instant.
--   * ADD COLUMN without a default / with a constant default: catalog only, no rewrite.
--   * The backfill UPDATE takes row locks on email_message only, in batches of 1000 by id, one transaction
--     each (one row version per message, the TOASTed html and text are not copied). A message written meanwhile by the new code already has both
--     columns (event_id IS NOT NULL) and is skipped.
--   * The event index is built CONCURRENTLY (an INVALID one left by a failed run is dropped first).
-- An api still running the old code (rolling deploy) then fails its writes to public.email_message: its
-- tickets.issued records retry and may end in the DLQ dticket.dlq.notification.v1; replay it after the
-- deploy (cmd/kafkatopics dlq-replay -group notification; the consumer dedupes on the order).
--
-- search_path: the dev owner role keeps public first (00018). Nothing of the monolith reads email_message
-- unqualified any more: the notification service has its own role and schema, and the api's
-- NOTIFICATION_MODE=inprocess rollback uses a pool with search_path=notification.

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  -- a re-run (the FK is gone) takes no lock on orders
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'email_message_order_id_fkey' AND conrelid = to_regclass('public.email_message')) THEN
    LOCK TABLE public.orders IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.email_message DROP CONSTRAINT email_message_order_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.email_message SET SCHEMA notification;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE notification.email_message
    ADD COLUMN IF NOT EXISTS event_id uuid,
    ADD COLUMN IF NOT EXISTS ticket_codes text[] NOT NULL DEFAULT '{}';
END $$;
-- +goose StatementEnd

-- In batches of 1000 by id, each its own transaction (COMMIT inside the DO: no transaction lasts longer than
-- one batch) under lock_timeout 2 s. A message whose order is gone keeps event_id NULL and is passed over.
-- +goose StatementBegin
DO $$
DECLARE
  lo uuid := '00000000-0000-0000-0000-000000000000';
  hi uuid;
BEGIN
  LOOP
    SET LOCAL lock_timeout = '2s';
    SELECT b.id INTO hi FROM (SELECT id FROM notification.email_message WHERE id > lo AND event_id IS NULL ORDER BY id LIMIT 1000) b
      ORDER BY b.id DESC LIMIT 1;
    EXIT WHEN hi IS NULL;
    UPDATE notification.email_message m
    SET event_id = o.event_id,
        ticket_codes = COALESCE((SELECT array_agg(t.code ORDER BY t.code) FROM ticketing.ticket t WHERE t.order_id = m.order_id), '{}')
    FROM public.orders o
    WHERE o.id = m.order_id AND m.event_id IS NULL AND m.id > lo AND m.id <= hi;
    lo := hi;
    COMMIT;
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'notification' AND c.relname = 'email_message_event_idx' AND NOT i.indisvalid) THEN
    DROP INDEX notification.email_message_event_idx;
  END IF;
END $$;
-- +goose StatementEnd
-- The backoffice filter ?eventId= (newest first).
CREATE INDEX CONCURRENTLY IF NOT EXISTS email_message_event_idx ON notification.email_message (event_id, created_at DESC, id);

-- DML for the service role (the moved table does not get the schema's default privileges).
GRANT SELECT, INSERT, UPDATE, DELETE ON notification.email_message TO svc_notification;

-- +goose Down
-- Never drops data the legacy code cannot rebuild: refused while the notification chain is past 00001_init
-- (its 00002 holds the moved email.send jobs: cmd/migrate -down-service=notification first). event_id and
-- ticket_codes are copies (orders.event_id, the codes of ticketing.ticket) and go; email_message goes back to
-- public with its rows; the foreign key comes back NOT VALID (no scan under the lock).
-- +goose StatementBegin
DO $$
DECLARE v bigint;
BEGIN
  IF to_regclass('notification.goose_db_version') IS NOT NULL THEN
    SELECT coalesce(max(version_id), 0) INTO v FROM notification.goose_db_version WHERE is_applied;
    IF v > 1 THEN
      RAISE EXCEPTION 'schema notification has migration % applied: roll it back first (cmd/migrate -down-service=notification)', v;
    END IF;
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX IF EXISTS notification.email_message_event_idx;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS notification.email_message DROP COLUMN IF EXISTS event_id, DROP COLUMN IF EXISTS ticket_codes;
  ALTER TABLE IF EXISTS notification.email_message SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.email_message') IS NOT NULL THEN
    REVOKE ALL ON public.email_message FROM svc_notification;
  END IF;
  IF to_regclass('public.email_message') IS NOT NULL AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'email_message_order_id_fkey') THEN
    ALTER TABLE public.email_message
      ADD CONSTRAINT email_message_order_id_fkey FOREIGN KEY (order_id) REFERENCES orders(id) ON DELETE RESTRICT NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
