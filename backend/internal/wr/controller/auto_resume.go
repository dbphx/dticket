package controller

// Automatic resume of an automatic hard pause (GO-API-136, spec 06 §9.2). The leader hard-pauses a session by
// itself when PG is unwritable for 30 s (PG_UNWRITABLE) or the ticket writers lag > 30 s (WRITER_LAG). Once that
// cause has been healthy on every tick for WR_AUTO_RESUME_HEALTHY_S (Deps.AutoResumeHealthy; 0 = never), the leader
// clears the pause the way an admin `resume` does (pg.Repo.AutoResume: hard_pause_cleared_at, CAS, state kept),
// audited WR_AUTO_RESUME. Healthy = a PG write of the tick (or, when it made none, a probe write) succeeded, no PG
// call of the tick failed, the pause is persisted, and the writers' lag is ≤ 30 s. Any unhealthy tick restarts the
// window; so does a new leadership (the window lives in memory). A manual pause (admin `hard-pause`,
// hard_pause_auto = false) is never cleared. Every tick also publishes the leader's health report
// (store.QueueHealth) for the admin's status line.

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// DefaultAutoResumeHealthy is WR_AUTO_RESUME_HEALTHY_S's default.
const DefaultAutoResumeHealthy = 60 * time.Second

// healthWindow is the healthy streak an automatic resume waits for. need ≤ 0 = auto-resume off.
type healthWindow struct {
	need  int64 // ms
	since *int64
}

// observe records one tick and reports whether the cause has now been healthy for the whole window. An unhealthy
// tick (or a disabled window) restarts it.
func (w *healthWindow) observe(now int64, healthy bool) bool {
	if w.need <= 0 || !healthy {
		w.since = nil
		return false
	}
	if w.since == nil {
		v := now
		w.since = &v
	}
	return now-*w.since >= w.need
}

func (w *healthWindow) reset() { w.since = nil }

// resumesAt is when the window completes if every tick until then is healthy (nil while it is not running).
func (w *healthWindow) resumesAt() *int64 {
	if w.since == nil || w.need <= 0 {
		return nil
	}
	v := *w.since + w.need
	return &v
}

// autoPaused tells whether the session's hard pause is one the controller set (and so may clear). unpersisted: PG
// does not hold it (a leader died before persisting it; syncedHardPause keeps it in Redis).
func autoPaused(cfg store.WrCfg, s *pg.SessionRow) (auto, unpersisted bool) {
	if s == nil || s.ID != cfg.SessionID {
		return false, false
	}
	if s.HardPause {
		return s.HardPauseAuto, false
	}
	return cfg.HardPause && cfg.AutoHardPausedAt != nil, true
}

// ---------- metrics ----------

var (
	autoPausedQueues sync.Map // qid → struct{}: queues this process leads that are auto-hard-paused
	autoResumes      atomic.Int64
)

func init() {
	metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dticket_wr_auto_hard_paused",
		Help: "Queues this controller leads whose session is hard-paused automatically (PG unwritable / writer lag), waiting to resume by itself.",
	}, func() float64 { return float64(autoPausedCount()) }))
	metrics.CounterFunc("dticket_wr_auto_resume_total",
		"Automatic hard pauses the controller cleared by itself once the cause stayed healthy (WR_AUTO_RESUME).",
		func() float64 { return float64(autoResumes.Load()) })
}

// AutoResumeCount is dticket_wr_auto_resume_total (tests).
func AutoResumeCount() int64 { return autoResumes.Load() }

// autoPausedCount is dticket_wr_auto_hard_paused.
func autoPausedCount() int {
	n := 0
	autoPausedQueues.Range(func(any, any) bool { n++; return true })
	return n
}

func (c *Controller) markAutoPaused(on bool) {
	if on {
		autoPausedQueues.Store(c.qid, struct{}{})
	} else {
		autoPausedQueues.Delete(c.qid)
	}
}

// ---------- the tick step ----------

// probePg is the healthy window's PG write check: true when a write of this tick already succeeded, else one probe
// write (pgWrite: a failure feeds the outage streak like any other write).
func (c *Controller) probePg(ctx context.Context, sessionID string) bool {
	if c.pgWritesOK > 0 {
		return true
	}
	return c.pgWrite(func() error { return c.repo.ProbeWrite(ctx, sessionID) })
}

// checkAutoResume runs last in a leader tick: it advances the healthy window of an automatic hard pause, resumes the
// session when the window is complete, and publishes the leader's health report. s is this tick's PG read of the
// live session (nil when unreadable or none).
func (c *Controller) checkAutoResume(ctx context.Context, cur store.WrCfg, s *pg.SessionRow, now int64) (store.WrCfg, error) {
	h := store.QueueHealth{AtMs: now, Pg: "ok", AutoResumeAfterS: c.window.need / 1000}
	if p := c.autoPausePending; p != nil {
		if r, ok := p.details["reason"].(string); ok {
			h.PauseReason = &r
		}
	}
	auto, unpersisted := autoPaused(cur, s)
	// the gauge also counts a pause it cannot judge this tick (PG unreadable: s is nil) from Redis' own stamp
	c.markAutoPaused(auto || (s == nil && cur.HardPause && cur.AutoHardPausedAt != nil))
	if !auto || c.window.need <= 0 {
		c.window.reset()
	} else {
		probed := c.probePg(ctx, s.ID)
		lag, lagErr := c.lag.MaxWriterLagMs(ctx, time.Now().UnixMilli(), store.WriterLagStaleMs)
		if lagErr != nil {
			c.log.Warn("auto-resume: writer lag unreadable", "err", lagErr)
		} else {
			h.WriterLagMs = &lag
		}
		healthy := probed && c.pgFailsTick == 0 && c.pgDownSince == nil && !c.pgWriteFailed && c.autoPausePending == nil &&
			lagErr == nil && lag <= writerLagPauseMs
		if c.window.observe(now, healthy) {
			next, resumed := c.autoResume(ctx, cur, s, unpersisted, lag)
			if resumed {
				cur = next
				c.markAutoPaused(false)
			}
		}
		h.HealthySinceMs, h.ResumesAtMs = c.window.since, c.window.resumesAt()
	}
	if c.pgDownSince != nil {
		h.Pg = "down"
	}
	if err := c.store.WriteQueueHealth(ctx, h); err != nil {
		c.log.Warn("queue health report not written", "err", err)
	}
	return cur, nil
}

// autoResume clears the automatic pause in PG (CAS + audit, one transaction), then applies it to Redis at once
// through the version sync (a failure there is left to the next tick's sync). resumed=false: PG refused the write,
// or the CAS found the pause gone or manual meanwhile; either way the window starts over.
func (c *Controller) autoResume(ctx context.Context, cur store.WrCfg, s *pg.SessionRow, unpersisted bool, lag int64) (store.WrCfg, bool) {
	healthySince := *c.window.since
	c.window.reset()
	// Redis TIME, the clock of autoHardPausedAt: hard_pause_cleared_at must be newer than the pause for the sync
	at, err := c.store.RedisTimeMs(ctx)
	if err != nil {
		c.log.Warn("auto-resume: Redis TIME unreadable; next window", "err", err)
		return cur, false
	}
	if cur.AutoHardPausedAt != nil && at <= *cur.AutoHardPausedAt {
		at = *cur.AutoHardPausedAt + 1
	}
	details := func(p *pg.SessionRow) map[string]any {
		reason := "UNKNOWN"
		if p.HardPauseReason != nil {
			reason = *p.HardPauseReason
		}
		var pausedAt any
		switch {
		case p.HardPauseAt != nil:
			pausedAt = p.HardPauseAt.UnixMilli()
		case cur.AutoHardPausedAt != nil:
			pausedAt = *cur.AutoHardPausedAt
		}
		return map[string]any{"reason": reason, "pausedAt": pausedAt, "healthySinceMs": healthySince,
			"healthyForMs": c.now - healthySince, "writerLagMs": lag, "state": p.State, "unpersisted": !p.HardPause,
			"leaderId": c.ID()}
	}
	var row *pg.SessionRow
	if !c.pgWrite(func() error {
		var err error
		row, err = c.repo.AutoResume(ctx, s.ID, time.UnixMilli(at), unpersisted, SystemActor, details)
		return err
	}) {
		return cur, false
	}
	if row == nil {
		c.log.Info("auto-resume: the pause is gone or no longer automatic; nothing to do", "sessionId", s.ID)
		return cur, false
	}
	autoResumes.Add(1)
	c.log.Warn("automatic hard pause cleared: its cause has been healthy for the whole window (WR_AUTO_RESUME)",
		"sessionId", s.ID, "healthySinceMs", healthySince, "writerLagMs", lag, "state", row.State)
	next, err := c.syncCfg(ctx, &cur, row)
	if err != nil || next == nil {
		if err != nil {
			c.log.Warn("auto-resume: Redis not updated yet; the next tick's sync applies it", "err", err)
		}
		return cur, true
	}
	return *next, true
}
