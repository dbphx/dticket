package identity

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// ProfileServer is dticket.identity.v1.ProfileService over the customer table (plan services-split "Proto
// packages"). Callers (grpcx.Allowlist): commerce, catalog, notification, waiting-room. cmd/identity serves
// it (IDENTITY_GRPC_ADDR, :9021); in the api's IDENTITY_MODE=inprocess rollback the api registers it on its
// own gRPC server (API_GRPC_ADDR). Callers reach it only through a gRPC client, so where it runs is a
// deployment choice.
type ProfileServer struct {
	identityv1.UnimplementedProfileServiceServer
	DB Querier
}

// RegisterProfileService registers ProfileServer on s.
func RegisterProfileService(s grpc.ServiceRegistrar, db Querier) {
	identityv1.RegisterProfileServiceServer(s, &ProfileServer{DB: db})
}

// GetBuyerProfile implements identityv1.ProfileServiceServer: the customer's current state snapshot (the
// same fields and version as identity.customer.state). An unknown customer, or an id that is not a uuid,
// is NOT_FOUND.
func (s *ProfileServer) GetBuyerProfile(ctx context.Context, req *identityv1.GetBuyerProfileRequest) (*identityv1.GetBuyerProfileResponse, error) {
	if _, err := uuid.Parse(req.GetCustomerId()); err != nil {
		return nil, grpcx.Error("NOT_FOUND", nil, 0)
	}
	st, err := LoadState(ctx, s.DB, req.GetCustomerId())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, grpcx.Error("NOT_FOUND", nil, 0)
	}
	if err != nil {
		return nil, err
	}
	return &identityv1.GetBuyerProfileResponse{Profile: ProfileOf(st)}, nil
}

// ProfileOf is the BuyerProfile of a state snapshot.
func ProfileOf(st *eventsv1.CustomerState) *identityv1.BuyerProfile {
	return &identityv1.BuyerProfile{CustomerId: st.GetCustomerId(), Status: st.GetStatus(), PhoneVerified: st.GetPhoneVerified(),
		FullName: st.GetFullName(), Email: st.GetEmail(), Phone: st.GetPhone(), Version: st.GetVersion()}
}

// CustomerAdminServer is dticket.identity.v1.CustomerAdminService (callers: commerce, waiting-room).
type CustomerAdminServer struct {
	identityv1.UnimplementedCustomerAdminServiceServer
	Admin *Admin
}

// RegisterServices registers ProfileService and CustomerAdminService on s: the pool is identity's (search_path
// identity), rdb gets the blocklist marker of a block.
func RegisterServices(s grpc.ServiceRegistrar, admin *Admin) {
	identityv1.RegisterProfileServiceServer(s, &ProfileServer{DB: admin.Pool})
	identityv1.RegisterCustomerAdminServiceServer(s, &CustomerAdminServer{Admin: admin})
}

// staff is the actor of an admin call: the request's, else the x-dticket-actor metadata.
func staff(ctx context.Context, fromRequest string) string {
	if fromRequest != "" {
		return fromRequest
	}
	return grpcx.Actor(ctx)
}

func adminErr(err error) error {
	switch {
	case errors.Is(err, ErrCustomerNotFound):
		return grpcx.Error("NOT_FOUND", nil, 0)
	case errors.Is(err, ErrInvalidStatus):
		return grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"restoreStatus: " + err.Error()}}, 0)
	case errors.Is(err, errBadRequest):
		return grpcx.Error("BAD_REQUEST", nil, 0)
	}
	return err
}

// BlockCustomer implements identityv1.CustomerAdminServiceServer (Admin.Block).
func (s *CustomerAdminServer) BlockCustomer(ctx context.Context, req *identityv1.BlockCustomerRequest) (*identityv1.BlockCustomerResponse, error) {
	prev, err := s.Admin.Block(ctx, req.GetCustomerId(), req.GetReason(), staff(ctx, req.GetActor().GetStaffId()))
	if err != nil {
		return nil, adminErr(err)
	}
	return &identityv1.BlockCustomerResponse{PreviousStatus: prev}, nil
}

// UnblockCustomer implements identityv1.CustomerAdminServiceServer (Admin.Unblock).
func (s *CustomerAdminServer) UnblockCustomer(ctx context.Context, req *identityv1.UnblockCustomerRequest) (*identityv1.UnblockCustomerResponse, error) {
	st, err := s.Admin.Unblock(ctx, req.GetCustomerId(), req.GetRestoreStatus(), req.GetReason(), staff(ctx, req.GetActor().GetStaffId()))
	if err != nil {
		return nil, adminErr(err)
	}
	return &identityv1.UnblockCustomerResponse{Status: st}, nil
}

// ListLockedCustomers implements identityv1.CustomerAdminServiceServer (Admin.ListLocked).
func (s *CustomerAdminServer) ListLockedCustomers(ctx context.Context, req *identityv1.ListLockedCustomersRequest) (*identityv1.ListLockedCustomersResponse, error) {
	ids, next, err := s.Admin.ListLocked(ctx, req.GetPageToken(), int(req.GetPageSize()))
	if err != nil {
		return nil, adminErr(err)
	}
	return &identityv1.ListLockedCustomersResponse{CustomerIds: ids, NextPageToken: next}, nil
}

// GRPCServerOptions configure NewGRPCServer.
type GRPCServerOptions struct {
	Log *slog.Logger
	// Dev: plaintext, the caller from x-dticket-caller (grpcx.ServerOptions.Dev). Outside dev TLS is required.
	Dev   bool
	TLS   grpcx.TLSFiles
	Admin *Admin
	// Authz overrides grpcx.Allowlist (tests).
	Authz map[string][]string
}

// NewGRPCServer is identity's gRPC server (cmd/identity, :9021): ProfileService ← commerce, catalog,
// notification, waiting-room; CustomerAdminService ← commerce, waiting-room (grpcx.Allowlist; the caller is
// the client certificate's SAN outside dev). The caller serves it and sets its readiness.
func NewGRPCServer(o GRPCServerOptions) (*grpc.Server, error) {
	so := grpcx.ServerOptions{Name: "identity", Log: o.Log, Authz: o.Authz, Dev: o.Dev}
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
	RegisterServices(s, o.Admin)
	return s, nil
}
