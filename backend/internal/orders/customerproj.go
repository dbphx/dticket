package orders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/metrics"
)

// Buyer is the customer snapshot taken at order time (02 §1.2 buyer_*): nil = absent.
type Buyer struct {
	Name, Email, Phone *string
}

type buyer = Buyer

// CustomerStatus is what the create route decides on: the customer_status value ("" = no such customer)
// and whether the phone is verified.
type CustomerStatus struct {
	Status        string
	PhoneVerified bool
}

// CustomerSource reads the buyer of POST /v1/me/orders (the authority for a block and for phone
// verification, and the buyer snapshot). tokenVersion is the access token's cv claim (0 = absent). An error
// means the answer is unknown: the route fails closed (503 SERVICE_UNAVAILABLE), it never guesses.
type CustomerSource interface {
	Get(ctx context.Context, customerID string, tokenVersion int64) (Buyer, CustomerStatus, error)
}

// TableSource reads identity's customer row directly (CUSTOMER_SOURCE=table: the read before the projection,
// kept as the rollback). The table is identity's (schema identity since 00022): the api's role needs
// migrations/ops/grant-identity-to-commerce.sql when it is not the owner.
type TableSource struct{ Pool *pgxpool.Pool }

// Get implements CustomerSource. A missing row is CustomerStatus{} without error.
func (s TableSource) Get(ctx context.Context, customerID string, _ int64) (Buyer, CustomerStatus, error) {
	var b Buyer
	var st CustomerStatus
	if _, err := uuid.Parse(customerID); err != nil {
		return b, st, nil
	}
	err := s.Pool.QueryRow(ctx, `SELECT status, phone_verified_at IS NOT NULL, full_name, COALESCE(contact_email, email)::text, phone
              FROM identity.customer WHERE id = $1`, customerID).Scan(&st.Status, &st.PhoneVerified, &b.Name, &b.Email, &b.Phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return Buyer{}, CustomerStatus{}, nil
	}
	return b, st, err
}

// ProfileTimeout is the deadline of the GetBuyerProfile fallback (plan "gRPC rules": profile reads 300 ms;
// the client retries UNAVAILABLE inside it).
const ProfileTimeout = 300 * time.Millisecond

// ProjectionSource reads commerce.customer_proj (CUSTOMER_SOURCE=projection): one indexed read on the buy
// path's own database, as the customer read was before. The row is used when its version is at least the
// token's cv. Otherwise (no row yet, or a row older than a change the token was minted after: the buyer
// verified the phone or completed the profile less than the relay lag ago) it asks identity
// (ProfileService.GetBuyerProfile, ProfileTimeout), counts it in dticket_customer_proj_fallback_total and
// stores the answer in the projection (version guard). identity unreachable on a fallback = an error (503):
// no order for a customer whose state is unknown.
//
// Blocks: a block bumps the customer's version and its event updates the row within the relay lag. A token
// minted before the block carries the older cv, so it does not force a fallback; in that window the block is
// enforced in front of this read by BuyerAuth (the identity Redis marker, PG locked set as its fallback), and
// identity mints no new token for a locked customer (refresh refuses). A token minted after an unblock
// carries the new cv, so a row that still says locked is re-read from identity.
type ProjectionSource struct {
	Pool     *pgxpool.Pool
	Profiles identityv1.ProfileServiceClient
	Timeout  time.Duration // 0 = ProfileTimeout
	Log      *slog.Logger
}

// fallback counters (dticket_customer_proj_fallback_total{reason}, dticket_customer_proj_fallback_errors_total)
var (
	fallbackMiss, fallbackStale, fallbackErrors atomic.Int64
)

func init() {
	metrics.LabeledCounterFunc("dticket_customer_proj_fallback_total",
		"Customer reads of POST /v1/me/orders that the projection could not answer and asked identity (GetBuyerProfile): reason miss (no row) or stale (row older than the token's cv).",
		"reason", func(emit func(string, float64)) {
			emit("miss", float64(fallbackMiss.Load()))
			emit("stale", float64(fallbackStale.Load()))
		})
	metrics.CounterFunc("dticket_customer_proj_fallback_errors_total",
		"GetBuyerProfile fallbacks that failed (identity unreachable or slow): the order was refused with 503.",
		func() float64 { return float64(fallbackErrors.Load()) })
}

// ProjectionFallbacks is the value of dticket_customer_proj_fallback_total (both reasons; tests).
func ProjectionFallbacks() int64 { return fallbackMiss.Load() + fallbackStale.Load() }

// Get implements CustomerSource.
func (s *ProjectionSource) Get(ctx context.Context, customerID string, tokenVersion int64) (Buyer, CustomerStatus, error) {
	if _, err := uuid.Parse(customerID); err != nil {
		return Buyer{}, CustomerStatus{}, nil
	}
	var b Buyer
	var st CustomerStatus
	var version int64
	err := s.Pool.QueryRow(ctx, `SELECT status, phone_verified, full_name, email, phone, version FROM commerce.customer_proj
		WHERE customer_id = $1`, customerID).Scan(&st.Status, &st.PhoneVerified, &b.Name, &b.Email, &b.Phone, &version)
	switch {
	case err == nil && version >= tokenVersion:
		return b, st, nil
	case err == nil:
		fallbackStale.Add(1)
	case errors.Is(err, pgx.ErrNoRows):
		fallbackMiss.Add(1)
	default:
		return Buyer{}, CustomerStatus{}, fmt.Errorf("customer_proj: %w", err)
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = ProfileTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := s.Profiles.GetBuyerProfile(cctx, &identityv1.GetBuyerProfileRequest{CustomerId: customerID})
	if status.Code(err) == codes.NotFound {
		return Buyer{}, CustomerStatus{}, nil
	}
	if err != nil {
		fallbackErrors.Add(1)
		return Buyer{}, CustomerStatus{}, fmt.Errorf("identity GetBuyerProfile: %w", err)
	}
	p := resp.GetProfile()
	if p.GetCustomerId() != customerID {
		fallbackErrors.Add(1)
		return Buyer{}, CustomerStatus{}, fmt.Errorf("identity GetBuyerProfile: answered for another customer")
	}
	state := &eventsv1.CustomerState{CustomerId: p.GetCustomerId(), Version: p.GetVersion(), Status: p.GetStatus(),
		PhoneVerified: p.GetPhoneVerified(), FullName: p.GetFullName(), Email: p.GetEmail(), Phone: p.GetPhone()}
	// the answer is identity's, current: it decides even when storing it fails (the next order asks again)
	if _, err := ApplyCustomerState(ctx, s.Pool, state); err != nil && s.Log != nil {
		s.Log.Warn("customer_proj: fallback answer not stored", "customer_id", customerID, "err", err.Error())
	}
	return buyerOf(state), CustomerStatus{Status: state.GetStatus(), PhoneVerified: state.GetPhoneVerified()}, nil
}

func buyerOf(st *eventsv1.CustomerState) Buyer {
	opt := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	return Buyer{Name: opt(st.GetFullName()), Email: opt(st.GetEmail()), Phone: opt(st.GetPhone())}
}

// Execer is a pool, a connection or a transaction.
type Execer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ApplyCustomerState stores st in commerce.customer_proj when it is newer than the row (version guard: an
// older or equal version, a redelivery or a fallback answer racing the event, changes nothing). applied
// reports whether the row changed. Empty strings are stored as NULL.
func ApplyCustomerState(ctx context.Context, db Execer, st *eventsv1.CustomerState) (applied bool, err error) {
	var n int
	err = db.QueryRow(ctx, `WITH up AS (
		INSERT INTO commerce.customer_proj AS p (customer_id, status, phone_verified, full_name, email, phone, version, applied_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), $7, now())
		ON CONFLICT (customer_id) DO UPDATE SET status = EXCLUDED.status, phone_verified = EXCLUDED.phone_verified,
			full_name = EXCLUDED.full_name, email = EXCLUDED.email, phone = EXCLUDED.phone, version = EXCLUDED.version,
			applied_at = EXCLUDED.applied_at
		WHERE p.version < EXCLUDED.version
		RETURNING 1)
		SELECT count(*) FROM up`, st.GetCustomerId(), st.GetStatus(), st.GetPhoneVerified(), st.GetFullName(), st.GetEmail(),
		st.GetPhone(), st.GetVersion()).Scan(&n)
	return n > 0, err
}

// Customer projection consumer (plan services-split, Consumer groups: commerce.customer-projection).
const (
	CustomerProjectionGroup = "commerce.customer-projection"
	TopicCustomerState      = "dticket.identity.customer-state.v1"
)

var stateUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// CustomerProjection applies identity.customer.state to commerce.customer_proj. The group blocks on a
// failing record (no DLQ, alert P1): skipping a state could skip a block.
type CustomerProjection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group.
func (c *CustomerProjection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: CustomerProjectionGroup, Topics: []string{TopicCustomerState},
		Blocking: true, Handle: c.Handle, Log: c.Log}
}

// Handle applies one record (version guard: idempotent, a replay of an older state changes nothing). A
// payload that does not decode, or a state of another customer than the key, is kafkax.ErrPermanent (the
// partition blocks: fix and replay, never skip).
func (c *CustomerProjection) Handle(ctx context.Context, r kafkax.Record) error {
	if t := r.EventType(); t != "" && t != "identity.customer.state" {
		return nil
	}
	var st eventsv1.CustomerState
	if err := stateUnmarshal.Unmarshal(r.Value, &st); err != nil {
		return fmt.Errorf("customer projection: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
	}
	if _, err := uuid.Parse(st.GetCustomerId()); err != nil || st.GetCustomerId() != r.Key || st.GetVersion() <= 0 || st.GetStatus() == "" {
		return fmt.Errorf("customer projection: state of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
	}
	_, err := ApplyCustomerState(ctx, c.Pool, &st)
	return err
}
