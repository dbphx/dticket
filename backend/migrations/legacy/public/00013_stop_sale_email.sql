-- +goose Up
-- Stop sale ("Hết vé", 01 §1.3): staff stop an ON_SALE event, it shows SOLD_OUT and every show refuses new
-- holds (catalog.LockForSale reads sale_stopped_at); resume clears it. Holds / orders already made pay or
-- expire as before.
ALTER TABLE event ADD COLUMN sale_stopped_at timestamptz;

-- Tickets (03): one row per paid order item, issued once when order.paid is handled (idempotent on
-- re-delivery through order_item_id UNIQUE). code = 10 chars Crockford base32.
CREATE TABLE ticket (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id       uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  order_item_id  uuid NOT NULL UNIQUE REFERENCES order_item(id) ON DELETE RESTRICT,
  event_id       uuid NOT NULL REFERENCES event(id),
  show_id        uuid NOT NULL REFERENCES show(id),
  code           text NOT NULL UNIQUE,
  created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ticket_order_idx ON ticket (order_id);

-- Ticket e-mail (02): queued by the order.paid handler, delivered by the email.send job over SMTP, or kept
-- as LOGGED when SMTP is not configured (dev); listed in the backoffice.
CREATE TABLE email_message (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  order_id    uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
  to_addr     text NOT NULL,
  subject     text NOT NULL,
  html        text NOT NULL,
  text        text NOT NULL,
  status      text NOT NULL DEFAULT 'QUEUED' CHECK (status IN ('QUEUED', 'SENT', 'LOGGED', 'FAILED')),
  attempts    int NOT NULL DEFAULT 0,
  last_error  text,
  created_at  timestamptz NOT NULL DEFAULT now(),
  sent_at     timestamptz
);
CREATE INDEX email_message_order_idx ON email_message (order_id);
CREATE INDEX email_message_created_idx ON email_message (created_at DESC, id);

-- +goose Down
DROP TABLE IF EXISTS email_message;
DROP TABLE IF EXISTS ticket;
ALTER TABLE event DROP COLUMN IF EXISTS sale_stopped_at;
