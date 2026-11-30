-- +goose NO TRANSACTION
-- +goose Up
-- Catalog and commerce extraction (plan services-split Task 12): the catalog tables move to schema catalog
-- (cmd/catalog, role svc_catalog, search_path=catalog), the commerce tables to schema commerce (cmd/commerce,
-- the former api, role svc_commerce, search_path=commerce). catalog_ticket_type_def becomes catalog.ticket_type
-- (catalog's definition); commerce.ticket_type is commerce's inventory row (same id). The enum types go with
-- the tables that use them; inventory_mode is used on both sides, so commerce keeps the original (its hot
-- ticket_type is not rewritten) and catalog gets its own copy (the small definition table is rewritten once).
-- The foreign keys between the two schemas go: commerce knows events and shows through its sale projection
-- (commerce.sale_event / sale_show), never through catalog's rows. commerce.sale_show gains the show's name
-- (projected from the event-state snapshot, read by the order.paid snapshot). The rows of the shared
-- infrastructure tables (pending jobs, unpublished outbox rows, leases, audit rows) move in
-- migrations/catalog/00002 and migrations/commerce/00002: those tables come from the schema chains, which run
-- after this one.
--
-- Deploy: stop the old api first (compose does: one-shot migrate, then commerce and catalog). The old api's
-- unqualified statements fail once its tables have moved: images before this task cannot run on this schema.
-- Rollback (docs/system/operations.md): stop catalog and commerce, `cmd/migrate -down-service=commerce`, then
-- `-down-service=catalog` (their 00002 Down moves every row of their outbox, job, periodic_lease, audit_log and
-- inbox back to the legacy tables, published history and seqs included), then the legacy Down of 00027 and
-- this file (goose down-to 25: the tables, types and FKs go back to public), then start the previous images.
-- Lost: commerce.sale_show.name (a projected copy, refilled by the next snapshot). Kept where they went: the
-- legacy tickets.issue / email.send jobs this file handed to ticketing / notification (those services run them).
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short transaction under lock_timeout
-- 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * DROP CONSTRAINT of a cross-schema FK removes its triggers on the referenced table too: ACCESS EXCLUSIVE
--     on both for an instant. The referenced table (event / show) is locked first, the application's order.
--   * ALTER TYPE / ALTER TABLE … SET SCHEMA, RENAME: catalog updates; ACCESS EXCLUSIVE on that table only, for
--     an instant. Indexes, constraints and owned sequences move with the table.
--   * ALTER COLUMN catalog_ticket_type_def.mode TYPE catalog.inventory_mode: a rewrite of the definition table
--     (one row per ticket type, written by the backoffice only).
--   * ADD COLUMN sale_show.name (no default): catalog only; the backfill updates sale_show (a projection).
--
-- search_path: the dev owner role keeps public first (ruling of Task 8, until Task 14). Every name of a moved
-- table still resolves for it (commerce comes before catalog, so an unqualified ticket_type is commerce's
-- inventory row); e2e and tools qualify the names that repeat (ticket_type, outbox, job, audit_log, …).
-- The services set search_path to their own schema in their DSN.

-- The legacy hand-over of the ticket and e-mail jobs (fix round 1, I6). commerce no longer runs
-- tickets.adopt_legacy (it read public.job and wrote ticketing's tables), so a pending public.job row of
-- tickets.issue or email.send (an api older than the ticketing / notification extraction, still running during
-- that rollout) would be stranded: a paid order without tickets or e-mail. Here, while the orders are still in
-- public, each such tickets.issue gets what payments.AdoptLegacyTicketJobs gave it (the order.paid snapshot
-- built from the order, its show, event, venue and live items; order_state from the order's status, seq 0; the
-- job in ticketing.job, dedupe key kept) and each email.send moves to notification.job with its lease. The
-- legacy rows end as done. Any other pending legacy job is refused in commerce/00002 (no owner left).
-- Locks: row locks on the jobs; reads of the orders.
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.orders') IS NULL OR to_regclass('ticketing.job') IS NULL OR to_regclass('public.job') IS NULL THEN
    RETURN;
  END IF;
  CREATE TEMP TABLE legacy_issue ON COMMIT DROP AS
    SELECT DISTINCT (payload->>'orderId')::uuid AS order_id FROM public.job
     WHERE queue = 'tickets.issue' AND done_at IS NULL
       AND payload->>'orderId' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';
  INSERT INTO ticketing.order_snapshot (order_id, payload)
  SELECT o.id, jsonb_strip_nulls(jsonb_build_object(
      'orderId', o.id::text, 'orderCode', o.code, 'customerId', o.customer_id::text, 'eventId', o.event_id::text,
      'showId', o.show_id::text, 'buyerEmail', nullif(o.buyer_email, ''),
      'paidAt', to_char(o.paid_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'eventTitle', e.title, 'showName', nullif(s.name, ''),
      'showStartsAt', to_char(s.starts_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'venueName', v.name,
      'venueAddress', CASE v.province_code WHEN '01' THEN 'Hà Nội' WHEN '79' THEN 'TP. Hồ Chí Minh' WHEN '48' THEN 'Đà Nẵng' WHEN '31' THEN 'Hải Phòng' WHEN '92' THEN 'Cần Thơ' WHEN '46' THEN 'Huế' WHEN '56' THEN 'Khánh Hòa' WHEN '75' THEN 'Đồng Nai' WHEN '74' THEN 'Bình Dương' WHEN '77' THEN 'Bà Rịa - Vũng Tàu' WHEN '68' THEN 'Lâm Đồng' WHEN '22' THEN 'Quảng Ninh' END, 'total', o.total_amount::text,
      'items', coalesce((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
          'orderItemId', oi.id::text, 'ticketTypeId', oi.ticket_type_id::text, 'ticketTypeName', tt.name,
          'showSeatId', oi.show_seat_id::text, 'seatLabel', nullif(oi.seat_label, ''), 'unitPrice', oi.unit_price::text,
          'zoneCode', nullif(tt.zone_code, ''))) ORDER BY oi.created_at, oi.id)
        FROM public.order_item oi JOIN public.ticket_type tt ON tt.id = oi.ticket_type_id
        WHERE oi.order_id = o.id AND oi.status = 'ACTIVE'), '[]'::jsonb)))
    FROM legacy_issue l JOIN public.orders o ON o.id = l.order_id
    JOIN public.show s ON s.id = o.show_id JOIN public.event e ON e.id = o.event_id JOIN public.venue v ON v.id = s.venue_id
  ON CONFLICT (order_id) DO NOTHING;
  INSERT INTO ticketing.order_state (order_id, status, version_seq)
  SELECT o.id, o.status::text, 0 FROM legacy_issue l JOIN public.orders o ON o.id = l.order_id
  ON CONFLICT (order_id) DO NOTHING;
  INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at)
  SELECT j.queue, j.dedupe_key, j.payload, now() FROM public.job j JOIN legacy_issue l ON (j.payload->>'orderId')::uuid = l.order_id
   WHERE j.queue = 'tickets.issue' AND j.done_at IS NULL
  ON CONFLICT (dedupe_key) DO NOTHING;
  UPDATE public.job SET done_at = now(), locked_until = NULL, last_error = 'moved to ticketing.job (00026)'
   WHERE queue = 'tickets.issue' AND done_at IS NULL AND (payload->>'orderId') IN (SELECT order_id::text FROM legacy_issue);
  IF to_regclass('notification.job') IS NOT NULL THEN
    WITH moved AS (
      DELETE FROM public.job WHERE queue = 'email.send' AND done_at IS NULL
      RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
    )
    INSERT INTO notification.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('catalog.inventory_mode') IS NULL THEN
    CREATE TYPE catalog.inventory_mode AS ENUM ('GA', 'SEATED');
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
DECLARE
  def    regclass := coalesce(to_regclass('public.catalog_ticket_type_def'), to_regclass('catalog.catalog_ticket_type_def'),
                              to_regclass('catalog.ticket_type'));
  c      record;
  checks text[] := '{}';
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF def IS NOT NULL AND (SELECT atttypid FROM pg_attribute WHERE attrelid = def AND attname = 'mode') <> 'catalog.inventory_mode'::regtype THEN
    -- the CHECKs comparing mode with a literal of the old type are re-created with the new one
    FOR c IN SELECT conname, pg_get_constraintdef(oid) AS d FROM pg_constraint
             WHERE conrelid = def AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%inventory_mode%' LOOP
      EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', def, c.conname);
      checks := checks || ARRAY[c.conname::text, regexp_replace(c.d, '::(public\.)?inventory_mode', '::catalog.inventory_mode', 'g')];
    END LOOP;
    EXECUTE format('ALTER TABLE %s ALTER COLUMN mode TYPE catalog.inventory_mode USING mode::text::catalog.inventory_mode', def);
    FOR i IN 1 .. coalesce(array_length(checks, 1), 0) / 2 LOOP
      EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', def, checks[2 * i - 1], checks[2 * i]);
    END LOOP;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ticket_type_show_id_fkey' AND conrelid = to_regclass('public.ticket_type')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.ticket_type DROP CONSTRAINT ticket_type_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'hold_show_id_fkey' AND conrelid = to_regclass('public.hold')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.hold DROP CONSTRAINT hold_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_seat_show_id_fkey' AND conrelid = to_regclass('public.show_seat')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.show_seat DROP CONSTRAINT show_seat_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_section_show_id_fkey' AND conrelid = to_regclass('public.show_section')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.show_section DROP CONSTRAINT show_section_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_event_id_fkey' AND conrelid = to_regclass('public.orders')) THEN
    LOCK TABLE public.event IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders DROP CONSTRAINT orders_event_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_show_id_fkey' AND conrelid = to_regclass('public.orders')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders DROP CONSTRAINT orders_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'refund_batch_show_id_fkey' AND conrelid = to_regclass('public.refund_batch')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.refund_batch DROP CONSTRAINT refund_batch_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'risk_flag_show_id_fkey' AND conrelid = to_regclass('public.risk_flag')) THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.risk_flag DROP CONSTRAINT risk_flag_show_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.event_status') IS NOT NULL THEN
    ALTER TYPE public.event_status SET SCHEMA catalog;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.show_status') IS NOT NULL THEN
    ALTER TYPE public.show_status SET SCHEMA catalog;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.attempt_status') IS NOT NULL THEN
    ALTER TYPE public.attempt_status SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.hold_status') IS NOT NULL THEN
    ALTER TYPE public.hold_status SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.inventory_mode') IS NOT NULL THEN
    ALTER TYPE public.inventory_mode SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.order_channel') IS NOT NULL THEN
    ALTER TYPE public.order_channel SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.order_status') IS NOT NULL THEN
    ALTER TYPE public.order_status SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.payment_provider') IS NOT NULL THEN
    ALTER TYPE public.payment_provider SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.refund_kind') IS NOT NULL THEN
    ALTER TYPE public.refund_kind SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.refund_method') IS NOT NULL THEN
    ALTER TYPE public.refund_method SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.refund_status') IS NOT NULL THEN
    ALTER TYPE public.refund_status SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('public.show_seat_status') IS NOT NULL THEN
    ALTER TYPE public.show_seat_status SET SCHEMA commerce;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.category SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.venue SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.venue_section SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.seat SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.media_asset SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.event SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.event_slug_history SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.show SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.catalog_ticket_type_def SET SCHEMA catalog;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.ticket_type SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.ticket_type_bucket SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.show_seat SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.show_section SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.hold SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.hold_line SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.customer_show_quota SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.orders SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.order_item SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.order_status_history SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.payment_attempt SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.payment_callback_log SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.payment_incident SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.payment_method_config SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.refund_batch SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.refund SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.refund_item SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.idempotency_key SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.risk_checkout_event SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.risk_flag SET SCHEMA commerce;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.catalog_ticket_type_def RENAME TO ticket_type;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE commerce.sale_show ADD COLUMN IF NOT EXISTS name text;
  UPDATE commerce.sale_show ss SET name = s.name FROM catalog.show s WHERE s.id = ss.id AND ss.name IS DISTINCT FROM s.name;
END $$;
-- +goose StatementEnd

-- DML for the service roles on their moved tables (moved tables do not get the schema's default privileges).
GRANT SELECT, INSERT, UPDATE, DELETE ON catalog.category, catalog.venue, catalog.venue_section, catalog.seat,
  catalog.media_asset, catalog.event, catalog.event_slug_history, catalog.show, catalog.ticket_type TO svc_catalog;
GRANT SELECT, INSERT, UPDATE, DELETE ON commerce.ticket_type, commerce.ticket_type_bucket, commerce.show_seat,
  commerce.show_section, commerce.hold, commerce.hold_line, commerce.customer_show_quota, commerce.orders,
  commerce.order_item, commerce.order_status_history, commerce.payment_attempt, commerce.payment_callback_log,
  commerce.payment_incident, commerce.payment_method_config, commerce.refund_batch, commerce.refund,
  commerce.refund_item, commerce.idempotency_key, commerce.risk_checkout_event, commerce.risk_flag TO svc_commerce;

-- Transitional grants (plan services-split, "Transitional grants"; migrations/schemas_int_test.go lists each):
--   * svc_waitingroom (the queue still connects as the owner until Task 14; the grants are what its role needs):
--     the gate's event row and first sale start (wr/pg GateEventRow), status.events availability (#27),
--     carried orders (#26); commerce.outbox (order.paid poll, #25) in migrations/commerce/00002. Revoked in 13.
--   * svc_commerce: the guard's Redis-down fallbacks read the waiting room's session, revocation and admission
--     rows (#24), in public until Task 14 moves them (and revokes this).
--   * svc_catalog: an event / show cancel ends the event's waiting-room session in the same transaction
--     (catalogadmin endGate, wr/pg EndEventSessions). Revoked in 14.
GRANT USAGE ON SCHEMA catalog, commerce TO svc_waitingroom;
GRANT SELECT ON catalog.event, catalog.show, catalog.ticket_type, commerce.ticket_type, commerce.ticket_type_bucket,
  commerce.show_seat, commerce.hold, commerce.orders TO svc_waitingroom;
GRANT SELECT ON public.waiting_room_session, public.waiting_room_revocation, public.waiting_room_admission TO svc_commerce;
GRANT SELECT, UPDATE ON public.waiting_room_session TO svc_catalog;

-- +goose Down
-- Never drops data: the tables go back to public with their rows, the foreign keys come back NOT VALID (no scan
-- under the lock). Refused while the catalog or commerce chain is past 00001_init (their 00002 holds the moved
-- jobs, outbox rows, leases and audit rows: cmd/migrate -down-service=commerce, then catalog, first). Same lock
-- discipline as Up. sale_show.name is dropped (a projected copy of show.name).
-- +goose StatementBegin
DO $$
DECLARE
  s text;
  v bigint;
BEGIN
  FOREACH s IN ARRAY ARRAY['commerce', 'catalog'] LOOP
    IF to_regclass(s || '.goose_db_version') IS NOT NULL THEN
      EXECUTE format('SELECT coalesce(max(version_id), 0) FROM %I.goose_db_version WHERE is_applied', s) INTO v;
      IF v > 1 THEN
        RAISE EXCEPTION 'schema % has migration % applied: roll it back first (cmd/migrate -down-service=%)', s, v, s;
      END IF;
    END IF;
  END LOOP;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.waiting_room_session') IS NOT NULL THEN
    REVOKE ALL ON public.waiting_room_session, public.waiting_room_revocation, public.waiting_room_admission FROM svc_commerce;
    REVOKE ALL ON public.waiting_room_session FROM svc_catalog;
  END IF;
  IF to_regclass('catalog.event') IS NOT NULL THEN
    REVOKE ALL ON catalog.event, catalog.show, catalog.ticket_type, commerce.ticket_type, commerce.ticket_type_bucket,
      commerce.show_seat, commerce.hold, commerce.orders FROM svc_waitingroom;
  END IF;
  REVOKE USAGE ON SCHEMA catalog, commerce FROM svc_waitingroom;
  ALTER TABLE commerce.sale_show DROP COLUMN IF EXISTS name;
  ALTER TABLE IF EXISTS catalog.ticket_type RENAME TO catalog_ticket_type_def;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.ticket_type SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.ticket_type_bucket SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.show_seat SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.show_section SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.hold SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.hold_line SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.customer_show_quota SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.orders SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.order_item SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.order_status_history SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.payment_attempt SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.payment_callback_log SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.payment_incident SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.payment_method_config SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.refund_batch SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.refund SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.refund_item SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.idempotency_key SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.risk_checkout_event SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS commerce.risk_flag SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.category SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.venue SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.venue_section SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.seat SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.media_asset SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.event SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.event_slug_history SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.show SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS catalog.catalog_ticket_type_def SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.attempt_status') IS NOT NULL THEN
    ALTER TYPE commerce.attempt_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.hold_status') IS NOT NULL THEN
    ALTER TYPE commerce.hold_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.inventory_mode') IS NOT NULL THEN
    ALTER TYPE commerce.inventory_mode SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.order_channel') IS NOT NULL THEN
    ALTER TYPE commerce.order_channel SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.order_status') IS NOT NULL THEN
    ALTER TYPE commerce.order_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.payment_provider') IS NOT NULL THEN
    ALTER TYPE commerce.payment_provider SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.refund_kind') IS NOT NULL THEN
    ALTER TYPE commerce.refund_kind SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.refund_method') IS NOT NULL THEN
    ALTER TYPE commerce.refund_method SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.refund_status') IS NOT NULL THEN
    ALTER TYPE commerce.refund_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('commerce.show_seat_status') IS NOT NULL THEN
    ALTER TYPE commerce.show_seat_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('catalog.event_status') IS NOT NULL THEN
    ALTER TYPE catalog.event_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regtype('catalog.show_status') IS NOT NULL THEN
    ALTER TYPE catalog.show_status SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
DECLARE
  c      record;
  checks text[] := '{}';
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.catalog_ticket_type_def') IS NOT NULL AND (SELECT atttypid FROM pg_attribute
      WHERE attrelid = 'public.catalog_ticket_type_def'::regclass AND attname = 'mode') <> 'public.inventory_mode'::regtype THEN
    FOR c IN SELECT conname, pg_get_constraintdef(oid) AS d FROM pg_constraint
             WHERE conrelid = 'public.catalog_ticket_type_def'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%inventory_mode%' LOOP
      EXECUTE format('ALTER TABLE public.catalog_ticket_type_def DROP CONSTRAINT %I', c.conname);
      checks := checks || ARRAY[c.conname::text, regexp_replace(c.d, '::(catalog\.)?inventory_mode', '::public.inventory_mode', 'g')];
    END LOOP;
    ALTER TABLE public.catalog_ticket_type_def ALTER COLUMN mode TYPE public.inventory_mode USING mode::text::public.inventory_mode;
    FOR i IN 1 .. coalesce(array_length(checks, 1), 0) / 2 LOOP
      EXECUTE format('ALTER TABLE public.catalog_ticket_type_def ADD CONSTRAINT %I %s', checks[2 * i - 1], checks[2 * i]);
    END LOOP;
  END IF;
  DROP TYPE IF EXISTS catalog.inventory_mode;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.ticket_type') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ticket_type_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.ticket_type ADD CONSTRAINT ticket_type_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.hold') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'hold_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.hold ADD CONSTRAINT hold_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.show_seat') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_seat_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.show_seat ADD CONSTRAINT show_seat_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.show_section') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_section_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.show_section ADD CONSTRAINT show_section_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.orders') IS NOT NULL AND to_regclass('public.event') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_event_id_fkey') THEN
    LOCK TABLE public.event IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders ADD CONSTRAINT orders_event_id_fkey FOREIGN KEY (event_id) REFERENCES public.event(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.orders') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders ADD CONSTRAINT orders_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.refund_batch') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'refund_batch_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.refund_batch ADD CONSTRAINT refund_batch_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.risk_flag') IS NOT NULL AND to_regclass('public.show') IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'risk_flag_show_id_fkey') THEN
    LOCK TABLE public.show IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.risk_flag ADD CONSTRAINT risk_flag_show_id_fkey FOREIGN KEY (show_id) REFERENCES public.show(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.orders') IS NOT NULL THEN
    REVOKE ALL ON public.category, public.venue, public.venue_section, public.seat, public.media_asset, public.event,
      public.event_slug_history, public.show, public.catalog_ticket_type_def FROM svc_catalog;
    REVOKE ALL ON public.ticket_type, public.ticket_type_bucket, public.show_seat, public.show_section, public.hold,
      public.hold_line, public.customer_show_quota, public.orders, public.order_item, public.order_status_history,
      public.payment_attempt, public.payment_callback_log, public.payment_incident, public.payment_method_config,
      public.refund_batch, public.refund, public.refund_item, public.idempotency_key, public.risk_checkout_event,
      public.risk_flag FROM svc_commerce;
  END IF;
END $$;
-- +goose StatementEnd
