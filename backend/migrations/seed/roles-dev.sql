-- Dev / test only (cmd/migrate -seed with SVC_DB_PASSWORD set, testkit.ServiceURL): the listed roles may log
-- in, with the password the caller put in dticket.svc_password and the comma-separated role list in
-- dticket.svc_roles (set_config, same transaction). No password is written here; prod provisions the roles'
-- passwords separately. Idempotent.
DO $$
DECLARE
  r     text;
  pw    text := current_setting('dticket.svc_password', true);
  roles text := current_setting('dticket.svc_roles', true);
BEGIN
  IF coalesce(pw, '') = '' THEN
    RAISE EXCEPTION 'dticket.svc_password is not set';
  END IF;
  IF coalesce(roles, '') = '' THEN
    RAISE EXCEPTION 'dticket.svc_roles is not set';
  END IF;
  FOREACH r IN ARRAY string_to_array(roles, ',') LOOP
    EXECUTE format('ALTER ROLE %I LOGIN PASSWORD %L', r, pw);
  END LOOP;
END $$;
