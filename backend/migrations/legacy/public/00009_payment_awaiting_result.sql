-- +goose Up
-- Attempts the gateway may still report a result for (payments.Attempt.awaitsResult): CREATED / PENDING, and
-- EXPIRED by the hold expiry with no final gateway result recorded. The daily QUERY_SWEEP (D-1 / D-2) and R2
-- read them by created_at; EXPIRED attempts pile up, so the sweep must not scan them all.
CREATE INDEX pa_awaiting_result ON payment_attempt (created_at)
  WHERE status IN ('CREATED','PENDING') OR (status = 'EXPIRED' AND result_source IS NULL);

-- +goose Down
DROP INDEX IF EXISTS pa_awaiting_result;
