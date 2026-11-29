package identity

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// ProfileServer is dticket.identity.v1.ProfileService over the customer table (plan services-split "Proto
// packages"). Callers (grpcx.Allowlist): commerce, catalog, notification, waiting-room. Until identity runs
// as its own service (Task 8) the api registers it on its gRPC server (API_GRPC_ADDR); commerce reaches it
// only through the gRPC client, so moving it is a deployment change.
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
