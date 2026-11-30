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
-- Never drops data: the pending media jobs, the catalog leases, the CATALOG_* audit rows and the unpublished
-- catalog outbox rows go back to the legacy tables (outbox rows get public seqs, in catalog seq order).
-- +goose StatementBegin
DO $$
BEGIN
  WITH moved AS (
    DELETE FROM catalog.job WHERE queue LIKE 'media.%' AND done_at IS NULL
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
  )
  INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
  SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
  ON CONFLICT (dedupe_key) DO NOTHING;

  WITH moved AS (DELETE FROM catalog.periodic_lease WHERE name LIKE 'media.%' RETURNING name, holder, until)
  INSERT INTO public.periodic_lease (name, holder, until) SELECT name, holder, until FROM moved ON CONFLICT (name) DO NOTHING;

  WITH moved AS (
    DELETE FROM catalog.audit_log WHERE action LIKE 'CATALOG\_%' RETURNING id, actor, action, target, details, created_at
  )
  INSERT INTO public.audit_log (id, actor, action, target, details, created_at)
  SELECT id, actor, action, target, details, created_at FROM moved ON CONFLICT (id) DO NOTHING;

  WITH moved AS (
    DELETE FROM catalog.outbox WHERE published_at IS NULL
    RETURNING id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason, seq
  )
  INSERT INTO public.outbox (id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason)
  SELECT id, aggregate, key, type, payload, traceparent, created_at, parked_at, parked_reason FROM moved ORDER BY seq
  ON CONFLICT (id) DO NOTHING;
END $$;
-- +goose StatementEnd
