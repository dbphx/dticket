-- Rollback / dev escape hatch (plan services-split, "Risks and rollback"): restores the monolith's reach to
-- every service role, i.e. USAGE on every service schema and public, and DML on every table and sequence in
-- them. Not run by any migration: an operator runs it by hand, as the owner, when a role or grant mistake
-- blocks a process (psql "$DATABASE_URL" -f backend/migrations/ops/grant-all-dev.sql). Re-runnable.
-- It undoes the isolation that TestServiceRolesIsolated asserts; re-tighten by re-running the migrations'
-- grants (or REVOKE … FROM svc_*) once the cause is fixed.
-- Locks: a GRANT on a table only updates its pg_class.relacl row (catalog row lock); it does not wait for
-- or block readers and writers of the table.
DO $$
DECLARE
  r text;
  s text;
BEGIN
  FOREACH r IN ARRAY ARRAY['svc_identity', 'svc_catalog', 'svc_commerce', 'svc_waitingroom', 'svc_ticketing', 'svc_notification'] LOOP
    FOREACH s IN ARRAY ARRAY['public', 'identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'] LOOP
      IF EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = s) THEN
        EXECUTE format('GRANT USAGE ON SCHEMA %I TO %I', s, r);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO %I', s, r);
        EXECUTE format('GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA %I TO %I', s, r);
      END IF;
    END LOOP;
  END LOOP;
END $$;
