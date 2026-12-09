-- +goose Up
-- The waiting room's own state leaves by events, and catalog's arrives by events (plan services-split Task 14).
-- Runs after the legacy 00029, which moved the waiting_room_* tables into this schema.
--
-- 1. waitingroom.session.state (dticket.waitingroom.session-state.v1, key queue id, compacted) on every write of
--    a session that changes what commerce's guard reads of it (state, prequeue_at, opens_at, closes_at, epoch,
--    hold budget / rate, phone / turnstile settings, event, queue), and waitingroom.customer.revoked /
--    waitingroom.admission.revoked (dticket.waitingroom.revocation.v1, key queue id) on every revocation row and
--    every admission whose revoked_at is set. Written by row triggers into waitingroom.outbox, so that every
--    write (the admin API, the controller, a dev / e2e psql statement alike) emits, in the writing transaction:
--    an AFTER trigger of an UPDATE runs while that statement holds the session's row lock, so a queue's snapshots
--    are serialized like outbox.Add after the aggregate lock (TestOutboxAddAfterLock's rule) and its seq order
--    is its commit order. version comes from waitingroom.session_state_version (nextval under the same lock: per
--    session it grows in commit order; the queue's sessions are ordered by epoch first). commerce.wr_queue
--    applies a snapshot only when (epoch, version) is above the row's. cmd/queue's controller relays the outbox.
--    Payloads are the protojson of dticket.events.v1.SessionState / Revocation (camelCase, int64 as strings,
--    RFC 3339 UTC timestamps), ids UUIDv7 (waitingroom.uuid_v7, the dt-event-id dedupe key).
-- 2. waitingroom.event_state: the gate's view of catalog's event (status, earliest ticket-type sale start of its
--    non-cancelled shows, version) from catalog.event.state (consumer group waitingroom.event-state, blocking,
--    adapters.EventStateProjection). The gate switch reads it (wr/pg GateEventRow, FOR SHARE) instead of
--    catalog.event, and the consumer ends the event's live session when the event becomes CANCELLED or ENDED
--    (audited WR_GATE_OFF), instead of catalog writing the waiting room's table. Backfilled here from catalog's
--    rows (runs as the owner) so the switch works before the consumer's first record.
-- 3. The waiting room's audit rows: every row left in public.audit_log (catalog's, commerce's and identity's
--    moved or were copied in Tasks 8–12; what remains the waiting room wrote: WR_*, and its CUSTOMER_BLOCK /
--    UNBLOCK rows from before Task 8, of which identity keeps copies) moves to waitingroom.audit_log, ids kept.
-- 4. One session.state per live session now, so the compacted topic holds every live queue (commerce/00003
--    backfilled the projection already; these apply as newer versions of the same data).
-- Locks: new objects; CREATE TRIGGER takes SHARE ROW EXCLUSIVE on waiting_room_session / _revocation /
-- _admission for an instant (writers wait, readers do not); row moves of audit_log; reads of catalog.
CREATE SEQUENCE waitingroom.session_state_version;

-- UUIDv7 (RFC 9562): 48-bit unix ms, version 7, variant 10, random rest (PG 16 has no built-in).
-- +goose StatementBegin
CREATE FUNCTION waitingroom.uuid_v7() RETURNS uuid LANGUAGE sql VOLATILE SET search_path = pg_catalog AS $$
  SELECT encode(set_bit(set_bit(overlay(uuid_send(gen_random_uuid())
    PLACING substring(int8send(floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint) FROM 3) FROM 1 FOR 6),
    52, 1), 53, 1), 'hex')::uuid
$$;
-- +goose StatementEnd

-- protojson's google.protobuf.Timestamp: RFC 3339 in UTC, NULL stays NULL (stripped from the payload).
-- +goose StatementBegin
CREATE FUNCTION waitingroom.json_ts(t timestamptz) RETURNS text LANGUAGE sql STABLE SET search_path = pg_catalog AS $$
  SELECT to_char(t AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.add_session_state(s waitingroom.waiting_room_session) RETURNS void LANGUAGE sql
  SET search_path = pg_catalog AS $$
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', s.queue_id, 'waitingroom.session.state', jsonb_strip_nulls(jsonb_build_object(
    'queueId', s.queue_id, 'epoch', s.epoch::text, 'version', nextval('waitingroom.session_state_version')::text,
    'sessionId', s.id::text, 'eventId', s.event_id::text, 'state', s.state,
    'requirePhoneVerified', s.require_phone_verified, 'turnstileMode', s.turnstile_mode,
    'opensAt', waitingroom.json_ts(s.opens_at), 'closesAt', waitingroom.json_ts(s.closes_at),
    'prequeueAt', waitingroom.json_ts(s.prequeue_at), 'holdBudget', s.hold_budget, 'holdRate', s.hold_rate)))
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION waitingroom.emit_session_state() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
  PERFORM waitingroom.add_session_state(NEW);
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER session_state_insert AFTER INSERT ON waitingroom.waiting_room_session
  FOR EACH ROW EXECUTE FUNCTION waitingroom.emit_session_state();
CREATE TRIGGER session_state_update AFTER UPDATE ON waitingroom.waiting_room_session
  FOR EACH ROW WHEN ((OLD.state, OLD.prequeue_at, OLD.opens_at, OLD.closes_at, OLD.epoch, OLD.hold_budget, OLD.hold_rate,
                      OLD.require_phone_verified, OLD.turnstile_mode, OLD.event_id, OLD.queue_id)
                IS DISTINCT FROM (NEW.state, NEW.prequeue_at, NEW.opens_at, NEW.closes_at, NEW.epoch, NEW.hold_budget,
                      NEW.hold_rate, NEW.require_phone_verified, NEW.turnstile_mode, NEW.event_id, NEW.queue_id))
  EXECUTE FUNCTION waitingroom.emit_session_state();

-- A revocation of a session that does not exist has nothing to project (the guard looks revocations up by its
-- live session's id): no event.
-- +goose StatementBegin
CREATE FUNCTION waitingroom.emit_revocation() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  q  text;
  ep int;
  admission boolean := TG_TABLE_NAME = 'waiting_room_admission';
BEGIN
  SELECT queue_id, epoch INTO q, ep FROM waitingroom.waiting_room_session WHERE id = NEW.session_id;
  IF q IS NULL THEN
    RETURN NULL;
  END IF;
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', q,
    CASE WHEN admission THEN 'waitingroom.admission.revoked' ELSE 'waitingroom.customer.revoked' END,
    jsonb_strip_nulls(jsonb_build_object(
      'queueId', q, 'sessionId', NEW.session_id::text, 'customerId', NEW.customer_id::text, 'epoch', ep::text,
      'jti', CASE WHEN admission THEN to_jsonb(NEW) ->> 'jti' END,
      'reason', CASE WHEN admission THEN NULL ELSE to_jsonb(NEW) ->> 'reason' END,
      'revokedAt', waitingroom.json_ts(CASE WHEN admission THEN (to_jsonb(NEW) ->> 'revoked_at')::timestamptz
                                            ELSE (to_jsonb(NEW) ->> 'created_at')::timestamptz END))));
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customer_revoked AFTER INSERT ON waitingroom.waiting_room_revocation
  FOR EACH ROW EXECUTE FUNCTION waitingroom.emit_revocation();
CREATE TRIGGER admission_revoked_insert AFTER INSERT ON waitingroom.waiting_room_admission
  FOR EACH ROW WHEN (NEW.revoked_at IS NOT NULL) EXECUTE FUNCTION waitingroom.emit_revocation();
CREATE TRIGGER admission_revoked_update AFTER UPDATE OF revoked_at ON waitingroom.waiting_room_admission
  FOR EACH ROW WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL) EXECUTE FUNCTION waitingroom.emit_revocation();

CREATE TABLE waitingroom.event_state (
  event_id         uuid PRIMARY KEY,
  status           text NOT NULL,
  first_sale_start timestamptz,
  version          bigint NOT NULL,
  updated_at       timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT, UPDATE, DELETE ON waitingroom.event_state TO svc_waitingroom;
GRANT USAGE, SELECT, UPDATE ON SEQUENCE waitingroom.session_state_version TO svc_waitingroom;

-- The gate switch reads event_state, not catalog's rows: the catalog grants this schema's 00002 kept for it go.
-- (The legacy 00029 revokes them too; on a fresh install this chain runs after it, and 00002 grants again.)
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('catalog.event') IS NOT NULL THEN
    REVOKE UPDATE (id) ON catalog.event FROM svc_waitingroom;
    REVOKE ALL ON catalog.event, catalog.show, catalog.ticket_type FROM svc_waitingroom;
  END IF;
  IF to_regnamespace('catalog') IS NOT NULL THEN
    REVOKE USAGE ON SCHEMA catalog FROM svc_waitingroom;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('catalog.event') IS NOT NULL THEN
    INSERT INTO waitingroom.event_state (event_id, status, first_sale_start, version)
    SELECT e.id, e.status::text,
           (SELECT min(tt.sale_starts_at) FROM catalog.ticket_type tt JOIN catalog.show s ON s.id = tt.show_id
             WHERE s.event_id = e.id AND s.status <> 'CANCELLED'),
           e.state_version
      FROM catalog.event e
    ON CONFLICT (event_id) DO NOTHING;
  END IF;
  IF to_regclass('public.audit_log') IS NOT NULL THEN
    WITH moved AS (DELETE FROM public.audit_log RETURNING id, actor, action, target, details, created_at)
    INSERT INTO waitingroom.audit_log (id, actor, action, target, details, created_at)
    SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;
  END IF;
  PERFORM waitingroom.add_session_state(s) FROM waitingroom.waiting_room_session s WHERE s.state <> 'ENDED' ORDER BY s.queue_id;
END $$;
-- +goose StatementEnd

-- +goose Down
-- The audit rows go back to the legacy table (all of them: the waiting room is the only writer of public's until
-- Task 14), the triggers and the projection go (rebuilt by Up; the consumer group re-reads the compacted topic).
-- The outbox rows the triggers wrote stay in waitingroom.outbox (the relay publishes the pending ones).
DROP TRIGGER IF EXISTS session_state_insert ON waitingroom.waiting_room_session;
DROP TRIGGER IF EXISTS session_state_update ON waitingroom.waiting_room_session;
DROP TRIGGER IF EXISTS customer_revoked ON waitingroom.waiting_room_revocation;
DROP TRIGGER IF EXISTS admission_revoked_insert ON waitingroom.waiting_room_admission;
DROP TRIGGER IF EXISTS admission_revoked_update ON waitingroom.waiting_room_admission;
DROP FUNCTION IF EXISTS waitingroom.emit_revocation();
DROP FUNCTION IF EXISTS waitingroom.emit_session_state();
DROP FUNCTION IF EXISTS waitingroom.add_session_state(waitingroom.waiting_room_session);
DROP FUNCTION IF EXISTS waitingroom.json_ts(timestamptz);
DROP FUNCTION IF EXISTS waitingroom.uuid_v7();
DROP SEQUENCE IF EXISTS waitingroom.session_state_version;
DROP TABLE IF EXISTS waitingroom.event_state;
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('catalog.event') IS NOT NULL THEN -- what 00002 left (the legacy 00029 Down grants the rest)
    GRANT UPDATE (id) ON catalog.event TO svc_waitingroom;
  END IF;
  IF to_regclass('public.audit_log') IS NOT NULL THEN
    WITH moved AS (DELETE FROM waitingroom.audit_log RETURNING id, actor, action, target, details, created_at)
    INSERT INTO public.audit_log (id, actor, action, target, details, created_at)
    SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;
  END IF;
END $$;
-- +goose StatementEnd
