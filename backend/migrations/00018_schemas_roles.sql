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
-- search_path of the dev owner role (e2e psql, tools/*): public FIRST, then the service schemas. public
-- still holds the live outbox, inbox, job, periodic_lease and audit_log, and every service schema now has an
-- empty table of the same name: with public first, a session without an explicit path (psql, a script)
-- keeps reading the live rows. The task that moves a service's tables out of public moves that schema in
-- front of public here (ALTER ROLE dticket SET search_path …) in its own migration. e2e and tools qualify
-- those names anyway (public.outbox). The apps are not affected: their DSN (or NewPGPool's default) sets
-- search_path, which wins over the role default.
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
    -- CREATE on its own schema is intended (plan: "USAGE, CREATE on its own schema"): a service may create
    -- its own temporary work tables there; nothing else of the schema can be dropped by it (owner: dticket).
    EXECUTE format('GRANT USAGE, CREATE ON SCHEMA %I TO %I', s, 'svc_' || s);
    -- Tables and sequences created in the schema from now on. Without FOR ROLE, ALTER DEFAULT PRIVILEGES
    -- covers only objects created by the role running it, i.e. the migration owner; a table a svc_* role
    -- creates itself is its own and needs no grant.
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %I', s, 'svc_' || s);
    EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT USAGE, SELECT, UPDATE ON SEQUENCES TO %I', s, 'svc_' || s);
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket SET search_path = public, commerce, catalog, identity, waitingroom, ticketing, notification;
  END IF;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Never drops data. Refused (nothing changes: one transaction) while a schema's chain has a migration past
-- 00001_init applied (roll it back first: cmd/migrate -down-service=<schema>, i.e. migrations.DownService)
-- or while any table of the six schemas has a row. Otherwise it drops only what 00018 and the per-schema
-- 00001_init created (init tables, outbox_seq, the schema's goose table, default privileges), then the
-- schema itself RESTRICT, so anything else left in it fails the rollback instead of being dropped. A later
-- UpAll rebuilds the same state. The roles stay: they are cluster-wide and another database may use them.
-- +goose StatementBegin
DO $$
DECLARE
  schemas text[] := ARRAY['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'];
  s       text;
  v       bigint;
  r       record;
  has     boolean;
BEGIN
  FOREACH s IN ARRAY schemas LOOP
    IF to_regclass(s || '.goose_db_version') IS NOT NULL THEN
      EXECUTE format('SELECT coalesce(max(version_id), 0) FROM %I.goose_db_version WHERE is_applied', s) INTO v;
      IF v > 1 THEN
        RAISE EXCEPTION 'schema % has migration % applied: roll it back first (cmd/migrate -down-service=%)', s, v, s;
      END IF;
    END IF;
  END LOOP;
  FOR r IN SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
      WHERE n.nspname = ANY (schemas) AND c.relkind IN ('r', 'p', 'm') AND c.relname <> 'goose_db_version'
      ORDER BY 1, 2 LOOP
    EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I.%I)', r.nspname, r.relname) INTO has;
    IF has THEN
      RAISE EXCEPTION '%.% has rows: refusing to drop schema %', r.nspname, r.relname, r.nspname;
    END IF;
  END LOOP;
  FOREACH s IN ARRAY schemas LOOP
    IF EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = s) THEN
      EXECUTE format('DROP TABLE IF EXISTS %1$I.audit_log, %1$I.periodic_lease, %1$I.job, %1$I.inbox, %1$I.outbox, %1$I.goose_db_version', s);
      EXECUTE format('DROP SEQUENCE IF EXISTS %I.outbox_seq', s);
      EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I REVOKE ALL ON TABLES FROM %I', s, 'svc_' || s);
      EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I REVOKE ALL ON SEQUENCES FROM %I', s, 'svc_' || s);
      EXECUTE format('REVOKE ALL ON SCHEMA %I FROM %I', s, 'svc_' || s);
      EXECUTE format('DROP SCHEMA %I RESTRICT', s);
    END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'dticket') THEN
    ALTER ROLE dticket RESET search_path;
  END IF;
END $$;
-- +goose StatementEnd
