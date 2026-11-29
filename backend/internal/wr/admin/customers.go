package admin

import (
	"context"
	"time"

	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// CustomerAdmin is identity's customer administration (plan services-split Task 8, cross-module row #14):
// the block and unblock of an account are identity's writes (customer status, its sessions, the state event,
// the blocklist marker, identity's audit). The waiting room keeps its own steps: its audit row and the
// revocation in the running sessions.
type CustomerAdmin interface {
	// Block answers the status before the block. An unknown or deleted customer is a 404 *Error.
	Block(ctx context.Context, customerID, reason, staffID string) (prev string, err error)
	// Unblock answers the status after it ("" restore: the one before the block).
	Unblock(ctx context.Context, customerID, reason, staffID string) (status string, err error)
}

// AdminWriteTimeout is the deadline of an identity admin write (plan "gRPC rules": 6 s; never retried).
const AdminWriteTimeout = 6 * time.Second

// GRPCCustomers is CustomerAdmin over identity's CustomerAdminService (caller waiting-room). The staff actor
// travels in the request and as x-dticket-actor. Errors keep identity's HTTP code (grpcx.HTTPError): NOT_FOUND
// 404, identity down or slow 503 SERVICE_UNAVAILABLE.
type GRPCCustomers struct {
	Client identityv1.CustomerAdminServiceClient
}

func (g GRPCCustomers) Block(ctx context.Context, cid, reason, staffID string) (string, error) {
	ctx, cancel := context.WithTimeout(grpcx.WithActor(ctx, staffID), AdminWriteTimeout)
	defer cancel()
	res, err := g.Client.BlockCustomer(ctx, &identityv1.BlockCustomerRequest{CustomerId: cid, Reason: reason,
		Actor: &commonv1.Actor{StaffId: staffID}})
	if err != nil {
		return "", grpcErr(err)
	}
	return res.GetPreviousStatus(), nil
}

func (g GRPCCustomers) Unblock(ctx context.Context, cid, reason, staffID string) (string, error) {
	ctx, cancel := context.WithTimeout(grpcx.WithActor(ctx, staffID), AdminWriteTimeout)
	defer cancel()
	res, err := g.Client.UnblockCustomer(ctx, &identityv1.UnblockCustomerRequest{CustomerId: cid, Reason: reason,
		Actor: &commonv1.Actor{StaffId: staffID}})
	if err != nil {
		return "", grpcErr(err)
	}
	return res.GetStatus(), nil
}

// grpcErr turns identity's answer into the admin's error envelope (same code and status as identity's).
func grpcErr(err error) error {
	st, code, _, details, _ := grpcx.HTTPError(err)
	if st == 0 || st >= 500 && code != "SERVICE_UNAVAILABLE" {
		return err // logged and answered 500 by the error filter
	}
	e := &Error{Code: code, Status: st}
	if len(details) > 0 {
		e.Details = details
	}
	return e
}
