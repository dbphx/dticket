-- +goose NO TRANSACTION
-- +goose Up
-- Waiting-room extraction (plan services-split Task 14): the waiting room's tables move to schema waitingroom
-- (cmd/queue, role svc_waitingroom, search_path=waitingroom). After this file public holds no live table: the
-- legacy outbox / inbox / job / periodic_lease / audit_log keep only history (every pending row has an owner
-- since Task 12; the waiting room's audit rows move in migrations/waitingroom/00003, which runs after this
-- chain and owns the outbox triggers, the event-state projection and its backfill).
--   * waiting_room_session, _ticket, _admission, _revocation, _serving_log, _open_batch, _flag → waitingroom
--     (indexes, constraints and the two session foreign keys move with them; both ends move, so no FK crosses).
--   * waiting_room_outbox_cursor is dropped: WR_ORDER_EVENTS=kafka is the default (Task 13), whose cursor is
--     the consumer group's committed offset. The WR_ORDER_EVENTS=outbox rollback recreates it, empty, in
--     waitingroom (backend/migrations/ops/grant-commerce-outbox-to-wr.sql, seeded 30 min back like the Kafka
--     first start).
--   * Grants: svc_waitingroom gets DML on the moved tables. Revoked, so that every role reads only its own
--     schema (TestServiceRolesIsolated, empty transitional list): svc_commerce's SELECT on the session,
--     revocation and admission rows (the guard's Redis-down fallbacks and Resolve now read commerce.wr_queue /
--     wr_revocation, fed by the waiting room's events: commerce/00003; rollback GUARD_QUEUE_SOURCE=wrpg +
--     ops/grant-wr-to-commerce.sql), svc_catalog's SELECT, UPDATE on the session (an event cancel no longer
--     ends the gate in catalog's transaction: the waiting room consumes catalog.event.state and ends it
--     itself), and svc_waitingroom's catalog SELECTs and UPDATE (id) on catalog.event (the gate switch reads
--     waitingroom.event_state, the same consumer's projection).
--   * search_path of the dev owner role (e2e psql, tools): every service schema before public, in one step
--     (ruling of Task 8: public first only while it held live rows). An unqualified name of a table that
--     repeats across schemas (outbox, inbox, job, periodic_lease, audit_log, ticket_type) now resolves to
--     commerce's: e2e and tools qualify them.
--
-- Deploy: stop the queue (http and controller) and commerce first, as for 00026 (compose: one-shot migrate,
-- then the services). An older queue's unqualified SQL on search_path=public, and an older commerce's
-- public.waiting_room_* reads, fail once the tables have moved: images before this task cannot run on it.
-- Rollback (docs/system/operations.md): stop the queue and commerce, `cmd/migrate -down-service=waitingroom`
-- down to 00002 (goose down-to 2 on waitingroom.goose_db_version: its 00003 moves the audit rows back and drops
-- the triggers and the projection), `-down-service=commerce` down to 00002 (drops the guard's projection), then
-- the legacy Down of this file, then start the previous images.
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short transaction under lock_timeout 2 s
-- and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * ALTER TABLE … SET SCHEMA: catalog updates; ACCESS EXCLUSIVE on that table for an instant. A table with a
--     foreign key to waiting_room_session also locks the session table; the session table moves first (the
--     application's order: session, then its rows).
--   * DROP TABLE waiting_room_outbox_cursor: an instant ACCESS EXCLUSIVE on a table nothing reads (kafka mode).
--   * GRANT / REVOKE / ALTER ROLE: catalog rows only.
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_session SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_ticket SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_admission SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_revocation SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_serving_log SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_open_batch SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.waiting_room_flag SET SCHEMA waitingroom;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  DROP TABLE IF EXISTS public.waiting_room_outbox_cursor;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  SET LOCAL lock_timeout = '2s';
  FOREACH t IN ARRAY ARRAY['waiting_room_session', 'waiting_room_ticket', 'waiting_room_admission', 'waiting_room_revocation',
                           'waiting_room_serving_log', 'waiting_room_open_batch', 'waiting_room_flag'] LOOP
    EXECUTE format('REVOKE ALL ON waitingroom.%I FROM svc_commerce, svc_catalog', t);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON waitingroom.%I TO svc_waitingroom', t);
  END LOOP;
  -- the gate switch reads its own projection (waitingroom.event_state) now; REVOKE on a table also revokes its
  -- column grants (UPDATE (id), for the old FOR SHARE OF e), named here as well for the reader
  IF to_regclass('catalog.event') IS NOT NULL THEN
    REVOKE UPDATE (id) ON catalog.event FROM svc_waitingroom;
    REVOKE ALL ON catalog.event FROM svc_waitingroom;
  END IF;
  IF to_regclass('catalog.show') IS NOT NULL THEN
    REVOKE ALL ON catalog.show FROM svc_waitingroom;
  END IF;
  IF to_regclass('catalog.ticket_type') IS NOT NULL THEN
    REVOKE ALL ON catalog.ticket_type FROM svc_waitingroom;
  END IF;
  IF to_regnamespace('catalog') IS NOT NULL THEN
    REVOKE USAGE ON SCHEMA catalog FROM svc_waitingroom;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket SET search_path = commerce, catalog, identity, waitingroom, ticketing, notification, public;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Never drops data: the tables go back to public with their rows, the grants of Task 13 come back (the
-- transitional ones of the plan's table), the cursor table comes back empty (the Kafka consumer never used
-- it), the dev role puts public first again. Refused while waitingroom's chain is past 00002 (its 00003 holds
-- the triggers on these tables and the audit rows it moved: roll it back first).
-- +goose StatementBegin
DO $$
DECLARE
  v bigint;
BEGIN
  IF to_regclass('waitingroom.goose_db_version') IS NOT NULL THEN
    SELECT coalesce(max(version_id), 0) INTO v FROM waitingroom.goose_db_version WHERE is_applied;
    IF v > 2 THEN
      RAISE EXCEPTION 'schema waitingroom has migration % applied: roll it back to 00002 first (cmd/migrate -down-service=waitingroom)', v;
    END IF;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_session SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_ticket SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_admission SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_revocation SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_serving_log SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_open_batch SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS waitingroom.waiting_room_flag SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
DECLARE
  t text;
BEGIN
  SET LOCAL lock_timeout = '2s';
  CREATE TABLE IF NOT EXISTS public.waiting_room_outbox_cursor (
    consumer text PRIMARY KEY,
    last_id uuid,
    last_created_at timestamptz
  );
  FOREACH t IN ARRAY ARRAY['waiting_room_session', 'waiting_room_ticket', 'waiting_room_admission', 'waiting_room_revocation',
                           'waiting_room_serving_log', 'waiting_room_open_batch', 'waiting_room_flag'] LOOP
    IF to_regclass('public.' || t) IS NOT NULL THEN
      EXECUTE format('REVOKE ALL ON public.%I FROM svc_waitingroom', t);
    END IF;
  END LOOP;
  IF to_regclass('public.waiting_room_session') IS NOT NULL THEN
    GRANT SELECT ON public.waiting_room_session, public.waiting_room_revocation, public.waiting_room_admission TO svc_commerce;
    GRANT SELECT, UPDATE ON public.waiting_room_session TO svc_catalog;
  END IF;
  IF to_regclass('catalog.event') IS NOT NULL THEN
    GRANT USAGE ON SCHEMA catalog TO svc_waitingroom;
    GRANT SELECT ON catalog.event, catalog.show, catalog.ticket_type TO svc_waitingroom;
    GRANT UPDATE (id) ON catalog.event TO svc_waitingroom;
  END IF;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket SET search_path = public, commerce, catalog, identity, waitingroom, ticketing, notification;
  END IF;
END $$;
-- +goose StatementEnd
