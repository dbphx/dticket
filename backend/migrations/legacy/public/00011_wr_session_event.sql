-- +goose Up
-- A waiting-room session can belong to one event (the backoffice manages it from the event's page). The queue
-- stays one (`main`, one live session at a time); NULL = a session not tied to an event. No FK: the queue module
-- does not reach into the catalog tables.
ALTER TABLE waiting_room_session ADD COLUMN event_id uuid;
CREATE INDEX wrs_event_idx ON waiting_room_session (event_id, epoch DESC) WHERE event_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS wrs_event_idx;
ALTER TABLE waiting_room_session DROP COLUMN IF EXISTS event_id;
