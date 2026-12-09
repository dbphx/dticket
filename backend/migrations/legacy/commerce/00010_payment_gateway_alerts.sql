-- +goose Up
-- GO-API-127 review round 1: page once per gateway, not once per attempt.
--   * GATEWAY_API_DOWN: a gateway's merchant API (query / refund) failed 5 times in a row in one commerce process.
--   * GATEWAY_NO_WORKER: a gateway's jobs were handed back for 30 minutes because no running commerce has it.
--   At most one OPEN incident of each type per provider (payment_incident_gateway_open); the first success, or the
--   first capable worker, closes it.
-- handback_since (payment_attempt, refund): when a worker without the gateway first handed the job back; cleared
-- when a worker that has the gateway takes it.
--
-- Lock cost: goose runs this file in one transaction. Each ALTER takes ACCESS EXCLUSIVE on its table and keeps it
-- until the commit. ADD COLUMN without a default is a catalog change (no rewrite). The CHECK is added NOT VALID and
-- then validated: the scan of payment_incident (small) happens while that lock is held. The partial index is
-- tiny (no row has the new types yet). Run with the usual lock_timeout (cmd/migrate re-runs on 55P03).
ALTER TABLE commerce.payment_attempt ADD COLUMN IF NOT EXISTS handback_since timestamptz;
ALTER TABLE commerce.refund ADD COLUMN IF NOT EXISTS handback_since timestamptz;
ALTER TABLE commerce.payment_incident DROP CONSTRAINT IF EXISTS payment_incident_type_check;
ALTER TABLE commerce.payment_incident ADD CONSTRAINT payment_incident_type_check CHECK (type IN (
  'LATE_PAYMENT_NO_INVENTORY','DUPLICATE_PAYMENT','AMOUNT_MISMATCH','SIGNATURE_FAILURE_BURST','RECON_DIFF',
  'REFUND_FAILED','REFUND_STALLED','PAYMENT_UNCONFIRMED','GATEWAY_API_DOWN','GATEWAY_NO_WORKER')) NOT VALID;
ALTER TABLE commerce.payment_incident VALIDATE CONSTRAINT payment_incident_type_check;
CREATE UNIQUE INDEX IF NOT EXISTS payment_incident_gateway_open ON commerce.payment_incident (type, (details->>'provider'))
  WHERE status = 'OPEN' AND type IN ('GATEWAY_API_DOWN', 'GATEWAY_NO_WORKER');

-- +goose Down
-- Rows of the new types are kept (staff history): the old CHECK comes back NOT VALID, so it binds new rows only.
DROP INDEX IF EXISTS commerce.payment_incident_gateway_open;
ALTER TABLE commerce.payment_incident DROP CONSTRAINT IF EXISTS payment_incident_type_check;
ALTER TABLE commerce.payment_incident ADD CONSTRAINT payment_incident_type_check CHECK (type IN (
  'LATE_PAYMENT_NO_INVENTORY','DUPLICATE_PAYMENT','AMOUNT_MISMATCH','SIGNATURE_FAILURE_BURST','RECON_DIFF',
  'REFUND_FAILED','REFUND_STALLED','PAYMENT_UNCONFIRMED')) NOT VALID;
ALTER TABLE commerce.refund DROP COLUMN IF EXISTS handback_since;
ALTER TABLE commerce.payment_attempt DROP COLUMN IF EXISTS handback_since;
