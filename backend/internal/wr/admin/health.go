package admin

// The queue's health block (GO-API-136): what the "Phòng chờ" tab's status line says — is the queue calling, is it
// paused (by whom, why, since when), when it resumes by itself — plus the dependencies behind it. Built from the
// session row (PG: the pause and who set it), the Redis cfg (a pause PG has not recorded yet) and the controller
// leader's report (store.QueueHealth: its PG view, the auto-resume window).

import (
	"context"
	"time"

	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Health is `health` in the gate / session GET.
type Health struct {
	// Pg: the controller leader's view of PG — "ok", "down", or "unknown" (no leader report: none is ticking).
	Pg string `json:"pg"`
	// Redis: whether this API could read the queue's Redis — "ok" or "down".
	Redis string `json:"redis"`
	// WriterLagMs: the ticket writers' lag (nil = unreadable).
	WriterLagMs *int64 `json:"writerLagMs"`
	// HardPause: nil = not hard-paused.
	HardPause *HardPauseHealth `json:"hardPause"`
	// AutoResume: while an automatic pause's cause is healthy, when that began and when the queue resumes by
	// itself if it stays so; nil otherwise (unhealthy, manual pause, or auto-resume off).
	AutoResume *AutoResumeHealth `json:"autoResume"`
}

type HardPauseHealth struct {
	On bool `json:"on"`
	// Auto: set by the controller (PG unwritable / writer lag); it resumes by itself. false = an admin's.
	Auto bool `json:"auto"`
	// Reason: PG_UNWRITABLE | WRITER_LAG | MANUAL (nil = unknown).
	Reason *string `json:"reason"`
	Since  *JSDate `json:"since"`
}

type AutoResumeHealth struct {
	HealthySince JSDate `json:"healthySince"`
	ResumesAt    JSDate `json:"resumesAt"`
}

// SessionDetail is GET …/sessions/{id}: the session and its health.
type SessionDetail struct {
	Session
	Health *Health `json:"health"`
}

func reasonPtr(s string) *string { return &s }

// health builds the block for a session (row from PG). Best effort: a failed read is reported in the block, never
// as an error.
func (s *Service) health(ctx context.Context, row *pg.SessionRow) *Health {
	h := &Health{Pg: "unknown", Redis: "ok"}
	st := s.storeFor(row.QueueID)
	cfg, err := st.ReadCfg(ctx)
	if err != nil {
		s.log.Warn("health: Redis unreadable", "sessionId", row.ID, "err", err.Error())
		h.Redis = "down"
		cfg = nil
	}
	if cfg != nil && cfg.SessionID != row.ID {
		cfg = nil
	}
	var rep *store.QueueHealth
	if h.Redis == "ok" {
		if rep, err = st.ReadQueueHealth(ctx); err != nil {
			s.log.Warn("health: controller report unreadable", "sessionId", row.ID, "err", err.Error())
			rep = nil
		}
		if lag, err := s.store.MaxWriterLagMs(ctx, time.Now().UnixMilli(), store.WriterLagStaleMs); err == nil {
			h.WriterLagMs = &lag
		}
	}
	if rep != nil {
		h.Pg = rep.Pg
	}
	h.HardPause = hardPauseOf(row, cfg, rep)
	if h.HardPause != nil && h.HardPause.Auto && rep != nil && rep.HealthySinceMs != nil && rep.ResumesAtMs != nil {
		h.AutoResume = &AutoResumeHealth{HealthySince: JSDate(time.UnixMilli(*rep.HealthySinceMs)),
			ResumesAt: JSDate(time.UnixMilli(*rep.ResumesAtMs))}
	}
	return h
}

// hardPauseOf: PG's pause when it holds one; else an automatic pause only Redis holds (PG was unwritable when the
// controller paused, or a leader died before persisting it). nil = not hard-paused.
func hardPauseOf(row *pg.SessionRow, cfg *store.WrCfg, rep *store.QueueHealth) *HardPauseHealth {
	if row.HardPause {
		return &HardPauseHealth{On: true, Auto: row.HardPauseAuto, Reason: row.HardPauseReason, Since: jsDatePtr(row.HardPauseAt)}
	}
	if cfg == nil || !cfg.HardPause || cfg.AutoHardPausedAt == nil {
		return nil
	}
	// an admin resume newer than the pause: Redis follows on the controller's next tick
	if row.HardPauseClearedAt != nil && row.HardPauseClearedAt.UnixMilli() > *cfg.AutoHardPausedAt {
		return nil
	}
	since := JSDate(time.UnixMilli(*cfg.AutoHardPausedAt))
	out := &HardPauseHealth{On: true, Auto: true, Since: &since}
	if rep != nil && rep.PauseReason != nil {
		out.Reason = reasonPtr(*rep.PauseReason)
	}
	return out
}
