-- +goose Up
-- Task 10: admin API, order consumer, flags (spec 06 §7.6, §7.7, §8.2)

-- Set by an admin `resume`. The controller's version sync clears an automatic hard-pause (Redis cfg
-- `autoHardPausedAt`) only when this is newer than the pause, so `hard_pause = false` alone (an unrelated
-- edit, or an auto-pause never persisted) cannot silently un-pause.
ALTER TABLE waiting_room_session ADD COLUMN hard_pause_cleared_at timestamptz;

-- OrderConsumer reads `outbox` by (type, created_at, id) after its cursor.
CREATE INDEX outbox_type_created ON outbox (type, created_at, id);

-- One flag per (session, customer, rule): re-evaluations of the same rule do not pile up.
CREATE UNIQUE INDEX wrf_one_per_rule ON waiting_room_flag (session_id, customer_id, rule);
CREATE INDEX wrf_session_status ON waiting_room_flag (session_id, status);

CREATE INDEX audit_log_target ON audit_log (target, created_at);

-- +goose Down
SELECT 1;
