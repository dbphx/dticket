-- +goose NO TRANSACTION
-- +goose Up
-- Identity extraction (plan services-split Task 8): customer, session and otp_challenge move to the identity
-- schema (cmd/identity, role svc_identity, search_path=identity), together with the citext extension their
-- columns use. The cross-schema foreign keys to customer go (orders.customer_id, risk_flag.customer_id):
-- commerce knows buyers through commerce.customer_proj and identity's gRPC, never through identity's table.
-- otp_challenge.customer_id → customer stays (both move). A partial index serves ListLockedCustomers. The
-- identity chain's 00002 (run after this chain) copies the block history into identity.audit_log and
-- backfills the customer state events.
--
-- Lock cost (same discipline as 00019 / 00020). The file runs WITHOUT a transaction; each step is its own
-- short transaction under lock_timeout 2 s and is idempotent (cmd/migrate re-runs the migration on 55P03).
--   * DROP CONSTRAINT orders_customer_id_fkey removes its triggers on customer too: ACCESS EXCLUSIVE on orders
--     and customer for an instant. orders is locked explicitly first (a hold transaction writes orders, then
--     its FK check share-locks the customer row). One FK, one step.
--   * DROP CONSTRAINT risk_flag_customer_id_fkey: risk_flag locked first (the old block from a risk flag
--     locked the flag, then the customer). One FK, one step.
--   * ALTER EXTENSION citext SET SCHEMA identity: catalog rows only (the type, its functions, operators and
--     casts keep their OIDs, so the columns, indexes and plans are untouched); citext is only identity's.
--   * SET SCHEMA per table: a catalog update, ACCESS EXCLUSIVE on that table only, for an instant.
--   * The index is built CONCURRENTLY (an INVALID one left by a failed run is dropped first).
-- An api still running the old code (rolling deploy) then fails its identity statements (OTP, refresh, /v1/me,
-- the block): run the deploy as identity first, then the api with IDENTITY_MODE=remote.
--
-- search_path: the dev owner role keeps public first (00018). Nothing of the api or the queue reads these
-- tables unqualified any more: identity has its own role and schema (the api's IDENTITY_MODE=inprocess
-- rollback uses a pool with search_path=identity), the blocklist's TableSource and the CUSTOMER_SOURCE=table
-- rollback name identity.customer. An unqualified customer in a psql session still resolves (public has none
-- left; identity is on the role's path), so identity does not move in front of public.

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  -- a re-run (the FK is gone) takes no lock on orders
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_customer_id_fkey' AND conrelid = to_regclass('public.orders')) THEN
    LOCK TABLE public.orders IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders DROP CONSTRAINT orders_customer_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'risk_flag_customer_id_fkey' AND conrelid = to_regclass('public.risk_flag')) THEN
    LOCK TABLE public.risk_flag IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.risk_flag DROP CONSTRAINT risk_flag_customer_id_fkey;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'citext' AND n.nspname <> 'identity') THEN
    ALTER EXTENSION citext SET SCHEMA identity;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.customer SET SCHEMA identity;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.session SET SCHEMA identity;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS public.otp_challenge SET SCHEMA identity;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'identity' AND c.relname = 'customer_locked_idx' AND NOT i.indisvalid) THEN
    DROP INDEX identity.customer_locked_idx;
  END IF;
END $$;
-- +goose StatementEnd
-- ListLockedCustomers (paged by id) and every process's locked-set refresh (every 2 s).
CREATE INDEX CONCURRENTLY IF NOT EXISTS customer_locked_idx ON identity.customer (id) WHERE status = 'locked';

-- DML for the service role (the moved tables do not get the schema's default privileges).
GRANT SELECT, INSERT, UPDATE, DELETE ON identity.customer, identity.session, identity.otp_challenge TO svc_identity;

-- +goose Down
-- Never drops data: the three tables go back to public with their rows (and citext with them), the foreign
-- keys come back NOT VALID (no scan under the lock; orders / risk flags of a customer created meanwhile keep
-- working). Same lock discipline as Up: each step its own short transaction under lock_timeout 2 s.
DROP INDEX IF EXISTS identity.customer_locked_idx;
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS identity.otp_challenge SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS identity.session SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  ALTER TABLE IF EXISTS identity.customer SET SCHEMA public;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'citext' AND n.nspname = 'identity') THEN
    ALTER EXTENSION citext SET SCHEMA public;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.customer') IS NOT NULL THEN
    REVOKE ALL ON public.customer, public.session, public.otp_challenge FROM svc_identity;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.customer') IS NOT NULL AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'orders_customer_id_fkey') THEN
    LOCK TABLE public.orders IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.orders ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customer(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF to_regclass('public.customer') IS NOT NULL AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'risk_flag_customer_id_fkey') THEN
    LOCK TABLE public.risk_flag IN ACCESS EXCLUSIVE MODE;
    ALTER TABLE public.risk_flag ADD CONSTRAINT risk_flag_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES public.customer(id) NOT VALID;
  END IF;
END $$;
-- +goose StatementEnd
