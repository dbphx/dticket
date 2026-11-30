-- Rollback grant for WR_ORDER_EVENTS=outbox and the queue's AVAILABILITY_SOURCE=tables (plan services-split,
-- "Risks and rollback", Task 13): the waiting room reads commerce's tables again instead of its projections —
-- the order.paid poll on commerce.outbox (adapters.PgOutboxSource, #25), the carried buyers' join of
-- commerce.hold and commerce.orders (wr/pg CarriedOrders, #26) and status.events from commerce's counters
-- (commerce.ticket_type, ticket_type_bucket, show_seat; adapters.PgEventAvailability, #27). svc_waitingroom gets
-- USAGE on schema commerce and SELECT on those tables, nothing writable. Each grant only once its table exists.
-- Not run by any migration; run by hand as the owner. Re-runnable. Checked by migrations
-- TestGrantCommerceOutboxToWRRollback. Revoke with
--   REVOKE SELECT ON commerce.outbox, commerce.hold, commerce.orders, commerce.ticket_type,
--     commerce.ticket_type_bucket, commerce.show_seat FROM svc_waitingroom; REVOKE USAGE ON SCHEMA commerce FROM svc_waitingroom;
-- Locks: a GRANT only updates catalog rows (pg_class.relacl); no lock on the tables' readers or writers.
DO $$
DECLARE
  t text;
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA commerce TO svc_waitingroom';
  FOREACH t IN ARRAY ARRAY['commerce.outbox', 'commerce.hold', 'commerce.orders', 'commerce.ticket_type',
                           'commerce.ticket_type_bucket', 'commerce.show_seat'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_waitingroom', t);
    ELSE
      RAISE NOTICE '% does not exist: skipped', t;
    END IF;
  END LOOP;
END $$;
