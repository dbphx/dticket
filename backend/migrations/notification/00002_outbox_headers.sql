-- +goose Up
-- Kafka headers a producer asks the relay to copy onto the record (outbox.AddWith; the relay copies only the
-- allow-list kafkax.OutboxHeaderAllowed: dt-vertical, dt-idempotency-key). NULL for every existing row and for
-- Add / AddID. Additive: the relay names its columns, so the previous binaries ignore it.
ALTER TABLE notification.outbox ADD COLUMN headers jsonb;

-- +goose Down
ALTER TABLE notification.outbox DROP COLUMN headers;
