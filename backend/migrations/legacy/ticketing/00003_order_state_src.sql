-- +goose Up
-- order_state.version_src: the outbox schema (dt-seq-src) of the event whose seq is version_seq. Seqs compare
-- only within one source; across sources ticketing orders events by their meaning (tickets.applyState).
-- '' = unknown (rows written before this column, the legacy adoption, a record without the header).
-- ADD COLUMN with a constant default: catalog only (no rewrite), ACCESS EXCLUSIVE on order_state for an instant.
SET LOCAL lock_timeout = '2s';
ALTER TABLE ticketing.order_state ADD COLUMN IF NOT EXISTS version_src text NOT NULL DEFAULT '';

-- +goose Down
SET LOCAL lock_timeout = '2s';
ALTER TABLE IF EXISTS ticketing.order_state DROP COLUMN IF EXISTS version_src;
