-- +goose Up
-- One schema and one role per service (plan services-split, Global Constraints "Schemas, roles,
-- migrations"). No table moves here: public keeps every legacy table, and the running processes keep
-- connecting as the owner with search_path=public (platform.NewPGPool pins it when the DSN names none).
-- Each schema's own outbox/inbox/job/periodic_lease/audit_log come from migrations/<schema>/00001_init.sql
-- (goose table <schema>.goose_db_version), run by migrations.UpAll after this chain.
--
-- Roles are cluster-wide, so they are created only if absent (another database of the cluster, a re-run).
-- They are NOLOGIN groups here: the dev seed (seed/roles-dev.sql) gives them LOGIN with a password from the
-- environment; prod provisions passwords separately. The migration user needs CREATEROLE (or superuser).
--
-- Grants: svc_<schema> gets USAGE, CREATE on its schema and DML on the tables (and sequences) the owner
-- creates there (default privileges, plus explicit grants in each 00001_init). Nothing on public and nothing
-- on another schema: the transitional grants of the plan are given by the task that needs them.
--
-- Lock cost: catalog rows only (pg_namespace, pg_authid, pg_default_acl, pg_db_role_setting). No user table
-- is touched, so no lock is taken on any hot table; the whole file is one short transaction.
--
-- search_path of the dev owner role (e2e psql, tools/*): new sessions of dticket see the service schemas
-- first. Tables whose names repeat across schemas (outbox, inbox, job, periodic_lease, audit_log) must be
-- schema-qualified there (public.outbox until the owner of the rows is extracted). The apps are not affected:
-- their DSN (or NewPGPool's default) sets search_path, which wins over the role default.
CREATE SCHEMA IF NOT EXISTS identity;
CREATE SCHEMA IF NOT EXISTS catalog;
CREATE SCHEMA IF NOT EXISTS commerce;
CREATE SCHEMA IF NOT EXISTS waitingroom;
CREATE SCHEMA IF NOT EXISTS ticketing;
CREATE SCHEMA IF NOT EXISTS notification;

-- +goose StatementBegin
DO $$
DECLARE
  s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_' || s) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', 'svc_' || s);
    END IF;
    EXECUTE format('REVOKE ALL ON SCHEMA %I FROM PUBLIC', s);
    EXECUTE format('GRANT USAGE, CREATE ON SCHEMA %I TO %I', s, 'svc_' || s);
    -- tables and sequences the migration user creates in the schema from now on
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %I', s, 'svc_' || s);
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO %I', s, 'svc_' || s);
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket SET search_path = commerce, catalog, identity, waitingroom, ticketing, notification, public;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Dev only: drops the six schemas with everything in them (their goose tables too). The roles stay: they
-- are cluster-wide and another database may use them.
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket RESET search_path;
  END IF;
END $$;
-- +goose StatementEnd
DROP SCHEMA IF EXISTS identity, catalog, commerce, waitingroom, ticketing, notification CASCADE;
