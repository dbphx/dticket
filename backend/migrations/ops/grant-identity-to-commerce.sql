-- Rollback grant for CUSTOMER_SOURCE=table (plan services-split Task 8, "Risks and rollback", Identity step):
-- commerce reads its buyer from identity's own customer table again (orders.TableSource reads
-- identity.customer). svc_commerce gets USAGE on schema identity and SELECT on identity.customer. With
-- IDENTITY_MODE=inprocess as well, the api runs identity itself and writes identity's tables: that needs the
-- owner role (the dev / compose DSN) or svc_identity's grants, which this script does not hand out.
-- Not run by any migration; run by hand as the owner (psql -f). Re-runnable. Revoke with
--   REVOKE SELECT ON identity.customer FROM svc_commerce; REVOKE USAGE ON SCHEMA identity FROM svc_commerce;
-- Locks: a GRANT only updates catalog rows (pg_class.relacl); no lock on the table's readers or writers.
DO $$
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA identity TO svc_commerce';
  IF to_regclass('identity.customer') IS NOT NULL THEN
    EXECUTE 'GRANT SELECT ON identity.customer TO svc_commerce';
  ELSE
    RAISE NOTICE 'identity.customer does not exist yet (migration 00022 not applied): skipped';
  END IF;
END $$;
