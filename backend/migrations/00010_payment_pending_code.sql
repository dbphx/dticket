-- +goose Up
-- The gateway's code of the last "pending" answer for an attempt still awaiting its result (Apply's pending
-- branch writes it with last_queried_at; result_source stays NULL). R2 exempts an EXPIRED attempt answered
-- after its expiry only when this code means nothing was paid (payments.notPaidPendingKeys: VNPay 91 / 01,
-- MoMo 1000 / 42); any other code (money debited or in flight, unknown) keeps being reported after 72 h.
ALTER TABLE payment_attempt ADD COLUMN pending_code text;

-- +goose Down
ALTER TABLE payment_attempt DROP COLUMN IF EXISTS pending_code;
