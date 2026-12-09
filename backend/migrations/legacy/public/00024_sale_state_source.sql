-- +goose NO TRANSACTION
-- +goose Up
-- The sale paths read commerce's sale projection (plan services-split Task 10, SALE_STATE_SOURCE=projection by
-- default): holds, orders, payments and the guard lock / read commerce.sale_event and sale_show, and the
-- orders.cancel_show job (queued by commerce's cancel commands) closes the orders of a cancelled show or event.
-- The orders.cancel consumer of catalog's cancel facts is gone:
--   * its cursor row (waiting_room_outbox_cursor, consumer 'orders.cancel') is deleted: nothing reads it any
--     more (the waiting room reads only its own row, 'waiting-room');
--   * the orders.cancel_show jobs that Task 9's shadow handler finished as no-ops are queued again, so a cancel
--     whose catalog fact the old consumer had not reached when it stopped is still closed. The job is
--     idempotent: for a cancel the consumer did handle, the re-run finds no live order and changes nothing.
--   * the job closes every order of a cancelled event by orders.event_id: an index for it.
--
-- Deploy: stop the old api (it runs the consumer) before this migration, as compose does (one-shot migrate,
-- then the api). An old api still running would find no cursor and re-read the whole outbox: harmless (the
-- consumer was idempotent too), only work.
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short statement and is idempotent
-- (cmd/migrate re-runs the migration on 55P03).
--   * The index is built CONCURRENTLY (an INVALID one left by a failed run is dropped first).
--   * DELETE of one cursor row and UPDATE of the done cancel_show jobs: row locks only, under lock_timeout 2 s.

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'public' AND c.relname = 'orders_event_status' AND NOT i.indisvalid) THEN
    DROP INDEX public.orders_event_status;
  END IF;
END $$;
-- +goose StatementEnd
-- orders.cancel_show for a cancelled event (every order of the event still live)
CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_event_status ON public.orders (event_id, status);

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  DELETE FROM public.waiting_room_outbox_cursor WHERE consumer = 'orders.cancel';
  UPDATE public.job SET done_at = NULL, attempts = 0, locked_until = NULL, run_at = now(), last_error = NULL
   WHERE queue = 'orders.cancel_show' AND done_at IS NOT NULL;
END $$;
-- +goose StatementEnd

-- +goose Down
-- The cursor row is not restored: an older api's consumer starts from the beginning of the outbox (7 days),
-- which is idempotent. Run Down only with SALE_STATE_SOURCE=catalog.
DROP INDEX IF EXISTS public.orders_event_status;
