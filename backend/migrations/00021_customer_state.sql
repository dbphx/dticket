-- +goose NO TRANSACTION
-- +goose Up
-- Customer state events and the commerce customer projection (plan services-split Task 7).
--
-- customer.state_version grows by one with every write of a customer row (identity.EmitState, in the write's
-- transaction, after its row lock): it is the version of the identity.customer.state event written to the
-- outbox in that transaction and the cv claim of the access tokens minted afterwards. Existing rows start at
-- 1, the version that cmd/identity -backfill-customer-state publishes for them.
--
-- commerce.customer_proj is commerce's copy of what the buy path reads of a buyer (POST /v1/me/orders: may it
-- order, and the order's buyer snapshot), applied by the consumer group commerce.customer-projection
-- (version guard: a row only moves to a higher version) and, on a miss or a row older than the token's cv, by
-- the ProfileService.GetBuyerProfile fallback. Empty strings of the event are stored as NULL. Until commerce
-- has its own role in use (Task 12) the monolith's owner role writes it.
--
-- Lock cost. The file runs WITHOUT a transaction; each step is its own short transaction under
-- lock_timeout 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * ADD COLUMN ... NOT NULL DEFAULT 1: a constant default is catalog only (no rewrite), ACCESS EXCLUSIVE on
--     customer for an instant.
--   * CREATE TABLE in commerce: a new, empty table, no lock on an existing one.

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE public.customer ADD COLUMN IF NOT EXISTS state_version bigint NOT NULL DEFAULT 1;
END $$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS commerce.customer_proj (
  customer_id    uuid PRIMARY KEY,
  status         text NOT NULL,
  phone_verified boolean NOT NULL,
  full_name      text,
  email          text,
  phone          text,
  version        bigint NOT NULL,
  applied_at     timestamptz NOT NULL DEFAULT now()
);

-- DML for the service role (also covered by the schema's default privileges; explicit, re-runnable).
GRANT SELECT, INSERT, UPDATE, DELETE ON commerce.customer_proj TO svc_commerce;

-- +goose Down
-- The projection is rebuilt from the compacted topic (or the backfill), so it goes with its rows; the version
-- column goes too. Re-applying Up later restarts every customer at 1 while the compacted topic still holds
-- the higher versions published before: the projection's version guard would then ignore the new events.
-- Before re-applying, delete dticket.identity.customer-state.v1 and recreate it (cmd/kafkatopics), then run
-- cmd/identity -backfill-customer-state.
DROP TABLE IF EXISTS commerce.customer_proj;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE public.customer DROP COLUMN IF EXISTS state_version;
END $$;
-- +goose StatementEnd
