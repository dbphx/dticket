-- +goose Up
-- The orchestrated order saga (spec 2026-12-09-architecture-v2-design §10.4): one row per order (kind purchase)
-- or refund (kind refund), advanced in the transaction that changes its domain row; saga_step is written only
-- from the pivot on (remote steps, human actions). The CHECK lists equal the constants of internal/saga
-- (TestDDLMatchesConstants). refund.call_budget is the R2 budget of answered refusals (maxRefundCalls = 5).
-- Additive: the previous binaries never name these. No GRANT: the baseline's default privileges cover new tables.
CREATE TABLE commerce.saga (
  id uuid PRIMARY KEY, kind text NOT NULL CHECK (kind IN ('purchase','refund')),
  key text NOT NULL, vertical text NOT NULL, parent_id uuid REFERENCES commerce.saga(id),
  state text NOT NULL CHECK (state IN ('RUNNING','STUCK','WAITING_HUMAN','COMPLETED','COMPENSATED')),
  step text NOT NULL, past_pivot boolean NOT NULL DEFAULT false, degraded boolean NOT NULL DEFAULT false,
  deadline_at timestamptz, attempts int NOT NULL DEFAULT 0, last_error text,
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  UNIQUE (kind, key));
CREATE INDEX saga_open ON commerce.saga (deadline_at) WHERE finished_at IS NULL;
CREATE TABLE commerce.saga_step (            -- written only from the pivot on (remote steps, human actions)
  saga_id uuid NOT NULL REFERENCES commerce.saga(id), step text NOT NULL,
  action text NOT NULL CHECK (action IN ('execute','compensate')),
  status text NOT NULL CHECK (status IN ('STARTED','DONE','FAILED')),
  step_key text NOT NULL UNIQUE,            -- '<sagaId>:<step>:<action>' = dt-idempotency-key of command and reply
  reply_event_id uuid, actor text, note text, attempts int NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  PRIMARY KEY (saga_id, step, action));
ALTER TABLE commerce.refund ADD COLUMN call_budget int NOT NULL DEFAULT 5;

-- +goose Down
ALTER TABLE commerce.refund DROP COLUMN call_budget;
DROP TABLE commerce.saga_step;
DROP TABLE commerce.saga;
