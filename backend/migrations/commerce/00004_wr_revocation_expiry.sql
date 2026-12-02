-- +goose Up
-- GO-API-106: order.paid ends the paid admission, so wr_revocation gets one 'admission' row per paid order. The
-- guard reloads its session's rows every 30 s per api process (the Redis-down / RECOVERING fallback): it reads
-- only the rows whose admission has not expired (expires_at, from Revocation.expires_at; NULL = customer rows and
-- rows applied before this column, kept), and guard.CleanupRevocations deletes expired admission rows hourly.
-- Backfill: the live session's admission rows get their admission's expires_at when the waiting room's table is
-- in this database (single-database installs); elsewhere they stay NULL and age out by the 8-day rule.
ALTER TABLE commerce.wr_revocation ADD COLUMN expires_at timestamptz;
CREATE INDEX wr_revocation_expires ON commerce.wr_revocation (expires_at) WHERE expires_at IS NOT NULL;
-- +goose StatementBegin
DO $$
BEGIN
  IF to_regclass('waitingroom.waiting_room_admission') IS NULL THEN
    RETURN;
  END IF;
  UPDATE commerce.wr_revocation r SET expires_at = a.expires_at
    FROM waitingroom.waiting_room_admission a
   WHERE r.kind = 'admission' AND r.expires_at IS NULL AND a.jti = r.subject;
END $$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX IF EXISTS commerce.wr_revocation_expires;
ALTER TABLE commerce.wr_revocation DROP COLUMN IF EXISTS expires_at;
