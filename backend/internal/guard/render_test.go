package guard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	wrpg "github.com/dticket/backend/internal/wr/pg"
)

func TestQueueNotOpenRenders(t *testing.T) {
	pre := time.Date(2026, 12, 1, 19, 0, 0, 0, time.FixedZone("ICT", 7*3600))
	w := httptest.NewRecorder()
	Render(w, queueNotOpen(&wrpg.EventQueueSession{PrequeueAt: pre, OpensAt: pre.Add(15 * time.Minute)}))
	require.Equal(t, http.StatusConflict, w.Code)
	require.JSONEq(t, `{"error":{"code":"SALES_CLOSED","message":"The waiting room for this event is not open yet.",
		"details":{"reason":"QUEUE_NOT_OPEN","prequeueAt":"2026-12-01T12:00:00Z","opensAt":"2026-12-01T12:15:00Z"}}}`, w.Body.String())
}

func renderOf(t *testing.T, e *core.WrError) (int, string, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	Render(w, e)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return w.Code, w.Header().Get("Retry-After"), body["error"].(map[string]any)
}

func TestRender(t *testing.T) {
	t.Run("INVENTORY_BUSY: 503, Retry-After from retryAfterS (default 1)", func(t *testing.T) {
		code, ra, e := renderOf(t, core.NewWrError(core.ErrInventoryBusy, map[string]any{"retryAfterS": 3}))
		require.Equal(t, 503, code)
		require.Equal(t, "3", ra)
		require.Equal(t, "INVENTORY_BUSY", e["code"])
		require.Equal(t, "Checkout is busy; retry shortly.", e["message"])
		require.Equal(t, map[string]any{"retryAfterS": float64(3)}, e["details"])
		_, ra, _ = renderOf(t, core.NewWrError(core.ErrInventoryBusy, nil))
		require.Equal(t, "1", ra)
	})
	t.Run("HOLD_BUDGET_EXCEEDED: 429, Retry-After = ceil(retryAfterMs / 1000)", func(t *testing.T) {
		code, ra, e := renderOf(t, core.NewWrError(core.ErrHoldBudgetExceeded, map[string]any{"retryAfterMs": int64(2_001)}))
		require.Equal(t, 429, code)
		require.Equal(t, "3", ra)
		require.Equal(t, "Too many order attempts for this admission.", e["message"])
	})
	t.Run("retryAfterMs null (budget used up): no Retry-After, details keep the null", func(t *testing.T) {
		_, ra, e := renderOf(t, core.NewWrError(core.ErrHoldBudgetExceeded, map[string]any{"retryAfterMs": nil}))
		require.Empty(t, ra)
		require.Equal(t, map[string]any{"retryAfterMs": nil}, e["details"])
	})
	t.Run("ADMISSION_*: 403, details {} when absent, no Retry-After", func(t *testing.T) {
		for c, msg := range map[core.ErrorCode]string{
			core.ErrAdmissionInvalid: "The admission is not valid.", core.ErrAdmissionExpired: "The admission has expired.",
		} {
			code, ra, e := renderOf(t, core.NewWrError(c, nil))
			require.Equal(t, 403, code)
			require.Empty(t, ra)
			require.Equal(t, msg, e["message"])
			require.Equal(t, map[string]any{}, e["details"])
		}
		code, _, e := renderOf(t, core.NewWrError(core.ErrAdmissionRequired, map[string]any{"queueUrl": "/waiting?return=%2Fv1%2Fme%2Forders"}))
		require.Equal(t, 403, code)
		require.Equal(t, "An admission from the waiting room is required.", e["message"])
		require.Equal(t, map[string]any{"queueUrl": "/waiting?return=%2Fv1%2Fme%2Forders"}, e["details"])
	})
}

func TestEncodeURIComponent(t *testing.T) {
	require.Equal(t, "%2Fv1%2Fme%2Forders%3Fx%3D1", encodeURIComponent("/v1/me/orders?x=1"))
	require.Equal(t, "a-_.!~*'()%20%2B%E1%BA%A1", encodeURIComponent("a-_.!~*'() +ạ"))
}
