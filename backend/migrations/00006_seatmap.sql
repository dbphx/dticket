-- +goose Up
-- Seat maps imported as JSON per venue (format seatmap/v1, docs/superpowers/specs/dticket/seatmap-v1.schema.json).
ALTER TABLE venue
  ADD COLUMN seatmap_view_box int[] CHECK (seatmap_view_box IS NULL OR cardinality(seatmap_view_box) = 4),
  ADD COLUMN seatmap_version  int NOT NULL DEFAULT 0;

ALTER TABLE venue_section
  ADD COLUMN code     text,
  ADD COLUMN geometry text,   -- SVG path data only (validated on import)
  ADD COLUMN color    text CHECK (color IS NULL OR color ~ '^#[0-9a-fA-F]{6}$'),
  ADD CONSTRAINT venue_section_venue_code_key UNIQUE (venue_id, code);

ALTER TABLE seat ADD COLUMN x numeric, ADD COLUMN y numeric;
-- show_seat is the show's snapshot of the venue seats (01 §2.3): it keeps the coordinates too.
ALTER TABLE show_seat ADD COLUMN x numeric, ADD COLUMN y numeric;

-- A replaced seat map soft-deletes the seats that shows still reference; a new map may reuse their labels.
ALTER TABLE seat
  DROP CONSTRAINT seat_section_id_row_label_seat_number_key,
  DROP CONSTRAINT seat_section_id_row_label_pos_in_row_key;
CREATE UNIQUE INDEX seat_live_number_uq ON seat (section_id, row_label, seat_number) WHERE NOT is_deleted;
CREATE UNIQUE INDEX seat_live_pos_uq    ON seat (section_id, row_label, pos_in_row)  WHERE NOT is_deleted;
CREATE INDEX show_seat_seat_idx ON show_seat (seat_id);

-- +goose Down
SELECT 1;
