-- +goose Up
-- GO-API-136: who set a session's hard pause. The queue controller pauses a session by itself when PG is unwritable
-- for 30 s (reason PG_UNWRITABLE) or the ticket writers lag > 30 s (WRITER_LAG), audited WR_AUTO_HARD_PAUSE; an
-- admin pauses it with the `hard-pause` action (WR_HARD_PAUSE). The controller now clears an automatic pause once
-- its cause has been healthy for WR_AUTO_RESUME_HEALTHY_S (WR_AUTO_RESUME), never a manual one, so the row says
-- which it is:
--   hard_pause_auto   true = set by the controller (PersistAutoHardPause); false = manual or none
--   hard_pause_reason PG_UNWRITABLE | WRITER_LAG (auto) or MANUAL; NULL when not paused (or unknown)
--   hard_pause_at     when the pause began (the auto pause's Redis-clock stamp, or the admin action's time)
-- Every write of hard_pause sets them (ApplyAdminTransition, PersistAutoHardPause); none of them is in the
-- session_state_update trigger's column list, so they emit no waitingroom.session.state event.
--
-- Backfill (sessions paused now only): automatic when the latest WR_AUTO_HARD_PAUSE's pause time (details.pausedAtMs,
-- else its created_at) is later than the latest WR_HARD_PAUSE's created_at, else manual (a tie is manual). The pause
-- time, not the audit's own time: an automatic pause pending while PG was down flushes its audit late, possibly after
-- an admin hard-paused on top of it, and then the admin's pause is the one in force. So a session stuck in an
-- automatic pause before this release resumes by itself, a manual one stays. A paused session with neither audit
-- stays manual (reason NULL).
--
-- Locks: goose runs this in one transaction (SET LOCAL ends with it). ADD COLUMN with a constant default is
-- metadata only, but takes ACCESS EXCLUSIVE on the session table: give up after 5 s rather than queue every
-- reader behind it, and let the deploy retry. The backfill that runs under that lock is cheap: the session table
-- is small, and each paused session reads its two latest pause audits through audit_log_target (target, created_at),
-- never a scan of audit_log.
SET LOCAL lock_timeout = '5s';

ALTER TABLE waitingroom.waiting_room_session
  ADD COLUMN hard_pause_auto boolean NOT NULL DEFAULT false,
  ADD COLUMN hard_pause_reason text,
  ADD COLUMN hard_pause_at timestamptz;

WITH b AS (
  SELECT s.id, au.reason AS auto_reason, au.paused_at AS auto_at, m.created_at AS manual_at
    FROM waitingroom.waiting_room_session s
    LEFT JOIN LATERAL (
      SELECT a.details ->> 'reason' AS reason,
             CASE WHEN (a.details ->> 'pausedAtMs') ~ '^[0-9]{1,15}$'
                  THEN 'epoch'::timestamptz + (a.details ->> 'pausedAtMs')::bigint * interval '1 millisecond'
                  ELSE a.created_at END AS paused_at
        FROM waitingroom.audit_log a
       WHERE a.target = s.id::text AND a.action = 'WR_AUTO_HARD_PAUSE'
       ORDER BY a.created_at DESC, a.id DESC
       LIMIT 1) au ON true
    LEFT JOIN LATERAL (
      SELECT a.created_at
        FROM waitingroom.audit_log a
       WHERE a.target = s.id::text AND a.action = 'WR_HARD_PAUSE'
       ORDER BY a.created_at DESC, a.id DESC
       LIMIT 1) m ON true
   WHERE s.hard_pause AND (au.paused_at IS NOT NULL OR m.created_at IS NOT NULL)
), d AS (
  SELECT b.*, (b.auto_at IS NOT NULL AND (b.manual_at IS NULL OR b.manual_at < b.auto_at)) AS auto FROM b
)
UPDATE waitingroom.waiting_room_session s
   SET hard_pause_auto = d.auto,
       hard_pause_reason = CASE WHEN d.auto THEN COALESCE(d.auto_reason, 'PG_UNWRITABLE') ELSE 'MANUAL' END,
       hard_pause_at = CASE WHEN d.auto THEN d.auto_at ELSE d.manual_at END
  FROM d
 WHERE s.id = d.id;

-- +goose Down
ALTER TABLE waitingroom.waiting_room_session
  DROP COLUMN IF EXISTS hard_pause_auto,
  DROP COLUMN IF EXISTS hard_pause_reason,
  DROP COLUMN IF EXISTS hard_pause_at;
