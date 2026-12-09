-- +goose Up
-- Commerce's rows of the shared legacy tables move to its own, and commerce.outbox takes over from public.outbox
-- (plan services-split Task 12; this chain runs after the legacy one, whose 00026 moved commerce's tables, and
-- after 00001_init created commerce's outbox, job, periodic_lease and audit_log). Runs as the owner, one
-- transaction. Deploy: the old api is stopped first (compose: one-shot migrate, then commerce), so nothing
-- writes public.outbox from here on: commerce writes commerce.outbox, catalog catalog.outbox (catalog/00002),
-- identity, ticketing and notification their own since Tasks 5–8, and the queue never wrote it (its
-- InsertOrderEvent is dev / test only and writes commerce.outbox now). The rollback (previous images) writes
-- public.outbox again with lower seqs, under its own dt-seq-src "public": ticketing orders events of different
-- sources by meaning, so a late public row never undoes a commerce refund.
--   * outbox_seq (binding of Task 5's review): every commerce seq is above every public one, with a margin of
--     1 000 000 for rows of a late public writer. Then the unpublished non-catalog rows move, in seq order
--     (each gets the next commerce seq); cmd/commerce relays them with dt-seq-src "commerce".
--   * public.job: the pending jobs of commerce's queues (hold.expire, payment.query, refund.execute,
--     orders.cancel_show), attempts, error, run time, dedupe key and lease kept (a job a running old api holds
--     is not picked up before its lease has run out).
--   * public.periodic_lease: commerce's periodic tasks (the next run keeps its schedule); outbox.relay and
--     the legacy adoption (tickets.adopt_legacy) stay behind (public's relay lease, a task commerce no longer
--     runs).
--   * public.audit_log: commerce's rows (risk flag dismiss / action, the block of a flag's customer).
--   * Any other pending public.job row is refused (no owner left; see the end of the block).
--   * Transitional grant svc_waitingroom SELECT commerce.outbox (the queue's order.paid poll, #25): removed from
--     this file in Task 13 (waitingroom/00002 revokes it on databases that ran the earlier version; re-running this
--     file after -down-service=commerce must not bring it back). Rollback: ops/grant-commerce-outbox-to-wr.sql.
-- Locks: row locks on the moved rows only. A row whose key commerce's table already holds is dropped from
-- public with a NOTICE naming how many.
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
  stray   text;
BEGIN
  PERFORM setval('commerce.outbox_seq', greatest(
    (SELECT coalesce(max(seq), 0) FROM public.outbox) + 1000000,
    (SELECT coalesce(max(seq), 0) FROM commerce.outbox),
    (SELECT last_value FROM commerce.outbox_seq)));
  WITH moved AS (
    DELETE FROM public.outbox WHERE published_at IS NULL AND type NOT LIKE 'catalog.%'
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq
  )
  INSERT INTO commerce.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason FROM moved ORDER BY seq
  ON CONFLICT (id) DO NOTHING;

  WITH moved AS (
    DELETE FROM public.job WHERE queue IN ('hold.expire', 'payment.query', 'refund.execute', 'orders.cancel_show')
      AND done_at IS NULL
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
  ), ins AS (
    INSERT INTO commerce.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING
    RETURNING 1
  )
  SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM ins) INTO n_moved, n_kept;
  IF n_moved > n_kept THEN
    RAISE NOTICE 'commerce jobs: % pending legacy job(s) dropped, commerce.job already holds their dedupe key', n_moved - n_kept;
  END IF;

  WITH moved AS (
    DELETE FROM public.periodic_lease
     WHERE name NOT LIKE 'media.%' AND name NOT IN ('outbox.relay', 'tickets.adopt_legacy')
    RETURNING name, holder, until
  )
  INSERT INTO commerce.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved
  ON CONFLICT (name) DO NOTHING;

  WITH moved AS (
    DELETE FROM public.audit_log
     WHERE action LIKE 'RISK\_FLAG\_%' OR (action = 'CUSTOMER_BLOCK' AND details ? 'riskFlagId')
    RETURNING id, actor, action, target, details, created_at
  )
  INSERT INTO commerce.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved
  ON CONFLICT (id) DO NOTHING;

  -- every pending legacy job now has a home (00026: tickets.issue → ticketing, email.send → notification, and on
  -- a fresh install the ticketing / notification chains' 00002, which run after this one; this file: commerce's
  -- queues; catalog/00002: media.*). Anything else has no owner since Task 12: refuse, so it is decided by hand
  -- instead of being stranded.
  SELECT string_agg(DISTINCT queue, ', ') INTO stray FROM public.job
   WHERE done_at IS NULL AND queue NOT LIKE 'media.%' AND queue NOT IN ('tickets.issue', 'email.send');
  IF stray IS NOT NULL THEN
    RAISE EXCEPTION 'public.job has pending jobs of queue(s) % that no service runs since the catalog / commerce split: finish or delete them (or move them to their service''s job table), then migrate again', stray;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Never drops data (the rollback after Task 12 runs -down-service=commerce, then the legacy Down of 00026; the
-- schema's 00001_init Down then drops its emptied tables): every row of commerce's outbox (published history
-- included, seq, published_at and topic kept; public.outbox_seq is raised above them, so a legacy writer's next
-- seq is higher), job (done ones too; the dedupe key kept, a key public.job already holds is dropped with a
-- NOTICE), periodic_lease, audit_log and inbox goes to the legacy table of the same name. That includes the rows
-- written after the split.
REVOKE ALL ON commerce.outbox FROM svc_waitingroom;
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
BEGIN
  WITH moved AS (
    DELETE FROM commerce.outbox
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic
  )
  INSERT INTO public.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic FROM moved
  ON CONFLICT (id) DO NOTHING;
  PERFORM setval('public.outbox_seq', greatest((SELECT coalesce(max(seq), 1) FROM public.outbox), (SELECT last_value FROM public.outbox_seq)));

  WITH moved AS (
    DELETE FROM commerce.job
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at
  ), ins AS (
    INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING
    RETURNING 1
  )
  SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM ins) INTO n_moved, n_kept;
  IF n_moved > n_kept THEN
    RAISE NOTICE 'commerce.job: % row(s) dropped, public.job already holds their dedupe key', n_moved - n_kept;
  END IF;

  WITH moved AS (DELETE FROM commerce.periodic_lease RETURNING name, holder, until)
  INSERT INTO public.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved ON CONFLICT (name) DO NOTHING;

  WITH moved AS (DELETE FROM commerce.audit_log RETURNING id, actor, action, target, details, created_at)
  INSERT INTO public.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;

  WITH moved AS (DELETE FROM commerce.inbox RETURNING consumer, event_id, received_at)
  INSERT INTO public.inbox (consumer, event_id, received_at) SELECT consumer, event_id, received_at FROM moved
  ON CONFLICT (consumer, event_id) DO NOTHING;
END $$;
-- +goose StatementEnd
