-- +goose Up
-- GO-API-127 P3 (VNPay sandbox report B4): refund.execute counts the gateway failures in a row of a refund (a
-- failed refund call, or a failed query before calling again). They set its back-off (1, 2, 4, … minutes, at
-- most 1 hour) and open REFUND_STALLED at 7 (review round 1: the 7th failure is ~63 min after the first); the
-- retries go on. A gateway answer resets the count to 0.
-- A constant default: no table rewrite, an instant catalog change.
ALTER TABLE commerce.refund ADD COLUMN IF NOT EXISTS gateway_errors integer NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE commerce.refund DROP COLUMN IF EXISTS gateway_errors;
