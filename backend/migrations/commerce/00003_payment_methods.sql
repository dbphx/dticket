-- +goose Up
-- The production gateways of payment_method_config (legacy public/00005_checkout.sql), zero fees until configured;
-- PAYMENT_METHODS still decides which are offered (MOCK is dev-only: seed/commerce.sql). The baseline is
-- schema-only (pg_dump --schema-only), so these reference rows are carried here. ON CONFLICT DO NOTHING keeps
-- rows an operator already configured (fees, label, enabled).
INSERT INTO commerce.payment_method_config (method, provider, enabled, fee_bps, fee_fixed, label, sort_order) VALUES
  ('VNPAY', 'VNPAY', true, 0, 0, 'VNPay', 1),
  ('MOMO',  'MOMO',  true, 0, 0, 'Ví MoMo', 2)
ON CONFLICT DO NOTHING;

-- +goose Down
-- No-op: the rows may have been configured since (fees, enabled) and referenced by payment attempts; data is
-- never removed by a rollback.
SELECT 1;
