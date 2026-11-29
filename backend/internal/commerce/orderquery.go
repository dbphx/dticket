// Package commerce is the commerce service's gRPC surface (plan services-split, "Proto packages",
// dticket.commerce.v1). Until the monolith becomes cmd/commerce (Task 12) the api serves it on its internal
// gRPC port (API_GRPC_ADDR, default :9023).
package commerce

import (
	"context"
	"errors"
	"log/slog"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// OrderStatusReader reads an order's status and event. An unknown order is grpcx.Error("ORDER_NOT_FOUND").
type OrderStatusReader interface {
	OrderStatus(ctx context.Context, orderID string) (status, eventID string, err error)
}

// PGOrders reads the orders table of its pool (the api's: public.orders until Task 12).
type PGOrders struct{ Pool *pgxpool.Pool }

// OrderStatus implements OrderStatusReader.
func (o PGOrders) OrderStatus(ctx context.Context, orderID string) (string, string, error) {
	if !uuidRe.MatchString(orderID) {
		return "", "", grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"orderId: invalid format"}}, 0)
	}
	var status, eventID string
	err := o.Pool.QueryRow(ctx, `SELECT status::text, event_id::text FROM orders WHERE id = $1`, orderID).Scan(&status, &eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", grpcx.Error("ORDER_NOT_FOUND", nil, 0)
	}
	return status, eventID, err
}

// OrderQueryServer is dticket.commerce.v1.OrderQueryService.
type OrderQueryServer struct {
	commercev1.UnimplementedOrderQueryServiceServer
	Orders OrderStatusReader
}

// GetOrderStatus implements commercev1.OrderQueryServiceServer.
func (s *OrderQueryServer) GetOrderStatus(ctx context.Context, req *commercev1.GetOrderStatusRequest) (*commercev1.GetOrderStatusResponse, error) {
	status, eventID, err := s.Orders.OrderStatus(ctx, req.GetOrderId())
	if err != nil {
		return nil, err
	}
	return &commercev1.GetOrderStatusResponse{Status: status, EventId: eventID}, nil
}

// ServerOptions configure NewGRPCServer.
type ServerOptions struct {
	Log *slog.Logger
	// Dev: plaintext, the caller from x-dticket-caller (grpcx.ServerOptions.Dev). Outside dev TLS is required.
	Dev bool
	TLS grpcx.TLSFiles
	// Orders answers OrderQueryService.
	Orders OrderStatusReader
	// Authz overrides grpcx.Allowlist (tests).
	Authz map[string][]string
	// Register adds more services to the same server: identity's ProfileService while identity runs in the
	// api (identity.RegisterProfileService; Task 8 moves it to cmd/identity on its own port). The allowlist
	// covers them (ProfileService ← commerce, catalog, notification, waiting-room).
	Register []func(grpc.ServiceRegistrar)
}

// NewGRPCServer is the commerce gRPC server with its services registered (grpcx chain: deadline, caller,
// allowlist: OrderQueryService ← notification). The caller serves it and sets its readiness.
func NewGRPCServer(o ServerOptions) (*grpc.Server, error) {
	so := grpcx.ServerOptions{Name: "commerce", Log: o.Log, Authz: o.Authz, Dev: o.Dev}
	if so.Authz == nil {
		so.Authz = grpcx.Allowlist
	}
	if o.TLS.Set() || !o.Dev {
		cfg, err := grpcx.ServerTLS(o.TLS)
		if err != nil {
			return nil, err
		}
		so.TLS = cfg
	}
	s := grpcx.NewServer(so)
	commercev1.RegisterOrderQueryServiceServer(s, &OrderQueryServer{Orders: o.Orders})
	for _, r := range o.Register {
		r(s)
	}
	return s, nil
}
