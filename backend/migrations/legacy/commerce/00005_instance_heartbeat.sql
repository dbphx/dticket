-- +goose Up
-- GO-API-112: one row per live commerce replica. Each replica upserts its own row every few seconds and counts the
-- rows seen within the window; the guard divides holdRate by that count while Redis is down (replaces the fixed
-- API_TASK_COUNT). Rows of dead replicas age out of the count at once and are deleted hourly.
CREATE TABLE commerce.instance_heartbeat (
  instance_id text PRIMARY KEY,
  seen_at     timestamptz NOT NULL
);

-- +goose Down
DROP TABLE commerce.instance_heartbeat;
