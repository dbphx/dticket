-- +goose Up
-- GO-API-136: who set a session's hard pause. The queue controller pauses a session by itself when PG is unwritable
-- for 30 s (reason PG_UNWRITABLE) or the ticket writers lag > 30 s (WRITER_LAG), audited WR_AUTO_HARD_PAUSE; an
-- admin pauses it with the `hard-pause` action (WR_HARD_PAUSE). The controller now clears an automatic pause once
-- its cause has been healthy for WR_AUTO_RESUME_HEALTHY_S (WR_AUTO_RESUME), never a manual one, so the row says
-- which it is:
--   hard_pause_auto   true = set by the controller (PersistAutoHardPause); false = manual or none
--   hard_pause_reason PG_UNWRITABLE | WRITER_LAG (auto) or MANUAL; NULL when not paused
--   hard_pause_at     when the pause began (the auto pause's Redis-clock stamp, or the admin action's time)
-- Every write of hard_pause sets them (ApplyAdminTransition, PersistAutoHardPause); none of them is in the
-- session_state_update trigger's column list, so they emit no waitingroom.session.state event.
-- Backfill: a session paused now counts as automatic only when its latest pause audit (WR_AUTO_HARD_PAUSE or
-- WR_HARD_PAUSE) is the automatic one, so a session stuck in an auto pause before this release resumes by itself.
-- Locks: ADD COLUMN with a constant default is metadata only; the backfill touches the paused rows only.
ALTER TABLE waitingroom.waiting_room_session
  ADD COLUMN hard_pause_auto boolean NOT NULL DEFAULT false,
  ADD COLUMN hard_pause_reason text,
  ADD COLUMN hard_pause_at timestamptz;

UPDATE waitingroom.waiting_room_session s
   SET hard_pause_auto = (a.action = 'WR_AUTO_HARD_PAUSE'),
       hard_pause_reason = CASE WHEN a.action = 'WR_AUTO_HARD_PAUSE' THEN COALESCE(a.details ->> 'reason', 'PG_UNWRITABLE')
                                ELSE 'MANUAL' END,
       hard_pause_at = CASE WHEN a.action = 'WR_AUTO_HARD_PAUSE' AND (a.details ->> 'pausedAtMs') ~ '^[0-9]+$'
                            THEN to_timestamp((a.details ->> 'pausedAtMs')::bigint / 1000.0)
                            ELSE a.created_at END
  FROM (SELECT DISTINCT ON (target) target, action, details, created_at
          FROM waitingroom.audit_log
         WHERE action IN ('WR_AUTO_HARD_PAUSE', 'WR_HARD_PAUSE')
         ORDER BY target, created_at DESC) a
 WHERE s.hard_pause AND a.target = s.id::text;

-- +goose Down
ALTER TABLE waitingroom.waiting_room_session
  DROP COLUMN IF EXISTS hard_pause_auto,
  DROP COLUMN IF EXISTS hard_pause_reason,
  DROP COLUMN IF EXISTS hard_pause_at;
