-- +goose Up
-- The waiting room's projections (plan services-split Task 13): it stops reading commerce's and catalog's tables.
--
-- carried_order: the buyers already in the checkout (spec 06 §6, carried), from dticket.commerce.order.v1
-- (consumer group waitingroom.orders): order.created inserts PENDING_PAYMENT with the hold's expiry, its event and
-- its admission jti (NULL without one); order.paid / order.cancelled / order.expired set the final status (a
-- tombstone even when the order.created was never seen, so a replayed order.created cannot bring it back).
-- wr/pg CarriedOrders reads the PENDING_PAYMENT rows of an event whose expires_at is in the future, by the partial
-- index below. Rows are deleted 8 days after their last change (longer than the topic's 7-day retention).
CREATE TABLE waitingroom.carried_order (
  order_id      uuid PRIMARY KEY,
  event_id      uuid,
  admission_jti uuid,
  expires_at    timestamptz NOT NULL,
  status        text NOT NULL,
  updated_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX carried_order_live ON waitingroom.carried_order (event_id, expires_at) WHERE status = 'PENDING_PAYMENT';
CREATE INDEX carried_order_updated ON waitingroom.carried_order (updated_at);

-- event_availability: status.events (spec 06 §7.1), from dticket.catalog.event-state.v1 (payload.event: slug,
-- title, status, listed, first show, the ACTIVE GA and SEATED ticket types of each SCHEDULED show; version = the
-- state's version) and dticket.commerce.availability.v1 (payload.shows.<showId>: what is left, with its own asOf;
-- as_of = the newest), consumer group waitingroom.availability.
CREATE TABLE waitingroom.event_availability (
  event_id   uuid PRIMARY KEY,
  payload    jsonb NOT NULL DEFAULT '{}',
  version    bigint NOT NULL DEFAULT 0,
  as_of      bigint NOT NULL DEFAULT 0,
  updated_at timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT, UPDATE, DELETE ON waitingroom.carried_order, waitingroom.event_availability TO svc_waitingroom;

-- The buyers in the checkout right now: their order.created was written before it carried eventId / holdExpiresAt,
-- so the consumer cannot project them; copied here from commerce (runs as the owner). Their order.paid / expired /
-- cancelled still arrive through Kafka and end them. Reads the in-flight rows only (partial indexes).
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('commerce.hold') IS NOT NULL AND to_regclass('commerce.orders') IS NOT NULL THEN
    INSERT INTO waitingroom.carried_order (order_id, event_id, admission_jti, expires_at, status)
    SELECT o.id, o.event_id,
           CASE WHEN o.admission_jti ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN o.admission_jti::uuid END,
           h.expires_at, 'PENDING_PAYMENT'
      FROM commerce.hold h JOIN commerce.orders o ON o.id = h.order_id
     WHERE h.status = 'ACTIVE' AND h.expires_at > now() AND o.status = 'PENDING_PAYMENT'
    ON CONFLICT (order_id) DO NOTHING;
  END IF;
END $$;
-- +goose StatementEnd

-- Transitional grants revoked (plan "Transitional grants"): the order.paid poll (#25), the carried join (#26)
-- and the availability counters (#27) read commerce no more. Kept until Task 14: SELECT on catalog.event / show /
-- ticket_type (wr/pg GateEventRow, the gate switch); its FOR SHARE OF e needs UPDATE on a column, so UPDATE (id)
-- on catalog.event (no other column writable). Rollback (WR_ORDER_EVENTS=outbox, AVAILABILITY_SOURCE=tables):
-- ops/grant-commerce-outbox-to-wr.sql. Locks: catalog updates only (relacl / attacl).
-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['commerce.outbox', 'commerce.hold', 'commerce.orders', 'commerce.ticket_type',
                           'commerce.ticket_type_bucket', 'commerce.show_seat'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('REVOKE ALL ON %s FROM svc_waitingroom', t);
    END IF;
  END LOOP;
  IF to_regnamespace('commerce') IS NOT NULL THEN
    REVOKE USAGE ON SCHEMA commerce FROM svc_waitingroom;
  END IF;
  IF to_regclass('catalog.event') IS NOT NULL THEN
    GRANT UPDATE (id) ON catalog.event TO svc_waitingroom;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  IF to_regnamespace('commerce') IS NOT NULL THEN
    GRANT USAGE ON SCHEMA commerce TO svc_waitingroom;
  END IF;
  FOREACH t IN ARRAY ARRAY['commerce.outbox', 'commerce.hold', 'commerce.orders', 'commerce.ticket_type',
                           'commerce.ticket_type_bucket', 'commerce.show_seat'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_waitingroom', t);
    END IF;
  END LOOP;
  IF to_regclass('catalog.event') IS NOT NULL THEN
    REVOKE UPDATE (id) ON catalog.event FROM svc_waitingroom;
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE IF EXISTS waitingroom.event_availability, waitingroom.carried_order;
