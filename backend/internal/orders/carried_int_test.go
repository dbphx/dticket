//go:build int

package orders

// Plan 2026-11-29 "Count Buyers Already Inside", Review Focus 2: when the queue goes live, a buyer who already
// holds seats is a carried buyer (counted against maxActive by the controller, internal/wr/controller
// TestCarriedBuyers); anyone without a hold, the carried buyer's next order included, needs an admission.

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	wrpg "github.com/dticket/backend/internal/wr/pg"
)

func TestCarriedBuyerAtGoLive(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	a := e.buyer(t)
	r := e.order(map[string]string{"Authorization": a.auth})
	require.Equal(t, 201, r.Code, r.Body.String())
	var placed struct{ OrderID string }
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &placed))

	// the queue goes live (fresh guard: no cached OFF state)
	e.reset(t)
	e.seedCfg(t, cfgOpts{})

	// a buyer still browsing the checkout without a hold: "Đặt vé" → ADMISSION_REQUIRED, sent to the waiting page
	b := e.buyer(t)
	r = e.order(map[string]string{"Authorization": b.auth})
	require.Equal(t, 403, r.Code, r.Body.String())
	body := errOf(t, r)
	require.Equal(t, "ADMISSION_REQUIRED", body.Error.Code)
	require.Equal(t, map[string]any{"queueUrl": eventQueueURL(e.show)}, body.Error.Details)

	// the carried buyer's next order needs an admission too
	r = e.order(map[string]string{"Authorization": a.auth})
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, "ADMISSION_REQUIRED", errOf(t, r).Error.Code)

	// the order placed before go-live is what E's queue counts as carried (main counts none)
	main, err := wrpg.NewRepo(e.pool).CarriedOrders(bg, core.MainQid, uuid.NewString())
	require.NoError(t, err)
	require.Empty(t, main)
	rows, err := wrpg.NewRepo(e.pool).CarriedOrders(bg, e.show.EventID, uuid.NewString())
	require.NoError(t, err)
	var ids []string
	for _, x := range rows {
		ids = append(ids, x.OrderID)
	}
	require.Contains(t, ids, placed.OrderID)
}
