-- +goose Up
-- The rest of the legacy tickets.issue hand-over (plan services-split Task 13, carried from the Task 12 review).
-- commerce no longer runs payments.AdoptLegacyTicketJobs, so two kinds of pending rows were stranded:
--   * a ticketing.job tickets.issue moved by 00019 whose order ticketing has no snapshot of (the adopter used to
--     build it): it retried "no order snapshot yet" until it gave up, a paid customer without tickets;
--   * a public.job tickets.issue that 00026 did not hand over because its order / show / event / venue join found
--     nothing (00026 joined them all): it stayed pending, run by nobody.
-- Here each such order gets the snapshot 00026 builds (commerce owns the order: commerce.orders, its live
-- order_item rows and the names on commerce.ticket_type; the display fields from catalog, LEFT JOINed, so a
-- missing show / event / venue leaves them empty as payments' order.paid does) and order_state from the order's
-- status (seq 0, only when ticketing has none). Every pending legacy public.job tickets.issue moves to
-- ticketing.job (dedupe key kept) and ends as done there. A snapshot-less job is re-armed (run_at now, attempts
-- 0). A job whose order does not exist in commerce cannot be adopted: it is left pending in ticketing.job with
-- last_error naming it, a WARNING is raised here, and ticketing logs alert=P1 on each run of a job without a
-- snapshot (tickets.HandleIssue), so it is loud, not silent.
-- Runs as the owner (reads commerce and catalog, writes ticketing). Re-runnable. Locks: row locks on the job
-- rows it updates; reads of the orders. Checked by migrations TestLegacyTicketJobsAdopted.
-- +goose StatementBegin
DO $$
DECLARE
  stranded int;
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('commerce.orders') IS NULL OR to_regclass('ticketing.job') IS NULL OR to_regclass('public.job') IS NULL
     OR to_regclass('catalog.event') IS NULL THEN
    RETURN;
  END IF;
  -- the legacy rows first: they join the ticketing rows below
  INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at)
  SELECT queue, dedupe_key, payload, now() FROM public.job WHERE queue = 'tickets.issue' AND done_at IS NULL
  ON CONFLICT (dedupe_key) DO NOTHING;
  UPDATE public.job SET done_at = now(), locked_until = NULL, last_error = 'moved to ticketing.job (00028)'
   WHERE queue = 'tickets.issue' AND done_at IS NULL;

  CREATE TEMP TABLE adopt ON COMMIT DROP AS
    SELECT DISTINCT (j.payload->>'orderId')::uuid AS order_id FROM ticketing.job j
     WHERE j.queue = 'tickets.issue' AND j.done_at IS NULL
       AND j.payload->>'orderId' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
       AND NOT EXISTS (SELECT 1 FROM ticketing.order_snapshot s WHERE s.order_id::text = lower(j.payload->>'orderId'));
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
        FROM commerce.order_item oi LEFT JOIN commerce.ticket_type tt ON tt.id = oi.ticket_type_id
        WHERE oi.order_id = o.id AND oi.status = 'ACTIVE'), '[]'::jsonb)))
    FROM adopt a JOIN commerce.orders o ON o.id = a.order_id
    LEFT JOIN catalog.show s ON s.id = o.show_id LEFT JOIN catalog.event e ON e.id = o.event_id
    LEFT JOIN catalog.venue v ON v.id = s.venue_id
  ON CONFLICT (order_id) DO NOTHING;
  INSERT INTO ticketing.order_state (order_id, status, version_seq)
  SELECT o.id, o.status::text, 0 FROM adopt a JOIN commerce.orders o ON o.id = a.order_id
  ON CONFLICT (order_id) DO NOTHING;
  -- the adopted jobs run at once, with their attempts back
  UPDATE ticketing.job j SET run_at = now(), attempts = 0, locked_until = NULL, last_error = 'adopted (00028)'
    FROM adopt a JOIN commerce.orders o ON o.id = a.order_id
   WHERE j.queue = 'tickets.issue' AND j.done_at IS NULL AND lower(j.payload->>'orderId') = o.id::text; -- text: a malformed id never casts
  -- not adoptable: no such order in commerce (a hand-made or never-committed job), or no uuid orderId at all. Kept
  -- pending, named. Compared as text, so a malformed payload never fails the migration.
  UPDATE ticketing.job j SET last_error = 'alert=P1 legacy tickets.issue not adoptable: order not in commerce.orders (00028)'
   WHERE j.queue = 'tickets.issue' AND j.done_at IS NULL
     AND NOT EXISTS (SELECT 1 FROM ticketing.order_snapshot s WHERE s.order_id::text = lower(j.payload->>'orderId'));
  GET DIAGNOSTICS stranded = ROW_COUNT;
  IF stranded > 0 THEN
    RAISE WARNING 'alert=P1: % pending tickets.issue job(s) in ticketing.job cannot be adopted (no order); see last_error', stranded;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the adopted snapshots and jobs are ticketing's to run (as with 00026's hand-over).
SELECT 1;
