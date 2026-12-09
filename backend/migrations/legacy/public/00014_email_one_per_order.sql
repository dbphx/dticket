-- +goose Up
-- One ticket e-mail per order: the tickets.issue job inserts it ON CONFLICT (order_id) DO NOTHING, so a re-run
-- or a re-delivered order.paid never queues a second one; a resend (backoffice) re-queues the same row.
-- A database that ran the earlier code may hold several per order: keep the earliest (then the smallest id).
DELETE FROM email_message m USING email_message k
 WHERE m.order_id = k.order_id AND (k.created_at, k.id) < (m.created_at, m.id);
DROP INDEX IF EXISTS email_message_order_idx;
CREATE UNIQUE INDEX email_message_order_uq ON email_message (order_id);

-- +goose Down
DROP INDEX IF EXISTS email_message_order_uq;
CREATE INDEX email_message_order_idx ON email_message (order_id);
