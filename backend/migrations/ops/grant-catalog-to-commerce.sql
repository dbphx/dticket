-- Rollback grant for SALE_STATE_SOURCE=catalog (plan services-split, "Risks and rollback", Catalog step):
-- commerce reads the sale state from catalog's own tables again. svc_commerce gets USAGE on schema catalog
-- and SELECT on catalog.event and catalog.show (each only once it exists there: the tables move to catalog in
-- the catalog extraction). Not run by any migration; run by hand as the owner. Re-runnable. Revoke with
--   REVOKE SELECT ON catalog.event, catalog.show FROM svc_commerce; REVOKE USAGE ON SCHEMA catalog FROM svc_commerce;
-- Locks: a GRANT only updates catalog rows (pg_class.relacl); no lock on the tables' readers or writers.
DO $$
DECLARE
  t text;
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA catalog TO svc_commerce';
  FOREACH t IN ARRAY ARRAY['catalog.event', 'catalog.show'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_commerce', t);
    ELSE
      RAISE NOTICE '% does not exist yet: skipped', t;
    END IF;
  END LOOP;
END $$;
