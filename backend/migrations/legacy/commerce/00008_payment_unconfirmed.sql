-- +goose Up
-- GO-API-127 P1 (VNPay sandbox report B2): a payment attempt that still has no final gateway result 30 minutes
-- (PAYMENT_UNCONFIRMED_AFTER) after its hold expired opens a PAYMENT_UNCONFIRMED incident, so staff see a lost
-- IPN the same day instead of R2 after 72 h. At most one per attempt (payment_incident_unconfirmed_once: the
-- sweep inserts ON CONFLICT DO NOTHING); Apply closes it (status RESOLVED) when the result finally arrives.
--
-- Lock cost: goose runs this file in one transaction. The DROP / ADD CONSTRAINT take ACCESS EXCLUSIVE on
-- payment_incident and keep it until the commit, so the VALIDATE scan also runs under that lock (VALIDATE alone
-- would only need SHARE UPDATE EXCLUSIVE). payment_incident is small (one row per incident), so the lock is short;
-- the partial index is tiny (no row has the new type yet).
ALTER TABLE commerce.payment_incident DROP CONSTRAINT IF EXISTS payment_incident_type_check;
ALTER TABLE commerce.payment_incident ADD CONSTRAINT payment_incident_type_check CHECK (type IN (
  'LATE_PAYMENT_NO_INVENTORY','DUPLICATE_PAYMENT','AMOUNT_MISMATCH','SIGNATURE_FAILURE_BURST','RECON_DIFF',
  'REFUND_FAILED','REFUND_STALLED','PAYMENT_UNCONFIRMED')) NOT VALID;
ALTER TABLE commerce.payment_incident VALIDATE CONSTRAINT payment_incident_type_check;
CREATE UNIQUE INDEX IF NOT EXISTS payment_incident_unconfirmed_once ON commerce.payment_incident (attempt_id)
  WHERE type = 'PAYMENT_UNCONFIRMED';

-- +goose Down
-- PAYMENT_UNCONFIRMED rows are kept (staff history): the old CHECK comes back NOT VALID, so it binds new rows only.
DROP INDEX IF EXISTS commerce.payment_incident_unconfirmed_once;
ALTER TABLE commerce.payment_incident DROP CONSTRAINT IF EXISTS payment_incident_type_check;
ALTER TABLE commerce.payment_incident ADD CONSTRAINT payment_incident_type_check CHECK (type IN (
  'LATE_PAYMENT_NO_INVENTORY','DUPLICATE_PAYMENT','AMOUNT_MISMATCH','SIGNATURE_FAILURE_BURST','RECON_DIFF',
  'REFUND_FAILED','REFUND_STALLED')) NOT VALID;
