-- +goose Up
-- The ticket model of spec 03 §2.1 (plan tickets-qr-and-checkin Task 2): status machine VALID → CHECKED_IN →
-- VOID, version, owner, ticket type, seat / zone snapshot, the signed QR (qr_payload, signing_kid), check-in
-- and void columns, change_seq (the delta-sync cursor of the check-in devices: every status change takes
-- nextval('ticketing.ticket_change_seq')). One live ticket per order item: UNIQUE (order_item_id) only over
-- VALID / CHECKED_IN, so a VOID ticket stays as history. Plus ticket_signing_key, the public keys the
-- ticketing service upserts at start (verifiers accept ACTIVE and RETIRED kids).
--
-- Rows issued before this migration: issued_at = created_at; the display columns (owner, ticket type, seat,
-- zone, ticket type number when the snapshot has it) are filled from ticketing.order_snapshot here; the QR
-- (and ticket_type_no 0 when the snapshot lacks it, owner / display when it is gone) comes from the periodic
-- job tickets.sign_missing once the service runs with its signing keys.
--
-- Locks: ADD COLUMN change_seq with a volatile default rewrites ticket under ACCESS EXCLUSIVE (lock_timeout 2 s;
-- cmd/migrate retries on 55P03). ticket is written by tickets.issue only, so the window is that rewrite.
SET LOCAL lock_timeout = '2s';
CREATE SEQUENCE ticketing.ticket_change_seq;
ALTER TABLE ticketing.ticket
  ADD COLUMN status text NOT NULL DEFAULT 'VALID' CHECK (status IN ('VALID', 'CHECKED_IN', 'VOID')),
  ADD COLUMN version smallint NOT NULL DEFAULT 1,
  ADD COLUMN owner_customer_id uuid,
  ADD COLUMN ticket_type_id uuid,
  ADD COLUMN ticket_type_no smallint,
  ADD COLUMN ticket_type_name text,
  ADD COLUMN show_seat_id uuid,
  ADD COLUMN seat_label text,
  ADD COLUMN zone_code text,
  ADD COLUMN signing_kid smallint,
  ADD COLUMN qr_payload text,
  ADD COLUMN issued_at timestamptz NOT NULL DEFAULT now(),
  ADD COLUMN checked_in_at timestamptz,
  ADD COLUMN first_scan_id uuid,
  ADD COLUMN voided_at timestamptz,
  ADD COLUMN void_reason text CHECK (void_reason IN ('REFUND', 'SHOW_CANCELLED', 'ADMIN')),
  ADD COLUMN change_seq bigint NOT NULL DEFAULT nextval('ticketing.ticket_change_seq');
ALTER SEQUENCE ticketing.ticket_change_seq OWNED BY ticketing.ticket.change_seq;
UPDATE ticketing.ticket SET issued_at = created_at;
UPDATE ticketing.ticket t SET
    owner_customer_id = nullif(p.payload->>'customerId', '')::uuid,
    ticket_type_id    = nullif(it->>'ticketTypeId', '')::uuid,
    ticket_type_no    = (it->>'ticketTypeNo')::smallint,
    ticket_type_name  = nullif(it->>'ticketTypeName', ''),
    show_seat_id      = nullif(it->>'showSeatId', '')::uuid,
    seat_label        = nullif(it->>'seatLabel', ''),
    zone_code         = nullif(it->>'zoneCode', '')
  FROM ticketing.order_snapshot p, jsonb_array_elements(p.payload->'items') it
  WHERE p.order_id = t.order_id AND it->>'orderItemId' = t.order_item_id::text;
CREATE UNIQUE INDEX ticket_order_item_live ON ticketing.ticket (order_item_id) WHERE status IN ('VALID', 'CHECKED_IN');
ALTER TABLE ticketing.ticket DROP CONSTRAINT IF EXISTS ticket_order_item_id_key;
CREATE INDEX ticket_show_change ON ticketing.ticket (show_id, change_seq);
CREATE INDEX ticket_owner_show ON ticketing.ticket (owner_customer_id, show_id);
CREATE INDEX ticket_unsigned ON ticketing.ticket (id) WHERE qr_payload IS NULL;

CREATE TABLE ticketing.ticket_signing_key (
  kid          smallint PRIMARY KEY CHECK (kid > 0),
  algorithm    text NOT NULL DEFAULT 'Ed25519' CHECK (algorithm = 'Ed25519'),
  public_key   bytea NOT NULL CHECK (length(public_key) = 32),
  status       text NOT NULL CHECK (status IN ('ACTIVE', 'RETIRED', 'REVOKED')),
  activated_at timestamptz,
  retired_at   timestamptz,
  revoked_at   timestamptz,
  revoked_reason text
);

GRANT SELECT, INSERT, UPDATE, DELETE ON ticketing.ticket_signing_key TO svc_ticketing;
GRANT USAGE, SELECT, UPDATE ON SEQUENCE ticketing.ticket_change_seq TO svc_ticketing;

-- +goose Down
-- Refused while an order item has more than one ticket (a VOID one kept beside its live one): the old
-- UNIQUE (order_item_id) cannot hold them. ticket is wherever it is now: ticketing, or public when the legacy
-- chain's 00019 Down already moved it back (its owned sequence and indexes moved with it).
SET LOCAL lock_timeout = '2s';
DROP TABLE IF EXISTS ticketing.ticket_signing_key;
-- +goose StatementBegin
DO $$
DECLARE
  s text := CASE WHEN to_regclass('ticketing.ticket') IS NOT NULL THEN 'ticketing'
                 WHEN to_regclass('public.ticket') IS NOT NULL THEN 'public' END;
BEGIN
  IF s IS NULL THEN
    RETURN;
  END IF;
  EXECUTE format('DROP INDEX IF EXISTS %1$I.ticket_unsigned, %1$I.ticket_owner_show, %1$I.ticket_show_change', s);
  EXECUTE format('ALTER TABLE %I.ticket ADD CONSTRAINT ticket_order_item_id_key UNIQUE (order_item_id)', s);
  EXECUTE format('DROP INDEX IF EXISTS %I.ticket_order_item_live', s);
  EXECUTE format('ALTER TABLE %I.ticket
    DROP COLUMN status, DROP COLUMN version, DROP COLUMN owner_customer_id, DROP COLUMN ticket_type_id,
    DROP COLUMN ticket_type_no, DROP COLUMN ticket_type_name, DROP COLUMN show_seat_id, DROP COLUMN seat_label,
    DROP COLUMN zone_code, DROP COLUMN signing_kid, DROP COLUMN qr_payload, DROP COLUMN issued_at,
    DROP COLUMN checked_in_at, DROP COLUMN first_scan_id, DROP COLUMN voided_at, DROP COLUMN void_reason,
    DROP COLUMN change_seq', s);
END $$;
-- +goose StatementEnd
DROP SEQUENCE IF EXISTS ticketing.ticket_change_seq;
