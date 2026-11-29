-- +goose NO TRANSACTION
-- +goose Up
-- (1) The block history identity restores a status from (CustomerAdminService.UnblockCustomer: the latest
-- CUSTOMER_BLOCK previousStatus), copied from the legacy audit_log where the waiting room and the risk flags
-- wrote it until Task 8. Rows keep their ids, so a re-run copies nothing twice. A read of public.audit_log
-- (ACCESS SHARE) and inserts into identity.audit_log only.
INSERT INTO identity.audit_log (id, actor, action, target, details, created_at)
SELECT id, actor, action, target, details, created_at FROM public.audit_log
WHERE action IN ('CUSTOMER_BLOCK', 'CUSTOMER_UNBLOCK')
ON CONFLICT (id) DO NOTHING;

-- (2) The customer_proj backfill, run on deploy (plan services-split Task 8; was the manual
-- `cmd/identity -backfill-customer-state` step of Task 7): one identity.customer.state row per existing
-- customer in identity.outbox, which the identity relay publishes to the compacted topic and commerce's
-- consumer applies to commerce.customer_proj. This chain runs after the legacy chain, whose 00022 moved
-- customer here.
--
-- Idempotent and safe beside live traffic. The snapshot carries the row's current state_version (no bump):
-- commerce's version guard applies a row only above the version it holds, so a customer already projected
-- (Task 7's events, an earlier backfill) is skipped, and a write racing the backfill emits its own, higher
-- version, whatever the order the two rows reach the topic. The payload is the protojson of
-- dticket.events.v1.CustomerState as identity.EmitState writes it (camelCase, zero values omitted, int64 as a
-- string).
--
-- Lock cost: plain reads of identity.customer (no row lock) and inserts into identity.outbox, in batches of
-- 1000 by id, each its own transaction (COMMIT inside the DO) under lock_timeout 2 s.
-- +goose StatementBegin
DO $$
DECLARE
  lo uuid := '00000000-0000-0000-0000-000000000000';
  hi uuid;
BEGIN
  LOOP
    SET LOCAL lock_timeout = '2s';
    SELECT b.id INTO hi FROM (SELECT id FROM identity.customer WHERE id > lo ORDER BY id LIMIT 1000) b ORDER BY b.id DESC LIMIT 1;
    EXIT WHEN hi IS NULL;
    INSERT INTO identity.outbox (id, aggregate, key, type, payload)
    SELECT gen_random_uuid(), 'customer', c.id::text, 'identity.customer.state',
      jsonb_strip_nulls(jsonb_build_object(
        'customerId', c.id::text,
        'status', NULLIF(c.status::text, ''),
        'phoneVerified', CASE WHEN c.phone_verified_at IS NOT NULL THEN true END,
        'fullName', NULLIF(c.full_name, ''),
        'email', NULLIF(COALESCE(c.contact_email, c.email)::text, ''),
        'phone', NULLIF(c.phone, ''),
        'version', CASE WHEN c.state_version <> 0 THEN c.state_version::text END))
    FROM identity.customer c
    WHERE c.id > lo AND c.id <= hi
    ORDER BY c.id;
    lo := hi;
    COMMIT;
  END LOOP;
END $$;
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the outbox rows are published copies of the current state (the relay's cleanup deletes
-- them); the copied audit rows stay (a later Up skips them).
SELECT 1;
