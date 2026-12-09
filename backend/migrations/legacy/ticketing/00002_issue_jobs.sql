-- +goose Up
-- The pending tickets.issue jobs of the legacy job table move to ticketing.job (plan services-split Task 5;
-- this chain runs after the legacy one, whose 00019 moved ticket, and after 00001_init created ticketing.job).
-- Runs as the owner. Attempts, error and run time are kept; the dedupe key moves with the row, so the
-- consumer's or the in-process enqueue of the same order is a no-op. A moved job whose order ticketing has
-- no snapshot of waits (retried) until the api's legacy adoption builds it from the order's rows.
-- A job that a running old api holds (locked_until in the future) moves too: its finish update then matches
-- no row, and the ticketing runner issues the order (ON CONFLICT on order_item_id: no duplicate).
-- Locks: row locks on the moved job rows only.
WITH moved AS (
  DELETE FROM public.job WHERE queue = 'tickets.issue' AND done_at IS NULL
  RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error
)
INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error)
SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error FROM moved
ON CONFLICT (dedupe_key) DO NOTHING;

-- +goose Down
WITH moved AS (
  DELETE FROM ticketing.job WHERE queue = 'tickets.issue' AND done_at IS NULL
  RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error
)
INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error)
SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error FROM moved
ON CONFLICT (dedupe_key) DO NOTHING;
