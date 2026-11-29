-- Dev / test only (cmd/migrate -seed with SVC_DB_PASSWORD set, testkit.ServiceURL): every service role may
-- log in, with the password the caller put in dticket.svc_password (set_config, same transaction). No
-- password is written here; prod provisions the roles' passwords separately. Idempotent.
DO $$
DECLARE
  r  text;
  pw text := current_setting('dticket.svc_password', true);
BEGIN
  IF coalesce(pw, '') = '' THEN
    RAISE EXCEPTION 'dticket.svc_password is not set';
  END IF;
  FOREACH r IN ARRAY ARRAY['svc_identity', 'svc_catalog', 'svc_commerce', 'svc_waitingroom', 'svc_ticketing', 'svc_notification'] LOOP
    EXECUTE format('ALTER ROLE %I LOGIN PASSWORD %L', r, pw);
  END LOOP;
END $$;
