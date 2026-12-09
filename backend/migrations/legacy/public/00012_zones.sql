-- +goose Up
-- Zone tickets (01 §2): a seat map section may be a ZONE, an area drawn on the map with no seats. A GA ticket type
-- names the zone it sells (zone_code): its inventory stays GA (capacity counters / buckets), only the buyer picks it
-- on the map. One ticket type per zone per show.
ALTER TABLE venue_section ADD COLUMN is_zone boolean NOT NULL DEFAULT false;
ALTER TABLE show_section  ADD COLUMN is_zone boolean NOT NULL DEFAULT false;
ALTER TABLE ticket_type   ADD COLUMN zone_code text,
  ADD CONSTRAINT ticket_type_zone_ga CHECK (zone_code IS NULL OR mode = 'GA');
CREATE UNIQUE INDEX ticket_type_show_zone_uq ON ticket_type (show_id, zone_code) WHERE zone_code IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS ticket_type_show_zone_uq;
ALTER TABLE ticket_type DROP CONSTRAINT IF EXISTS ticket_type_zone_ga, DROP COLUMN IF EXISTS zone_code;
ALTER TABLE show_section DROP COLUMN IF EXISTS is_zone;
ALTER TABLE venue_section DROP COLUMN IF EXISTS is_zone;
