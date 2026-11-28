-- +goose Up
-- One ticket e-mail per order: the tickets.issue job inserts it ON CONFLICT (order_id) DO NOTHING, so a re-run
-- or a re-delivered order.paid never queues a second one; a resend (backoffice) re-queues the same row.
DROP INDEX IF EXISTS email_message_order_idx;
CREATE UNIQUE INDEX email_message_order_uq ON email_message (order_id);

-- +goose Down
DROP INDEX IF EXISTS email_message_order_uq;
CREATE INDEX email_message_order_idx ON email_message (order_id);
