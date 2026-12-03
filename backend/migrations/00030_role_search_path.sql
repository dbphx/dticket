-- +goose Up
-- search_path per service role. Behind a transaction pooler (PgBouncer) a DSN startup parameter is not reliably
-- kept, so each service's schema comes from its role's default; platform.NewPGPool verifies at start that
-- SHOW search_path matches what the pool expects. Roles are cluster-wide and may be absent: skipped then.
-- A pool on another schema than its role (commerce's inprocess rollback modes on the owner DSN) connects directly.
-- +goose StatementBegin
DO $$
DECLARE s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'] LOOP
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_' || s) THEN
      EXECUTE format('ALTER ROLE %I SET search_path = %I', 'svc_' || s, s);
    END IF;
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$
DECLARE s text;
BEGIN
  FOREACH s IN ARRAY ARRAY['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'] LOOP
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'svc_' || s) THEN
      EXECUTE format('ALTER ROLE %I RESET search_path', 'svc_' || s);
    END IF;
  END LOOP;
END $$;
-- +goose StatementEnd
