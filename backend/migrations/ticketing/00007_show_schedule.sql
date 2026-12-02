-- +goose Up
-- Ticketing's own view of a show's start (plan tickets-qr-and-checkin, final-review fix wave I1 / I3). The
-- order snapshot freezes showStartsAt at order.paid; a show catalog reschedules later would keep the old time
-- in "Vé của tôi" (date, Sắp tới / Đã qua) and in a check-in device's expiry. show_schedule is fed by the
-- consumer group ticketing.show-schedule from catalog.event.state (dticket.catalog.event-state.v1, compacted:
-- a new group reads it from the start, so every show catalog knows is backfilled). version is the event's
-- state_version: a row moves only to a higher one, so an older or replayed snapshot never undoes a newer
-- start. A show with no row (its snapshot not consumed yet) falls back to the snapshot's showStartsAt.
CREATE TABLE ticketing.show_schedule (
  show_id    uuid PRIMARY KEY,
  event_id   uuid NOT NULL,
  starts_at  timestamptz NOT NULL,
  version    bigint NOT NULL CHECK (version > 0),
  updated_at timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT, UPDATE, DELETE ON ticketing.show_schedule TO svc_ticketing;

-- +goose Down
DROP TABLE IF EXISTS ticketing.show_schedule;
