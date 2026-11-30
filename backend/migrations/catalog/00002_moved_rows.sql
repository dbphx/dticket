-- +goose Up
-- Catalog's rows of the shared legacy tables move to its own (plan services-split Task 12; this chain runs after
-- the legacy one, whose 00026 moved catalog's tables, and after 00001_init created catalog's outbox, job,
-- periodic_lease and audit_log). Runs as the owner, one transaction.
--   * public.job: the pending media.* jobs (media.process; attempts, error, run time, dedupe key and lease
--     kept). A job a running old api still holds keeps its locked_until, so cmd/catalog does not run it twice
--     before that lease has run out (media.process is idempotent on the asset anyway).
--   * public.periodic_lease: catalog's periodic tasks (media.*): the next run keeps its schedule.
--   * public.audit_log: the rows of catalog's actions (CATALOG_*), the backoffice history of events, shows,
--     ticket types, venues and seat maps.
--   * public.outbox: catalog's unpublished rows (type catalog.*: event-state snapshots and facts), in seq order
--     (each gets the next catalog.outbox seq; consumers order catalog events by the snapshot version, not seq).
--     cmd/catalog relays catalog.outbox; nothing writes public.outbox any more after this task.
-- Locks: row locks on the moved rows only. A row whose key catalog's table already holds (dedupe key, lease
-- name, id) is dropped from public with a NOTICE naming how many.
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
BEGIN
  WITH moved AS (
    DELETE FROM public.job WHERE queue LIKE 'media.%' AND done_at IS NULL
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
  ), ins AS (
    INSERT INTO catalog.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING
    RETURNING 1
  )
  SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM ins) INTO n_moved, n_kept;
  IF n_moved > n_kept THEN
    RAISE NOTICE 'media jobs: % pending legacy job(s) dropped, catalog.job already holds their dedupe key', n_moved - n_kept;
  END IF;

  WITH moved AS (
    DELETE FROM public.periodic_lease WHERE name LIKE 'media.%' RETURNING name, holder, until
  )
  INSERT INTO catalog.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved
  ON CONFLICT (name) DO NOTHING;

  WITH moved AS (
    DELETE FROM public.audit_log WHERE action LIKE 'CATALOG\_%' RETURNING id, actor, action, target, details, created_at
  )
  INSERT INTO catalog.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved
  ON CONFLICT (id) DO NOTHING;

  WITH moved AS (
    DELETE FROM public.outbox WHERE published_at IS NULL AND type LIKE 'catalog.%'
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq
  )
  INSERT INTO catalog.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason FROM moved ORDER BY seq
  ON CONFLICT (id) DO NOTHING;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Never drops data (the rollback after Task 12 runs -down-service=catalog, then the legacy Down of 00026; the
-- schema's 00001_init Down then drops its emptied tables): every row of catalog's outbox (published history
-- included, seq, published_at and topic kept; public.outbox_seq is raised above them, so a legacy writer's next
-- seq is higher), job (done ones too; the dedupe key kept, a key public.job already holds is dropped with a
-- NOTICE), periodic_lease, audit_log and inbox goes to the legacy table of the same name. That includes the rows
-- written after the split.
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
BEGIN
  WITH moved AS (
    DELETE FROM catalog.outbox
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic
  )
  INSERT INTO public.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq, published_at, topic FROM moved
  ON CONFLICT (id) DO NOTHING;
  PERFORM setval('public.outbox_seq', greatest((SELECT coalesce(max(seq), 1) FROM public.outbox), (SELECT last_value FROM public.outbox_seq)));

  WITH moved AS (
    DELETE FROM catalog.job
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at
  ), ins AS (
    INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until, done_at FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING
    RETURNING 1
  )
  SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM ins) INTO n_moved, n_kept;
  IF n_moved > n_kept THEN
    RAISE NOTICE 'catalog.job: % row(s) dropped, public.job already holds their dedupe key', n_moved - n_kept;
  END IF;

  WITH moved AS (DELETE FROM catalog.periodic_lease RETURNING name, holder, until)
  INSERT INTO public.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved ON CONFLICT (name) DO NOTHING;

  WITH moved AS (DELETE FROM catalog.audit_log RETURNING id, actor, action, target, details, created_at)
  INSERT INTO public.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;

  WITH moved AS (DELETE FROM catalog.inbox RETURNING consumer, event_id, received_at)
  INSERT INTO public.inbox (consumer, event_id, received_at) SELECT consumer, event_id, received_at FROM moved
  ON CONFLICT (consumer, event_id) DO NOTHING;
END $$;
-- +goose StatementEnd
