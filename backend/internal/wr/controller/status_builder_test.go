package controller

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// Port of the buildStatus / buildOffStatus cases of apps/queue/test/controller/status.int.test.ts.

var t0 = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC).UnixMilli()

func evA(i int) adapters.EventAvailability {
	return adapters.EventAvailability{EventID: fmt.Sprintf("e%d", i), Slug: fmt.Sprintf("s%d", i), Title: fmt.Sprintf("T%d", i), Status: "AVAILABLE"}
}

func defaultCfg() store.WrCfg {
	return store.WrCfg{
		State: core.StateActive, SessionID: "s1", Epoch: 7, Gen: 1, Version: 1, Rate: 70, Burst: 140, MaxActive: 21000,
		HoldRate: 150, HoldBudget: 6, AdmissionTtlS: 900, RedeemWindowS: 600, BrakeFactor: 1, AutoBrake: true,
		RequirePhoneVerified: true, TurnstileMode: "managed", OpensAt: 1_763_640_000_000, PrequeueAt: 1_763_639_100_000,
	}
}

func TestBuildStatus(t *testing.T) {
	t.Run("has exactly the §7.1 shape incl. gen", func(t *testing.T) {
		cfg := defaultCfg()
		cfg.Gen, cfg.OpensAt = 3, t0
		cfg.MessageVi, cfg.MessageEn = sp("Hạng GA đã hết vé."), sp("GA is sold out.")
		s := BuildStatus(cfg, StatusCounts{Serving: 18240, Issued: 52311, AdvancePerSec: 88.43}, []adapters.EventAvailability{evA(1)}, t0+751_000, "main")
		b, err := json.Marshal(s)
		require.NoError(t, err)
		require.JSONEq(t, `{"qid":"main","ep":7,"gen":3,"state":"ACTIVE","hardPause":false,"serving":18240,"issued":52311,
			"advancePerSec":88.4,"opensAt":"2026-12-01T10:00:00+07:00","redeemWindowSec":600,
			"message":{"vi":"Hạng GA đã hết vé.","en":"GA is sold out."},
			"events":[{"eventId":"e1","slug":"s1","title":"T1","status":"AVAILABLE"}],"updatedAt":"2026-12-01T10:12:31.000+07:00"}`, string(b))
		require.Contains(t, string(b), `{"qid":"main","ep":7,"gen":3,"state":"ACTIVE","hardPause":false,"serving":18240,"issued":52311,"advancePerSec":88.4,"opensAt":`)
	})

	t.Run("caps events at 20 and formats +07:00 with ms", func(t *testing.T) {
		evs := make([]adapters.EventAvailability, 25)
		for i := range evs {
			evs[i] = evA(i)
		}
		s := BuildStatus(defaultCfg(), StatusCounts{}, evs, t0+7, "main")
		require.Len(t, s.Events, 20)
		require.Equal(t, "2026-12-01T10:00:00.007+07:00", s.UpdatedAt)
		require.Equal(t, "2027-01-01T03:00:00+07:00", ToVnIso(time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC).UnixMilli(), false))
	})

	t.Run("advancePerSec rounds half up like Math.round", func(t *testing.T) {
		require.Equal(t, 1.3, BuildStatus(defaultCfg(), StatusCounts{AdvancePerSec: 1.25}, nil, t0, "main").AdvancePerSec)
	})

	t.Run("OFF when no session (Review#4)", func(t *testing.T) {
		b, err := json.Marshal(BuildOffStatus(t0, "main"))
		require.NoError(t, err)
		require.Equal(t, `{"qid":"main","ep":null,"gen":null,"state":"OFF","hardPause":false,"serving":0,"issued":0,"advancePerSec":0,`+
			`"opensAt":null,"redeemWindowSec":null,"message":{"vi":null,"en":null},"events":[],"updatedAt":"2026-12-01T10:00:00.000+07:00"}`, string(b))
	})
}
