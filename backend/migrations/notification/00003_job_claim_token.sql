-- +goose Up
-- GO-API-145: the job runner fences a claimed job's finish on claim_token, a fresh uuid set at every claim (internal/jobs).
-- The attempts counter was the fence, but ErrRetryAt gives the attempt back (attempts - 1): a stale owner whose
-- lease ran out could then match its successor's claim and mark done a job the successor had just rescheduled.
-- NULL on rows never claimed since this release; a NULL never matches the fence (the runner always passes one).
--
-- Locks: goose runs this in one transaction (SET LOCAL ends with it). ADD COLUMN without a default is a catalog
-- change (no rewrite), but takes ACCESS EXCLUSIVE on the job table, which every runner polls: give up after 5 s
-- rather than queue the runners behind it, and let the deploy retry (cmd/migrate re-runs on 55P03).
SET LOCAL lock_timeout = '5s';
ALTER TABLE notification.job ADD COLUMN IF NOT EXISTS claim_token uuid;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE notification.job DROP COLUMN IF EXISTS claim_token;
