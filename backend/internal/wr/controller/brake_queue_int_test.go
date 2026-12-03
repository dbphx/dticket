//go:build int

package controller

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/apihealth"
	"github.com/dticket/backend/internal/wr/core"
)

// GO-API-124 F1 (stress R1): one event's failing checkout used to set brakeFactor 0 on every queue (one global
// wr:main:apiHealth). Each queue's brake now reads its own orders (wr:{qid}:apiHealth); only the api's
// liveness is global.
func TestBrakeIsPerQueue(t *testing.T) {
	e := startEnvQid(t, uuid.NewString())
	other := uuid.NewString()
	report := func(t *testing.T, qid string, ts, total, err5xx int64) {
		t.Helper()
		v := fmt.Sprintf(`{"ts":%d,"total":%d,"err5xx":%d}`, ts, total, err5xx)
		require.NoError(t, e.rdb.HSet(bg, core.NewKeys(qid).ApiHealth, "api-1", v).Err())
	}
	e.run(t, "another event's 5xx storm does not brake this queue; its own does", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, func(d *Deps) {
			d.Metrics = apihealth.NewReader(apihealth.ReaderOptions{Redis: e.rdb, Qid: e.qid, Now: d.Clock})
		})
		var r TickReport
		for range 60 {
			hn.clock.add(1_000)
			now := hn.clock.t()
			report(t, core.MainQid, now, 0, 0) // the api beats
			report(t, other, now, 200, 180)    // event B: 90 % failing
			r = hn.tick(t)
		}
		require.Equal(t, 1.0, r.BrakeFactor, "B's errors do not stop A")
		require.Greater(t, r.Step, int64(0))

		for range 10 {
			hn.clock.add(1_000)
			now := hn.clock.t()
			report(t, core.MainQid, now, 0, 0)
			report(t, e.qid, now, 100, 40) // A's own checkout: 40 % failing
			r = hn.tick(t)
		}
		require.Less(t, r.BrakeFactor, 1.0, "A's own errors slow A")
		require.Greater(t, r.BrakeFactor, 0.0, "gradually")
	})
}
