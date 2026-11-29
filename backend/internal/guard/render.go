package guard

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"

	"github.com/dticket/backend/internal/wr/core"
)

var messages = map[core.ErrorCode]string{
	core.ErrAdmissionRequired:  "An admission from the waiting room is required.",
	core.ErrAdmissionInvalid:   "The admission is not valid.",
	core.ErrAdmissionExpired:   "The admission has expired.",
	core.ErrHoldBudgetExceeded: "Too many order attempts for this admission.",
	core.ErrInventoryBusy:      "Checkout is busy; retry shortly.",
	core.ErrSalesClosed:        "The waiting room for this event is not open yet.",
}

// Render writes a guard error as every dticket API answers (§7.8, TS renderWrError):
// `{error:{code,message,details}}` with core.HTTPStatus; details default {}. Retry-After: INVENTORY_BUSY →
// details.retryAfterS (default 1); otherwise a positive details.retryAfterMs → ceil(ms / 1000).
func Render(w http.ResponseWriter, e *core.WrError) {
	h := w.Header()
	if e.Code == core.ErrInventoryBusy {
		s, ok := number(e.Details["retryAfterS"])
		if !ok {
			s = 1
		}
		h.Set("Retry-After", strconv.FormatFloat(s, 'f', -1, 64))
	} else if ms, ok := number(e.Details["retryAfterMs"]); ok && ms > 0 {
		h.Set("Retry-After", strconv.FormatFloat(math.Ceil(ms/1000), 'f', -1, 64))
	}
	msg, ok := messages[e.Code]
	if !ok {
		msg = string(e.Code)
	}
	var details any = e.Details
	if e.Details == nil {
		details = map[string]any{}
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(e.HTTPStatus())
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": e.Code, "message": msg, "details": details}})
}

// number reads a JSON-ish number from details (int, int64, float64); nil / other types → false.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}
