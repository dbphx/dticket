-- +goose Up
-- The pending email.send jobs of the legacy job table move to notification.job (plan services-split Task 6;
-- this chain runs after the legacy one, whose 00020 moved email_message, and after 00001_init created
-- notification.job). Runs as the owner. Attempts, error and run time are kept; the dedupe key moves with the
-- row, and so does its lease: a job that a running old api holds (locked_until in the future) is not picked up
-- by the notification runner before that send's lease has run out, so the in-flight send is not doubled. Its
-- finish update then matches no job row; email.send is idempotent on the message (only a QUEUED message is
-- sent, the finishing updates are conditional on QUEUED).
-- Locks: row locks on the moved job rows only.
-- A legacy job whose dedupe key notification.job already holds (the new path queued the same send) is
-- dropped with a NOTICE naming how many.
-- +goose StatementBegin
DO $$
DECLARE
  n_moved int;
  n_kept  int;
BEGIN
  WITH moved AS (
    DELETE FROM public.job WHERE queue = 'email.send' AND done_at IS NULL
    RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
  ), ins AS (
    INSERT INTO notification.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
    SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
    ON CONFLICT (dedupe_key) DO NOTHING
    RETURNING 1
  )
  SELECT (SELECT count(*) FROM moved), (SELECT count(*) FROM ins) INTO n_moved, n_kept;
  IF n_moved > n_kept THEN
    RAISE NOTICE 'email.send: % pending legacy job(s) dropped, notification.job already holds their dedupe key', n_moved - n_kept;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
WITH moved AS (
  DELETE FROM notification.job WHERE queue = 'email.send' AND done_at IS NULL
  RETURNING queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until
)
INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until)
SELECT queue, dedupe_key, payload, run_at, attempts, max_attempts, last_error, locked_until FROM moved
ON CONFLICT (dedupe_key) DO NOTHING;
