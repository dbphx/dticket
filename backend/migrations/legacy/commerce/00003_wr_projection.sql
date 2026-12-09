-- +goose Up
-- The guard's copy of the waiting room's state (plan services-split Task 14, cross-module SQL #24): what the
-- order path reads of a queue (Resolve: is the event gated, scheduled or not; the Redis-down fallbacks: the live
-- session's id, epoch and valve-2 limits, the revoked customers and admissions) comes from the waiting room's
-- events instead of its tables. Consumer group commerce.wr-projection (blocking, alert P1):
--   * wr_queue ← waitingroom.session.state (dticket.waitingroom.session-state.v1, key queue id, compacted): one
--     row per queue, the latest snapshot of its latest session. A snapshot applies only when (epoch, version)
--     is above the row's: epoch orders the queue's sessions (a later session always has a higher one), version
--     a session's writes (taken under its row lock in the waiting room).
--   * wr_revocation ← waitingroom.customer.revoked / waitingroom.admission.revoked (dticket.waitingroom.
--     revocation.v1): insert-only, ON CONFLICT DO NOTHING (a redelivery changes nothing).
-- The guard reads these with GUARD_QUEUE_SOURCE=projection (the default); wrpg (the rollback) reads the waiting
-- room's tables again under ops/grant-wr-to-commerce.sql.
--
-- Backfill (runs as the owner, reads the waiting room's tables once): the live state when this runs, so the
-- guard does not start from an empty projection (an empty one would let a gated event's orders through until
-- the first snapshot arrives). Version 0: any event of the waiting room is newer.
-- Locks: new tables; reads of the waiting room's session / revocation / admission rows.
CREATE TABLE commerce.wr_queue (
  queue_id    text PRIMARY KEY,
  session_id  uuid NOT NULL,
  event_id    uuid,
  state       text NOT NULL,
  prequeue_at timestamptz NOT NULL,
  opens_at    timestamptz NOT NULL,
  closes_at   timestamptz,
  epoch       bigint NOT NULL,
  hold_budget int NOT NULL,
  hold_rate   int NOT NULL,
  version     bigint NOT NULL,
  applied_at  timestamptz NOT NULL DEFAULT now()
);

-- kind: 'customer' (subject = customer id: every admission of the customer in that session) or 'admission'
-- (subject = jti). Rows of a session that is no longer its queue's live one are deleted 8 days after their
-- revocation (guard.CleanupRevocations, hourly).
CREATE TABLE commerce.wr_revocation (
  session_id uuid NOT NULL,
  kind       text NOT NULL CHECK (kind IN ('customer', 'admission')),
  subject    uuid NOT NULL,
  queue_id   text NOT NULL,
  epoch      bigint NOT NULL,
  revoked_at timestamptz NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (session_id, kind, subject)
);
CREATE INDEX wr_revocation_revoked ON commerce.wr_revocation (revoked_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON commerce.wr_queue, commerce.wr_revocation TO svc_commerce;

-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('waitingroom.waiting_room_session') IS NULL THEN
    RETURN;
  END IF;
  -- one row per queue: its non-ENDED session (wrs_one_live), else its latest one
  INSERT INTO commerce.wr_queue (queue_id, session_id, event_id, state, prequeue_at, opens_at, closes_at, epoch,
                                 hold_budget, hold_rate, version)
  SELECT DISTINCT ON (queue_id) queue_id, id, event_id, state, prequeue_at, opens_at, closes_at, epoch, hold_budget,
         hold_rate, 0
    FROM waitingroom.waiting_room_session
   ORDER BY queue_id, (state <> 'ENDED') DESC, epoch DESC
  ON CONFLICT (queue_id) DO NOTHING;
  INSERT INTO commerce.wr_revocation (session_id, kind, subject, queue_id, epoch, revoked_at)
  SELECT r.session_id, 'customer', r.customer_id, s.queue_id, s.epoch, r.created_at
    FROM waitingroom.waiting_room_revocation r JOIN waitingroom.waiting_room_session s ON s.id = r.session_id
   WHERE s.state <> 'ENDED'
  ON CONFLICT DO NOTHING;
  INSERT INTO commerce.wr_revocation (session_id, kind, subject, queue_id, epoch, revoked_at)
  SELECT a.session_id, 'admission', a.jti, s.queue_id, s.epoch, a.revoked_at
    FROM waitingroom.waiting_room_admission a JOIN waitingroom.waiting_room_session s ON s.id = a.session_id
   WHERE s.state <> 'ENDED' AND a.revoked_at IS NOT NULL
  ON CONFLICT DO NOTHING;
END $$;
-- +goose StatementEnd

-- +goose Down
-- A projection: rebuilt from the waiting room's topics (the session-state one is compacted; the consumer group
-- reads both from the start when it has no committed offsets) or by this file's backfill.
DROP TABLE IF EXISTS commerce.wr_revocation, commerce.wr_queue;
