-- Rollback grant for GUARD_QUEUE_SOURCE=wrpg (plan services-split, "Risks and rollback", Task 14): commerce's
-- guard reads the waiting room's own tables again instead of its projection commerce.wr_queue / wr_revocation
-- (guard.NewQueueDirectory "wrpg": Resolve's event queue session, the live session the Redis-down state
-- fallback names, the revoked customers and admissions of the Redis-down revocation fallback, #24). svc_commerce
-- gets USAGE on schema waitingroom and SELECT on waitingroom.waiting_room_session, waiting_room_revocation and
-- waiting_room_admission, nothing writable. Each grant only once its table exists in schema waitingroom (the
-- tables move there in migration 00029). Not run by any migration; run by hand as the owner. Re-runnable.
-- Checked by migrations TestGrantWRToCommerceRollback. Revoke with
--   REVOKE SELECT ON waitingroom.waiting_room_session, waitingroom.waiting_room_revocation,
--     waitingroom.waiting_room_admission FROM svc_commerce; REVOKE USAGE ON SCHEMA waitingroom FROM svc_commerce;
-- Locks: a GRANT only updates catalog rows (pg_class.relacl); no lock on the tables' readers or writers.
DO $$
DECLARE
  t text;
BEGIN
  EXECUTE 'GRANT USAGE ON SCHEMA waitingroom TO svc_commerce';
  FOREACH t IN ARRAY ARRAY['waitingroom.waiting_room_session', 'waitingroom.waiting_room_revocation',
                           'waitingroom.waiting_room_admission'] LOOP
    IF to_regclass(t) IS NOT NULL THEN
      EXECUTE format('GRANT SELECT ON %s TO svc_commerce', t);
    ELSE
      RAISE NOTICE '% does not exist: skipped', t;
    END IF;
  END LOOP;
END $$;
