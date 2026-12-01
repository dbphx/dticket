-- Rollback grant for WR_ORDER_EVENTS=outbox and the queue's WR_AVAILABILITY_SOURCE=tables (plan services-split,
-- "Risks and rollback", Task 13): the waiting room reads commerce's tables again instead of its projections —
-- the order.paid poll on commerce.outbox (adapters.PgOutboxSource, #25), the carried buyers' join of
-- commerce.hold and commerce.orders (wr/pg CarriedOrders, #26) and status.events from commerce's counters
-- (commerce.ticket_type, ticket_type_bucket, show_seat; adapters.PgEventAvailability, #27). svc_waitingroom gets
-- USAGE on schema commerce and SELECT on those tables, nothing writable. Each grant only once its table exists.
-- Since Task 14 also catalog.event and catalog.show (PgEventAvailability joins them; the gate switch, which kept
-- that grant until then, reads waitingroom.event_state now): USAGE on schema catalog and SELECT, read only.
-- The outbox poll's cursor table (waitingroom.waiting_room_outbox_cursor) was dropped with the move of the waiting
-- room's tables (migration 00029: kafka mode keeps its position in the consumer group's offsets): it is recreated
-- here when absent, its row seeded 30 minutes back (WR_ORDER_EVENTS_LOOKBACK's default, above the 10 min hold
-- TTL), so the first poll does not replay the outbox's whole retention; an existing row is kept.
-- Not run by any migration; run by hand as the owner. Re-runnable. Checked by migrations
-- TestGrantCommerceOutboxToWRRollback. Revoke with
--   REVOKE SELECT ON commerce.outbox, commerce.hold, commerce.orders, commerce.ticket_type,
--     commerce.ticket_type_bucket, commerce.show_seat FROM svc_waitingroom; REVOKE USAGE ON SCHEMA commerce FROM svc_waitingroom;
--   REVOKE SELECT ON catalog.event, catalog.show FROM svc_waitingroom; REVOKE USAGE ON SCHEMA catalog FROM svc_waitingroom;
--   (and DROP TABLE waitingroom.waiting_room_outbox_cursor once back on kafka)
-- Locks: a GRANT only updates catalog rows (pg_class.relacl); no lock on the tables' readers or writers.
DO $$
DECLARE
  t text;
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA commerce TO svc_waitingroom';
  IF to_regnamespace('catalog') IS NOT NULL THEN
    EXECUTE 'GRANT USAGE ON SCHEMA catalog TO svc_waitingroom';
  END IF;
  FOREACH t IN ARRAY ARRAY['commerce.outbox', 'commerce.hold', 'commerce.orders', 'commerce.ticket_type',
                           'commerce.ticket_type_bucket', 'commerce.show_seat', 'catalog.event', 'catalog.show'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_waitingroom', t);
    ELSE
      RAISE NOTICE '% does not exist: skipped', t;
    END IF;
  END LOOP;
END $$;
DO $$
BEGIN
  IF to_regnamespace('waitingroom') IS NOT NULL AND to_regclass('public.waiting_room_outbox_cursor') IS NULL THEN
    CREATE TABLE IF NOT EXISTS waitingroom.waiting_room_outbox_cursor (
      consumer text PRIMARY KEY,
      last_id uuid,
      last_created_at timestamptz
    );
    GRANT SELECT, INSERT, UPDATE, DELETE ON waitingroom.waiting_room_outbox_cursor TO svc_waitingroom;
    INSERT INTO waitingroom.waiting_room_outbox_cursor (consumer, last_id, last_created_at)
    VALUES ('waiting-room', '00000000-0000-0000-0000-000000000000', now() - interval '30 minutes')
    ON CONFLICT (consumer) DO NOTHING;
  END IF;
END $$;
