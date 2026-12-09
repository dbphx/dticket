-- +goose Up
-- Check-in scans of spec 03 §4.1, §4.4, §4.6 (plan tickets-qr-and-checkin Task 6).
--
-- checkin_scan: one row per scan a device uploads, id generated on the device (UUIDv7) so an upload is
-- idempotent. server_result is what the server makes of the scan (first-scan-wins by scanned_at, tie by id;
-- the loser of two OK scans is DUPLICATE with conflict = true). No FK on ticket / gate / device: a scan is
-- history, kept for an unknown ticket or a deleted gate too.
-- checkin_scan_rejected: the quarantine (spec 03 §9 "Thiết bị bị mất"): an upload from a revoked / expired
-- device that still signs correctly, or a scan the server cannot read, kept for review.
--
-- ticket.change_xid: the delta-sync cursor. change_seq is taken at UPDATE time, not at commit, so a
-- transaction holding a lower seq can commit after a sync has returned a higher one, and `change_seq > since`
-- would skip it. The sync cursor is instead the xmin of the sync's snapshot (every transaction below it had
-- ended when the sync read), and a sync returns the rows whose change_xid (the writing transaction's id, set
-- by the trigger whenever change_seq changes) is >= the previous cursor: a row is either written by a
-- transaction that ended before the previous sync (so that sync saw it) or returned now. A row can come twice
-- (its transaction was running at the previous sync and visible to it): the device keeps the newest.
-- Locks: ADD COLUMN with a constant default does not rewrite ticket (lock_timeout 2 s, cmd/migrate retries).
SET LOCAL lock_timeout = '2s';
ALTER TABLE ticketing.ticket ADD COLUMN change_xid xid8 NOT NULL DEFAULT '0';

-- +goose StatementBegin
CREATE FUNCTION ticketing.ticket_change_xid() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'INSERT' OR NEW.change_seq IS DISTINCT FROM OLD.change_seq THEN
    NEW.change_xid := pg_current_xact_id();
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER ticket_change_xid BEFORE INSERT OR UPDATE ON ticketing.ticket
  FOR EACH ROW EXECUTE FUNCTION ticketing.ticket_change_xid();
CREATE INDEX ticket_show_change_xid ON ticketing.ticket (show_id, change_xid);

CREATE TABLE ticketing.checkin_scan (
  id              uuid PRIMARY KEY,
  show_id         uuid NOT NULL,
  gate_id         uuid,
  device_id       uuid NOT NULL,
  operator_label  text CHECK (length(operator_label) <= 40),
  ticket_id       uuid,
  ticket_version  smallint,
  raw_hash        bytea CHECK (length(raw_hash) = 32),
  method          text NOT NULL CHECK (method IN ('QR', 'MANUAL_CODE')),
  direction       text NOT NULL DEFAULT 'IN' CHECK (direction IN ('IN')),
  device_result   text NOT NULL,
  server_result   text NOT NULL,
  scanned_at      timestamptz NOT NULL,
  clock_offset_ms integer,
  was_offline     boolean NOT NULL DEFAULT false,
  received_at     timestamptz NOT NULL DEFAULT now(),
  conflict        boolean NOT NULL DEFAULT false
);
CREATE INDEX checkin_scan_show_time ON ticketing.checkin_scan (show_id, scanned_at);
CREATE INDEX checkin_scan_ticket_time ON ticketing.checkin_scan (ticket_id, scanned_at);
CREATE INDEX checkin_scan_gate_time ON ticketing.checkin_scan (show_id, gate_id, scanned_at);

CREATE TABLE ticketing.checkin_scan_rejected (
  id          uuid PRIMARY KEY,
  device_id   uuid,
  body        jsonb NOT NULL,
  reason      text NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX checkin_scan_rejected_device ON ticketing.checkin_scan_rejected (device_id, received_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON ticketing.checkin_scan, ticketing.checkin_scan_rejected TO svc_ticketing;

-- +goose Down
-- ticket is wherever it is now: ticketing, or public when the legacy chain's 00019 Down already moved it back
-- (as in 00004's Down). The trigger goes with its function (CASCADE), wherever its table is.
SET LOCAL lock_timeout = '2s';
DROP TABLE IF EXISTS ticketing.checkin_scan_rejected, ticketing.checkin_scan;
DROP FUNCTION IF EXISTS ticketing.ticket_change_xid() CASCADE;
-- +goose StatementBegin
DO $$
DECLARE
  s text := CASE WHEN to_regclass('ticketing.ticket') IS NOT NULL THEN 'ticketing'
                 WHEN to_regclass('public.ticket') IS NOT NULL THEN 'public' END;
BEGIN
  IF s IS NULL THEN
    RETURN;
  END IF;
  EXECUTE format('DROP INDEX IF EXISTS %I.ticket_show_change_xid', s);
  EXECUTE format('ALTER TABLE %I.ticket DROP COLUMN IF EXISTS change_xid', s);
END $$;
-- +goose StatementEnd
