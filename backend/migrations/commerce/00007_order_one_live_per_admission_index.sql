-- +goose NO TRANSACTION
-- +goose Up
-- GO-API-124 (review round 1): the unique index of 00006, built CONCURRENTLY so orders keep being written while it
-- builds. Each step is its own idempotent statement (cmd/migrate retries the file on 55P03):
--   1. mark again the duplicates created since 00006 ran (between the two files orders were still taken without
--      the index; the earliest live order of a jti keeps it, see 00006);
--   2. drop an INVALID leftover of a failed concurrent build (an invalid index serves no query: dropping it is
--      instant, under lock_timeout 2 s);
--   3. build the index; IF NOT EXISTS makes it a no-op where the first layout of 00006 already built it (dev DB).
-- A duplicate created during the concurrent build fails it (23505, index left INVALID): run migrate again.
UPDATE commerce.orders o SET admission_dup = true
  FROM (SELECT id, row_number() OVER (PARTITION BY admission_jti ORDER BY created_at, id) AS rn
          FROM commerce.orders
         WHERE admission_jti IS NOT NULL AND status NOT IN ('EXPIRED', 'CANCELLED') AND NOT admission_dup) d
 WHERE o.id = d.id AND d.rn > 1;

-- +goose StatementBegin
DO $$
BEGIN
  SET LOCAL lock_timeout = '2s';
  IF EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'commerce' AND c.relname = 'orders_one_live_per_admission' AND NOT i.indisvalid) THEN
    DROP INDEX commerce.orders_one_live_per_admission;
  END IF;
END $$;
-- +goose StatementEnd

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS orders_one_live_per_admission ON commerce.orders (admission_jti)
  WHERE admission_jti IS NOT NULL AND status NOT IN ('EXPIRED', 'CANCELLED') AND NOT admission_dup;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS commerce.orders_one_live_per_admission;
