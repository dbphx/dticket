package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// GO-API-136: the healthy window an automatic hard pause waits for before the leader resumes it.
func TestHealthWindow(t *testing.T) {
	t.Run("due once healthy for the whole window", func(t *testing.T) {
		w := healthWindow{need: 60_000}
		require.False(t, w.observe(1_000, true))
		require.Equal(t, int64(1_000), *w.since)
		require.Equal(t, int64(61_000), *w.resumesAt())
		require.False(t, w.observe(60_999, true))
		require.True(t, w.observe(61_000, true))
	})
	t.Run("a failure restarts the window", func(t *testing.T) {
		w := healthWindow{need: 60_000}
		w.observe(0, true)
		w.observe(59_000, true)
		require.False(t, w.observe(59_500, false))
		require.Nil(t, w.since)
		require.Nil(t, w.resumesAt())
		require.False(t, w.observe(60_000, true))
		require.False(t, w.observe(119_999, true))
		require.True(t, w.observe(120_000, true))
	})
	t.Run("0 disables auto-resume", func(t *testing.T) {
		w := healthWindow{}
		for ms := int64(0); ms < 1_000_000; ms += 1_000 {
			require.False(t, w.observe(ms, true))
		}
		require.Nil(t, w.since)
		require.Nil(t, w.resumesAt())
	})
	t.Run("reset (new leadership, recovery) starts over", func(t *testing.T) {
		w := healthWindow{need: 10_000}
		w.observe(0, true)
		w.reset()
		require.False(t, w.observe(10_000, true))
		require.True(t, w.observe(20_000, true))
	})
}

func TestAutoPaused(t *testing.T) {
	at := int64(1_000)
	cfg := store.WrCfg{SessionID: "s1"}
	t.Run("PG auto pause: clearable", func(t *testing.T) {
		auto, unpersisted := autoPaused(cfg, &pg.SessionRow{ID: "s1", HardPause: true, HardPauseAuto: true})
		require.True(t, auto)
		require.False(t, unpersisted)
	})
	t.Run("manual pause is never cleared, whatever Redis says", func(t *testing.T) {
		c := cfg
		c.HardPause, c.AutoHardPausedAt = true, &at
		auto, _ := autoPaused(c, &pg.SessionRow{ID: "s1", HardPause: true, HardPauseAuto: false})
		require.False(t, auto)
	})
	t.Run("an auto pause only Redis holds (never persisted): clearable, unpersisted", func(t *testing.T) {
		c := cfg
		c.HardPause, c.AutoHardPausedAt = true, &at
		auto, unpersisted := autoPaused(c, &pg.SessionRow{ID: "s1"})
		require.True(t, auto)
		require.True(t, unpersisted)
	})
	t.Run("no pause, another session or no PG read: nothing to clear", func(t *testing.T) {
		auto, _ := autoPaused(cfg, &pg.SessionRow{ID: "s1"})
		require.False(t, auto)
		auto, _ = autoPaused(cfg, &pg.SessionRow{ID: "s2", HardPause: true, HardPauseAuto: true})
		require.False(t, auto)
		auto, _ = autoPaused(cfg, nil)
		require.False(t, auto)
	})
}

// Review: a stopped role (and one that lost the lead) no longer counts in dticket_wr_auto_hard_paused.
func TestAutoPausedGaugeClearedOnStopAndLostLead(t *testing.T) {
	c := New(Deps{Qid: "gauge-stop"})
	base := autoPausedCount()
	c.markAutoPaused(true)
	require.Equal(t, base+1, autoPausedCount())
	require.NoError(t, c.Stop(context.Background()))
	require.Equal(t, base, autoPausedCount())

	c.markAutoPaused(true)
	c.resetLeadership()
	require.Equal(t, base, autoPausedCount())
}
