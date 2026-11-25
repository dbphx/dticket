-- +goose Up
-- Checkout anti-bot (07 §8.1; Task 11 GO-API-30): risk flags written by the checkout and payment rules
-- (internal/risk), never on the hot transaction; staff dismiss them or act on them (block the customer).

-- One flag = one rule that fired for (customer, show). Score per (customer, show) = sum of OPEN flags of the last
-- 24 h; at RISK_BLOCK_SCORE new holds for that show are refused (403 BOT_CHECK_FAILED). Paid orders are never
-- touched. A rule records at most one OPEN flag per (customer, show) in 24 h (risk.Service.Record).
CREATE TABLE risk_flag (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  customer_id uuid NOT NULL REFERENCES customer(id),
  show_id     uuid NOT NULL REFERENCES show(id),
  order_id    uuid REFERENCES orders(id),
  rule        text NOT NULL CHECK (rule IN ('SUPERHUMAN_CHECKOUT','TYPE_SWEEP','IP_FANOUT_ORDER','DEVICE_FANOUT_ORDER',
                                            'PAYMENT_FANOUT','TURNSTILE_LOWSCORE')),
  score       int  NOT NULL CHECK (score >= 0),
  details     jsonb NOT NULL DEFAULT '{}',
  status      text NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','DISMISSED','ACTIONED')),
  created_at  timestamptz NOT NULL DEFAULT now(),
  resolved_at timestamptz,
  resolved_by uuid                                   -- staff id
);
-- the score read before the guard (one index range scan)
CREATE INDEX risk_flag_score ON risk_flag (customer_id, show_id, status, created_at);
-- the backoffice list
CREATE INDEX risk_flag_show ON risk_flag (show_id, status, created_at DESC);

-- What the checkout rules count (one row per created order, written after commit by the async evaluator):
-- distinct customers per (show, IP) in 10 min and per (show, device hash) in 24 h.
CREATE TABLE risk_checkout_event (
  order_id    uuid PRIMARY KEY REFERENCES orders(id),
  customer_id uuid NOT NULL,
  show_id     uuid NOT NULL,
  ip          inet,
  device_hash text,
  created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX risk_checkout_event_ip     ON risk_checkout_event (show_id, ip, created_at) WHERE ip IS NOT NULL;
CREATE INDEX risk_checkout_event_device ON risk_checkout_event (show_id, device_hash, created_at) WHERE device_hash IS NOT NULL;

-- PAYMENT_FANOUT: paid attempts by payer fingerprint
CREATE INDEX pa_payer_fingerprint ON payment_attempt (payer_fingerprint) WHERE payer_fingerprint IS NOT NULL AND status = 'SUCCEEDED';

-- +goose Down
SELECT 1;
