-- +goose NO TRANSACTION
-- +goose Up
-- GO-API-129: the sales reconciliation report (GET /v1/admin/sales*, internal/commerce/commercehttp/sales.go).
-- Additive only: two indexes for its search box (q = the buyer's e-mail or phone, an exact match). The rest of
-- the report reads existing indexes: orders_paid_at, orders_event_status / orders_show_status, orders_code_key,
-- pa_provider_txn_uq, pa_provider_ref_uq, order_item_order.
--
-- orders is a big, hot table: both are built CONCURRENTLY, so orders keep being written while they build. The
-- file runs WITHOUT a transaction: every step is its own idempotent statement (cmd/migrate re-runs the file on
-- 55P03). A concurrent build that fails leaves an INVALID index: the DO block drops it so the next run rebuilds
-- it (the convention of 00007 / 00011).
--
-- Deploy order: either way. Without the indexes the report's q filter still answers, by a scan under its 10 s
-- statement timeout.

-- +goose StatementBegin
DO $$
DECLARE
  ix text;
BEGIN
  SET LOCAL lock_timeout = '2s';
  FOR ix IN SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'commerce' AND c.relname IN ('orders_buyer_email', 'orders_buyer_phone') AND NOT i.indisvalid LOOP
    EXECUTE format('DROP INDEX commerce.%I', ix);
  END LOOP;
END $$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_buyer_email ON commerce.orders (lower(buyer_email)) WHERE buyer_email IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_buyer_phone ON commerce.orders (buyer_phone) WHERE buyer_phone IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS commerce.orders_buyer_phone;
DROP INDEX CONCURRENTLY IF EXISTS commerce.orders_buyer_email;
