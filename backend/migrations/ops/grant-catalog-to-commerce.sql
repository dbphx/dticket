-- Rollback grant for SALE_STATE_SOURCE=catalog (plan services-split, "Risks and rollback", Catalog step):
-- commerce reads the sale state from catalog's own tables again (catalog.SaleFromCatalog: the hold lock, the
-- order's show / event and ticket type names, the guard's show → event lookup, the payment's show start).
-- svc_commerce gets USAGE on schema catalog, SELECT on catalog.event, catalog.show and catalog.ticket_type (the
-- definitions, catalog_ticket_type_def before migration 00026), and UPDATE on the id column of catalog.event and
-- catalog.show: the hold takes those rows FOR SHARE, and a row lock needs UPDATE on at least one column. No other
-- column is writable, and nothing of commerce writes catalog's rows. Each grant only once its table exists in
-- schema catalog (the tables move there in migration 00026). Not run by any migration; run by hand as the owner.
-- Re-runnable. Checked by migrations TestGrantCatalogToCommerceRollback. Revoke with
--   REVOKE SELECT, UPDATE ON catalog.event, catalog.show FROM svc_commerce; REVOKE SELECT ON catalog.ticket_type FROM svc_commerce;
--   REVOKE USAGE ON SCHEMA catalog FROM svc_commerce;
-- Locks: a GRANT only updates catalog rows (pg_class.relacl, pg_attribute.attacl); no lock on the tables'
-- readers or writers.
DO $$
DECLARE
  t text;
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA catalog TO svc_commerce';
  FOREACH t IN ARRAY ARRAY['catalog.event', 'catalog.show', 'catalog.ticket_type'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_commerce', t);
      IF t <> 'catalog.ticket_type' THEN
        EXECUTE format('GRANT UPDATE (id) ON %s TO svc_commerce', t);
      END IF;
    ELSE
      RAISE NOTICE '% does not exist yet: skipped', t;
    END IF;
  END LOOP;
END $$;
