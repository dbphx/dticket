//go:build int

package controller

// Port of the controller-status and FileEventAvailability cases of
// apps/queue/test/controller/status.int.test.ts (buildStatus/buildOffStatus: status_builder_test.go; the 5 s
// cache: adapters.TestFileEventAvailability_CachesFiveSecondsKeepsLastGood).

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

type eventsFunc func(ctx context.Context) ([]adapters.EventAvailability, error)

func (f eventsFunc) List(ctx context.Context) ([]adapters.EventAvailability, error) { return f(ctx) }

func TestFileEventAvailabilityDevFile(t *testing.T) {
	// reads tools/dev/events.json (2 example events)
	list, err := adapters.NewFileEventAvailability(adapters.DevEventsPath, nil).List(bg)
	require.NoError(t, err)
	require.Len(t, list, 2)
	for _, x := range list {
		require.Contains(t, []string{"AVAILABLE", "LOW", "SOLD_OUT"}, string(x.Status))
	}
	raw, err := os.ReadFile(adapters.DevEventsPath)
	require.NoError(t, err)
	got, err := json.Marshal(list)
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(got))
}

func TestControllerStatus(t *testing.T) {
	e := startEnv(t)
	status := func(t *testing.T) map[string]any {
		raw := e.get(t, e.k.Status)
		require.NotNil(t, raw)
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(*raw), &m))
		return m
	}
	statusRaw := func(t *testing.T) string {
		raw := e.get(t, e.k.Status)
		require.NotNil(t, raw)
		return *raw
	}

	e.run(t, "writes the status JSON each tick, incl. gen, events and advancePerSec", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MessageVi: sp("chào"), MessageEn: sp("hi")})
		e.setIssued(t, 1_000)
		events := eventsFunc(func(context.Context) ([]adapters.EventAvailability, error) {
			return []adapters.EventAvailability{evA(1), evA(2)}, nil
		})
		hn := e.makeController(t, t0+10_000, func(d *Deps) { d.Events = events })
		hn.tick(t)
		e.patchCfg(t, "gen", "5")
		hn.ticks(t, 1)
		require.JSONEq(t, `{"qid":"main","ep":7,"gen":5,"state":"ACTIVE","hardPause":false,"serving":176,"issued":1000,
      "advancePerSec":88,"opensAt":"2026-12-01T10:00:00+07:00","redeemWindowSec":600,
      "message":{"vi":"chào","en":"hi"},
      "events":[{"eventId":"e1","slug":"s1","title":"T1","status":"AVAILABLE"},{"eventId":"e2","slug":"s2","title":"T2","status":"AVAILABLE"}],
      "updatedAt":"2026-12-01T10:00:11.000+07:00"}`, statusRaw(t))
	})

	e.run(t, "SCHEDULED session shows OFF with its opensAt; no live session → OFF status", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "SCHEDULED"})
		hn := e.makeController(t, t0-60*minute)
		hn.tick(t)
		s := status(t)
		require.Equal(t, "OFF", s["state"])
		require.EqualValues(t, 7, s["ep"])
		require.Equal(t, "2026-12-01T10:00:00+07:00", s["opensAt"])

		_, err := e.repo.UpdateSessionState(bg, sid, "ENDED", []core.SessionState{"SCHEDULED", "PREQUEUE", "OPENING", "ACTIVE", "PAUSED", "DRAINING"})
		require.NoError(t, err)
		hn.ticks(t, 1)
		want, err := json.Marshal(BuildOffStatus(hn.clock.t(), "main"))
		require.NoError(t, err)
		require.JSONEq(t, string(want), statusRaw(t))
	})

	e.run(t, "an events source failure does not break the tick", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0+10_000, func(d *Deps) {
			d.Events = eventsFunc(func(context.Context) ([]adapters.EventAvailability, error) { return nil, errors.New("x") })
		})
		r := hn.tick(t)
		require.True(t, r.Leader)
		require.Equal(t, []any{}, status(t)["events"])
	})
}
