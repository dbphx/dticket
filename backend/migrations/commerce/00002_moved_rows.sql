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
--   * Transitional grant: svc_waitingroom SELECT commerce.outbox (the queue's order.paid poll, #25; revoked in
--     Task 13).
-- Locks: row locks on the moved rows only. A row whose key commerce's table already holds is dropped from
-- public with a NOTICE naming how many.
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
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
END $$;
-- +goose StatementEnd
GRANT SELECT ON commerce.outbox TO svc_waitingroom;

-- +goose Down
-- Never drops data: the pending jobs of commerce's queues, the leases, commerce's audit rows and the
-- unpublished commerce outbox rows go back to the legacy tables (outbox rows get public seqs, in commerce seq
-- order). commerce.outbox_seq is not lowered (its seqs stay above public's).
REVOKE ALL ON commerce.outbox FROM svc_waitingroom;
-- +goose StatementBegin
DO $$
BEGIN
  WITH moved AS (
    DELETE FROM commerce.outbox WHERE published_at IS NULL
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq
  )
  INSERT INTO public.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason FROM moved ORDER BY seq
  ON CONFLICT (id) DO NOTHING;

  WITH moved AS (
    DELETE FROM commerce.job WHERE done_at IS NULL
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
  )
  INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
  SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
  ON CONFLICT (dedupe_key) DO NOTHING;

  WITH moved AS (DELETE FROM commerce.periodic_lease RETURNING name, holder, until)
  INSERT INTO public.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved ON CONFLICT (name) DO NOTHING;

  WITH moved AS (DELETE FROM commerce.audit_log RETURNING id, actor, action, target, details, created_at)
  INSERT INTO public.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;
END $$;
-- +goose StatementEnd
