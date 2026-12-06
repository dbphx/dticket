package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
)

const (
	// holdMargin: no new attempt when the hold expires within it (07 §3.2 HOLD_ABOUT_TO_EXPIRE).
	holdMargin = 30 * time.Second
	// maxAttemptsPerOrder bounds attempts of one order (TOO_MANY_ATTEMPTS, 02 §9.1).
	maxAttemptsPerOrder = 10
)

// AttemptInput is one POST /v1/me/orders/{id}/payments.
type AttemptInput struct {
	OrderID, CustomerID, Method, Key string
	Entry                            idempotency.Entry
	ClientIP, UserAgent              string
	BuyerEmail                       string // validated (orders.NormalizeBuyerEmail), "" = keep the order's
	// ReturnBase: the allowed origin the buyer started on (Attempt.ReturnBase), "" = the public base.
	ReturnBase string
}

// AttemptView is the response of POST /v1/me/orders/{id}/payments.
type AttemptView struct {
	AttemptID string       `json:"attemptId"`
	PayURL    string       `json:"payUrl"`
	Amount    orders.Money `json:"amount"`
	ExpiresAt time.Time    `json:"expiresAt"`
}

// apiError is a client answer decided inside a transaction.
type apiError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *apiError) Error() string { return e.Code }

func methodUnavailable(reason string) *apiError {
	return &apiError{Status: http.StatusUnprocessableEntity, Code: "PAYMENT_METHOD_UNAVAILABLE",
		Message: "This payment method is not available.", Details: map[string]any{"reason": reason}}
}

// CreateAttempt is 07 §3.2: in one hot tx (event → show → orders → payment_attempt) check the order and
// its hold, reuse a live attempt of the same method, else price the order for the method
// (payment_method_config fees, orders.PriceOrder), lock its pricing and insert the attempt (deterministic id
// from the Idempotency-Key, ON CONFLICT DO NOTHING) with its first payment.query job; then, outside any tx,
// ask the gateway for the pay URL (≤ gatewayTimeout), and in a second tx mark the attempt PENDING and
// complete the idempotency key. A gateway error marks the attempt FAILED (CREATE_ERROR) → 502
// PAYMENT_PROVIDER_UNAVAILABLE (the key is released); the same key again → 409 PAYMENT_ATTEMPT_FAILED.
func (s *Service) CreateAttempt(ctx context.Context, in AttemptInput) ([]byte, error) {
	m := Method(in.Method)
	p, ok := s.providers[m]
	if !ok {
		return nil, methodUnavailable("NOT_ENABLED")
	}
	showID, err := orders.ShowOfOrder(ctx, s.pool, in.OrderID, in.CustomerID)
	if errors.Is(err, orders.ErrNotFound) {
		return nil, &apiError{Status: http.StatusNotFound, Code: "ORDER_NOT_FOUND", Message: "Order not found."}
	}
	if err != nil {
		return nil, err
	}
	attemptID := orders.AttemptID(in.OrderID, in.Key)
	auditlog.With(ctx, auditlog.KeyAttemptID, attemptID)
	a, err := pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (Attempt, error) {
		return s.prepareAttempt(ctx, tx, in, m, showID, attemptID)
	})
	if err != nil {
		return nil, err
	}
	switch {
	case a.Status == attemptCreated:
		a.ReturnBase = in.ReturnBase
		gctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		payURL, gerr := auditedCreate(gctx, p, a)
		cancel()
		if gerr != nil {
			s.log.Warn("payments: gateway create failed", "provider", m, "attemptId", a.ID, "err", gerr.Error())
			if _, err := s.pool.Exec(ctx, `UPDATE payment_attempt SET status = 'FAILED', result_code = 'CREATE_ERROR',
                result_message = left($2, 500), failed_at = now(), updated_at = now() WHERE id = $1 AND status = 'CREATED'`,
				a.ID, gerr.Error()); err != nil {
				return nil, err
			}
			return nil, providerUnavailable()
		}
		a.PayURL = payURL
	case a.PayURL == "": // not reached (a FAILED own attempt is 409 in prepareAttempt); kept as a guard
		return nil, providerUnavailable()
	}
	return pgerr.TxRetry(ctx, s.pool, false, func(tx pgx.Tx) ([]byte, error) {
		if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET status = 'PENDING', pay_url = $2, updated_at = now()
          WHERE id = $1 AND status = 'CREATED'`, a.ID, a.PayURL); err != nil {
			return nil, err
		}
		body, err := json.Marshal(AttemptView{AttemptID: a.ID, PayURL: a.PayURL, Amount: orders.Money(a.Amount), ExpiresAt: a.ExpiresAt.UTC()})
		if err != nil {
			return nil, err
		}
		return body, s.idem.CompleteTx(ctx, tx, in.Entry, http.StatusOK, body)
	})
}

func providerUnavailable() *apiError {
	return &apiError{Status: http.StatusBadGateway, Code: "PAYMENT_PROVIDER_UNAVAILABLE",
		Message: "The payment gateway is unavailable, please choose again."}
}

// prepareAttempt is the first tx of CreateAttempt: it returns the attempt to answer with (an existing one,
// or the one it inserted with status CREATED).
func (s *Service) prepareAttempt(ctx context.Context, tx pgx.Tx, in AttemptInput, m Method, showID, attemptID string) (Attempt, error) {
	sale, err := s.Sale.LockForSale(ctx, tx, showID)
	if err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
		return Attempt{}, err
	}
	if sale.Closed() {
		return Attempt{}, &apiError{Status: http.StatusConflict, Code: "SALES_CLOSED", Message: "Sales are closed for this show.",
			Details: map[string]any{"reason": "CANCELLED"}}
	}
	o, err := orders.LockOrder(ctx, tx, in.OrderID)
	if err != nil {
		return Attempt{}, err
	}
	if o.Status != orders.StatusPendingPayment || o.HoldID == nil {
		return Attempt{}, &apiError{Status: http.StatusConflict, Code: "ORDER_NOT_PENDING",
			Message: "This order is no longer waiting for payment.", Details: map[string]any{"status": o.Status}}
	}
	if in.BuyerEmail != "" {
		if _, err := tx.Exec(ctx, `UPDATE orders SET buyer_email = $2, updated_at = now()
          WHERE id = $1 AND customer_id::text = $3 AND status = 'PENDING_PAYMENT'`, o.ID, in.BuyerEmail, in.CustomerID); err != nil {
			return Attempt{}, err
		}
	}
	var holdExp time.Time
	var usable bool
	if err := tx.QueryRow(ctx, `SELECT expires_at, status = 'ACTIVE' AND now() < expires_at - make_interval(secs => $2)
      FROM hold WHERE id = $1`, *o.HoldID, holdMargin.Seconds()).Scan(&holdExp, &usable); err != nil {
		return Attempt{}, err
	}
	if !usable {
		return Attempt{}, &apiError{Status: http.StatusConflict, Code: "HOLD_ABOUT_TO_EXPIRE",
			Message: "The reservation is about to expire.", Details: map[string]any{"expiresAt": holdExp.UTC()}}
	}
	lockOwn := func() (Attempt, error) {
		return scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptCols+` FROM payment_attempt a JOIN orders o ON o.id = a.order_id
          WHERE a.id = $1 FOR UPDATE OF a`, attemptID))
	}
	// a retry of this key (crash after commit, lost idempotency row, or a 5xx that released the key): the
	// attempt it created. A FAILED one (gateway create error, or a failed payment) is spent: a definitive 409,
	// so a client keeping the key after a 502 cannot loop on it; a new intent (new key) creates a new attempt.
	if a, err := lockOwn(); err == nil {
		if a.Status == attemptFailed {
			return Attempt{}, &apiError{Status: http.StatusConflict, Code: "PAYMENT_ATTEMPT_FAILED",
				Message: "This payment attempt failed, please choose a payment method again."}
		}
		return a, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Attempt{}, err
	}
	// another key, same method, attempt still payable at the gateway → the same pay URL (no new attempt)
	a, err := scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptCols+` FROM payment_attempt a JOIN orders o ON o.id = a.order_id
      WHERE a.order_id = $1 AND a.method = $2 AND a.status = 'PENDING' AND a.pay_url IS NOT NULL AND a.expires_at > now()
      ORDER BY a.seq DESC LIMIT 1 FOR UPDATE OF a`, in.OrderID, string(m)))
	if err == nil {
		// the order's pricing follows the attempt the buyer pays with: another method's attempt in between
		// re-priced it (payment fee, total)
		if _, err := tx.Exec(ctx, `UPDATE orders SET payment_fee_amount = $2, total_amount = $3, pricing_locked = true,
            updated_at = now() WHERE id = $1 AND (payment_fee_amount, total_amount) IS DISTINCT FROM ($2, $3)`,
			o.ID, a.PaymentFee, a.Amount); err != nil {
			return Attempt{}, err
		}
		return a, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Attempt{}, err
	}

	var n, seq int
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(max(seq), 0) + 1 FROM payment_attempt WHERE order_id = $1`, in.OrderID).
		Scan(&n, &seq); err != nil {
		return Attempt{}, err
	}
	if n >= maxAttemptsPerOrder {
		return Attempt{}, &apiError{Status: http.StatusTooManyRequests, Code: "TOO_MANY_ATTEMPTS",
			Message: "Too many payment attempts for this order."}
	}
	var prov string
	var feeBps int
	var feeFixed int64
	var minAmt, maxAmt *int64
	err = tx.QueryRow(ctx, `SELECT provider::text, fee_bps, fee_fixed, min_amount, max_amount FROM payment_method_config
      WHERE method = $1 AND enabled`, string(m)).Scan(&prov, &feeBps, &feeFixed, &minAmt, &maxAmt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && Method(prov) != m) {
		return Attempt{}, methodUnavailable("NOT_CONFIGURED")
	}
	if err != nil {
		return Attempt{}, err
	}

	// price for the method (02 §2.3): the order's own fee policy snapshot + this method's gateway fees
	var feesRaw []byte
	if err := tx.QueryRow(ctx, `SELECT coalesce(pricing_snapshot->'fees', '{}'::jsonb) FROM orders WHERE id = $1`, in.OrderID).
		Scan(&feesRaw); err != nil {
		return Attempt{}, err
	}
	var fc orders.FeeConfig
	if err := json.Unmarshal(feesRaw, &fc); err != nil {
		return Attempt{}, fmt.Errorf("payments: order %s fee snapshot: %w", in.OrderID, err)
	}
	fc.FeeBps, fc.FeeFixed = feeBps, feeFixed
	rows, err := tx.Query(ctx, `SELECT ticket_type_id::text, unit_price FROM order_item WHERE order_id = $1 ORDER BY id`, in.OrderID)
	if err != nil {
		return Attempt{}, err
	}
	i := 0
	lines, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (orders.PriceLine, error) {
		l := orders.PriceLine{Key: strconv.Itoa(i)}
		i++
		return l, r.Scan(&l.TicketTypeID, &l.UnitPrice)
	})
	if err != nil {
		return Attempt{}, err
	}
	pr := orders.PriceOrder(lines, string(m), fc)
	if pr.Subtotal != o.Subtotal || pr.Discount != o.Discount || pr.ServiceFee != o.ServiceFee {
		return Attempt{}, fmt.Errorf("payments: order %s repriced differently (subtotal %d/%d, service fee %d/%d)",
			o.ID, pr.Subtotal, o.Subtotal, pr.ServiceFee, o.ServiceFee)
	}
	if (minAmt != nil && pr.Total < *minAmt) || (maxAmt != nil && pr.Total > *maxAmt) {
		return Attempt{}, methodUnavailable("AMOUNT_LIMIT")
	}
	if _, err := tx.Exec(ctx, `UPDATE orders SET payment_fee_amount = $2, total_amount = $3, pricing_locked = true,
        updated_at = now() WHERE id = $1`, o.ID, pr.PaymentFee, pr.Total); err != nil {
		return Attempt{}, err
	}
	var reqID *string
	if m == MethodMoMo {
		reqID = &attemptID
	}
	snapshot := map[string]any{"rulesVersion": pr.RulesVersion, "pricing": pr, "method": m, "fees": fc}
	if _, err := tx.Exec(ctx, `INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref,
        provider_request_id, amount, payment_fee_amount, provider_fee_estimate, pricing_snapshot, status, expires_at,
        provider_created_at, client_ip, user_agent)
      VALUES ($1, $2, $3, $4::payment_provider, $5, $6, $7, $8, $9, $10, $11, 'CREATED', $12, now(), $13, left($14, 500))
      ON CONFLICT (id) DO NOTHING`,
		attemptID, o.ID, seq, prov, string(m), orders.ProviderRef(attemptID), reqID, pr.Total, pr.PaymentFee,
		pr.ProviderFeeEstimate, snapshot, holdExp, nonEmpty(in.ClientIP), nonEmpty(in.UserAgent)); err != nil {
		return Attempt{}, err
	}
	if err := jobs.Enqueue(ctx, tx, QueueQuery, attemptID+":1", queryJob{AttemptID: attemptID, N: 1},
		time.Now().Add(queryOffsets[0])); err != nil {
		return Attempt{}, err
	}
	return lockOwn()
}
