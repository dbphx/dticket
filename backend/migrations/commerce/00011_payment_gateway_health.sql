-- +goose NO TRANSACTION
-- +goose Up
-- GO-API-127 review round 2. Additive only.
--
-- 1. payment_gateway_health: the gateway calls of every commerce pod, counted per provider and per minute (DB
--    time), so GATEWAY_API_DOWN is decided from all pods together (one pod alone may see too few failures; one
--    pod's success must not close it while the others fail). Each call adds 1 to a row picked at random among 8
--    shards of the minute: no single hot row. Rows older than 1 hour are deleted by payments.gateway_alerts.
-- 2. payment_incident_refund_stalled_open: at most one OPEN REFUND_STALLED per refund, so two workers racing
--    cannot both insert it. Existing duplicates (none on the dev DB on 2026-12-04) are settled first: the oldest
--    OPEN one stays, the others are marked RESOLVED as duplicates (nothing is deleted).
-- 3. Indexes for "is anything of this gateway still handed back?" (GATEWAY_NO_WORKER closing check). The one on
--    payment_attempt (a big table) is built CONCURRENTLY, so payments keep being written while it builds.
--
-- The file runs WITHOUT a transaction: every step is its own idempotent statement (cmd/migrate re-runs the file
-- on 55P03). A concurrent build that fails leaves an INVALID index: step 3a drops it so the next run rebuilds it.
--
-- Deploy order: run migrations before rolling out the new commerce image (the code writes to
-- payment_gateway_health and relies on the indexes).
CREATE TABLE IF NOT EXISTS commerce.payment_gateway_health (
  provider  text        NOT NULL,
  bucket    timestamptz NOT NULL, -- date_trunc('minute', now())
  shard     smallint    NOT NULL,
  failures  integer     NOT NULL DEFAULT 0,
  successes integer     NOT NULL DEFAULT 0,
  PRIMARY KEY (provider, bucket, shard)
);

UPDATE commerce.payment_incident i
   SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
       details = i.details || jsonb_build_object('resolution', jsonb_build_object('reason', 'duplicate', 'resolvedBy', 'migration 00011'))
  FROM (SELECT id, row_number() OVER (PARTITION BY details->>'refundId' ORDER BY created_at, id) AS rn
          FROM commerce.payment_incident WHERE type = 'REFUND_STALLED' AND status = 'OPEN') d
 WHERE i.id = d.id AND d.rn > 1;

CREATE UNIQUE INDEX IF NOT EXISTS payment_incident_refund_stalled_open ON commerce.payment_incident ((details->>'refundId'))
  WHERE type = 'REFUND_STALLED' AND status = 'OPEN';

CREATE INDEX IF NOT EXISTS refund_handed_back ON commerce.refund (payment_attempt_id) WHERE handback_since IS NOT NULL;

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'commerce' AND c.relname = 'pa_handed_back' AND NOT i.indisvalid) THEN
    DROP INDEX commerce.pa_handed_back;
  END IF;
END $$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS pa_handed_back ON commerce.payment_attempt (provider) WHERE handback_since IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS commerce.pa_handed_back;
DROP INDEX IF EXISTS commerce.refund_handed_back;
DROP INDEX IF EXISTS commerce.payment_incident_refund_stalled_open;
DROP TABLE IF EXISTS commerce.payment_gateway_health;
