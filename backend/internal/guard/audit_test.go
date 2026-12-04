package guard

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
	"github.com/dticket/backend/internal/wr/core"
)

// A guard refusal's limit record says why, which the answer does not (ADMISSION_INVALID for a revoked
// admission and for one of another queue alike); INVENTORY_BUSY, the guard failing closed, is not recorded.
func TestGuardRefusalRecordCarriesTheReason(t *testing.T) {
	rec := auditlogtest.Capture(t, "commerce")
	refuse := func(reason string, we *core.WrError) int {
		r := chi.NewRouter()
		r.Use(auditlog.RequestID, auditlog.Middleware(auditlog.HTTPOptions{}))
		r.Post("/v1/me/orders", func(w http.ResponseWriter, req *http.Request) {
			auditlog.With(req.Context(), auditlog.KeyCustomerID, "cust-1")
			if reason != "" { // as check does where it knows more than the answer says
				auditlog.With(req.Context(), guardReasonKey, reason)
				auditlog.With(req.Context(), auditlog.KeyAdmissionJTI, "jti-1")
			}
			Render(w, we)
			auditRefusal(req.Context(), we)
		})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/me/orders", nil))
		return w.Code
	}
	require.Equal(t, 403, refuse("REVOKED", core.NewWrError(core.ErrAdmissionInvalid, nil)))
	require.Equal(t, 403, refuse("MISMATCH", core.NewWrError(core.ErrAdmissionInvalid, nil)))
	require.Equal(t, 409, refuse("", queueNotOpenForTest()))
	refuse("", busy())

	rec.Wait(t, "http", 4)
	lims := rec.Wait(t, "limit", 3)
	require.Len(t, lims, 3, "INVENTORY_BUSY leaves no limit record")
	for _, l := range lims {
		require.Equal(t, "guard", l["rule"])
		require.Equal(t, "REFUSED", l["status"])
		require.Equal(t, "cust-1", l["customerId"])
	}
	require.Equal(t, "ADMISSION_INVALID", lims[0]["errorCode"])
	require.Equal(t, map[string]any{"reason": "REVOKED"}, lims[0]["attrs"])
	require.Equal(t, "jti-1", lims[0]["admissionJti"])
	require.Equal(t, map[string]any{"reason": "MISMATCH"}, lims[1]["attrs"])
	require.Equal(t, "SALES_CLOSED", lims[2]["errorCode"])
	require.Equal(t, map[string]any{"reason": "QUEUE_NOT_OPEN"}, lims[2]["attrs"], "the reason the answer itself gives")
	// the http record of the request carries it too
	require.Equal(t, "REVOKED", rec.Records(t, "http")[0]["attrs"].(map[string]any)["guard_reason"])
}

func queueNotOpenForTest() *core.WrError {
	return core.NewWrError(core.ErrSalesClosed, map[string]any{"reason": "QUEUE_NOT_OPEN"})
}
