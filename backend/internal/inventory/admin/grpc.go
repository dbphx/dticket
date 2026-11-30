package admin

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// Server is dticket.commerce.v1.InventoryAdminService and ReportService over a Service.
type Server struct {
	commercev1.UnimplementedInventoryAdminServiceServer
	commercev1.UnimplementedReportServiceServer
	Svc *Service
}

// grpcErr maps a command's error to the error contract: an *Error keeps its HTTP status, code, message and
// details (grpcx.ErrorStatus); buyers holding the sale rows past the lock timeout → ADMIN_BUSY_RETRY
// (Retry-After 2). Anything else stays as it is (INTERNAL: catalog answers 503, nothing changed on its side).
func grpcErr(err error) error {
	var e *Error
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &e):
		return grpcx.ErrorStatus(e.Status, e.Code, e.Msg, e.Details, 0)
	case errors.As(err, &pe) && (pe.Code == "55P03" || pe.Code == "57014"):
		return grpcx.Error("ADMIN_BUSY_RETRY", nil, 0)
	}
	return err
}

// SetCapacity implements commercev1.InventoryAdminServiceServer.
func (s *Server) SetCapacity(ctx context.Context, req *commercev1.SetCapacityRequest) (*commercev1.SetCapacityResponse, error) {
	inv, err := s.Svc.SetCapacity(ctx, req.GetTicketTypeId(), req.Capacity, req.InventoryBuckets)
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.SetCapacityResponse{Inventory: inv}, nil
}

// MaterializeSeats implements commercev1.InventoryAdminServiceServer.
func (s *Server) MaterializeSeats(ctx context.Context, req *commercev1.MaterializeSeatsRequest) (*commercev1.MaterializeSeatsResponse, error) {
	n, err := s.Svc.Materialize(ctx, req)
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.MaterializeSeatsResponse{Count: n}, nil
}

// AssignSeats implements commercev1.InventoryAdminServiceServer.
func (s *Server) AssignSeats(ctx context.Context, req *commercev1.AssignSeatsRequest) (*commercev1.AssignSeatsResponse, error) {
	updated, matched, err := s.Svc.Assign(ctx, req)
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.AssignSeatsResponse{Updated: updated, Matched: matched}, nil
}

// DeleteTicketType implements commercev1.InventoryAdminServiceServer.
func (s *Server) DeleteTicketType(ctx context.Context, req *commercev1.DeleteTicketTypeRequest) (*commercev1.DeleteTicketTypeResponse, error) {
	deleted, err := s.Svc.DeleteTicketType(ctx, req.GetTicketTypeId())
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.DeleteTicketTypeResponse{Deleted: deleted}, nil
}

// CountCommittedSeatsByVenue implements commercev1.InventoryAdminServiceServer.
func (s *Server) CountCommittedSeatsByVenue(ctx context.Context, req *commercev1.CountCommittedSeatsByVenueRequest) (*commercev1.CountCommittedSeatsByVenueResponse, error) {
	held, sold, err := s.Svc.CountCommittedSeatsByVenue(ctx, req.GetVenueId())
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.CountCommittedSeatsByVenueResponse{Held: held, Sold: sold}, nil
}

// GetInventory implements commercev1.InventoryAdminServiceServer.
func (s *Server) GetInventory(ctx context.Context, req *commercev1.GetInventoryRequest) (*commercev1.GetInventoryResponse, error) {
	out, err := s.Svc.GetInventory(ctx, req.GetShowIds())
	if err != nil {
		return nil, grpcErr(err)
	}
	return out, nil
}

// GetEventSales implements commercev1.ReportServiceServer.
func (s *Server) GetEventSales(ctx context.Context, req *commercev1.GetEventSalesRequest) (*commercev1.GetEventSalesResponse, error) {
	out, err := s.Svc.GetEventSales(ctx, req.GetEventIds())
	if err != nil {
		return nil, grpcErr(err)
	}
	return &commercev1.GetEventSalesResponse{Events: out}, nil
}

// Register adds InventoryAdminService and ReportService to a commerce gRPC server (allowlist: catalog).
func Register(s grpc.ServiceRegistrar, svc *Service) {
	srv := &Server{Svc: svc}
	commercev1.RegisterInventoryAdminServiceServer(s, srv)
	commercev1.RegisterReportServiceServer(s, srv)
}

// Local is an InventoryAdminService and ReportService client that calls the server in-process
// (INVENTORY_ADMIN=inprocess, the rollback while catalog and commerce share the binary). Its errors are the
// server's, so catalog maps them as it maps the gRPC client's.
type Local struct{ s *Server }

// NewLocal is the in-process client of svc.
func NewLocal(svc *Service) Local { return Local{&Server{Svc: svc}} }

var (
	_ commercev1.InventoryAdminServiceClient = Local{}
	_ commercev1.ReportServiceClient         = Local{}
)

func (l Local) SetCapacity(ctx context.Context, in *commercev1.SetCapacityRequest, _ ...grpc.CallOption) (*commercev1.SetCapacityResponse, error) {
	return l.s.SetCapacity(ctx, in)
}

func (l Local) MaterializeSeats(ctx context.Context, in *commercev1.MaterializeSeatsRequest, _ ...grpc.CallOption) (*commercev1.MaterializeSeatsResponse, error) {
	return l.s.MaterializeSeats(ctx, in)
}

func (l Local) AssignSeats(ctx context.Context, in *commercev1.AssignSeatsRequest, _ ...grpc.CallOption) (*commercev1.AssignSeatsResponse, error) {
	return l.s.AssignSeats(ctx, in)
}

func (l Local) DeleteTicketType(ctx context.Context, in *commercev1.DeleteTicketTypeRequest, _ ...grpc.CallOption) (*commercev1.DeleteTicketTypeResponse, error) {
	return l.s.DeleteTicketType(ctx, in)
}

func (l Local) CountCommittedSeatsByVenue(ctx context.Context, in *commercev1.CountCommittedSeatsByVenueRequest, _ ...grpc.CallOption) (*commercev1.CountCommittedSeatsByVenueResponse, error) {
	return l.s.CountCommittedSeatsByVenue(ctx, in)
}

func (l Local) GetInventory(ctx context.Context, in *commercev1.GetInventoryRequest, _ ...grpc.CallOption) (*commercev1.GetInventoryResponse, error) {
	return l.s.GetInventory(ctx, in)
}

func (l Local) GetEventSales(ctx context.Context, in *commercev1.GetEventSalesRequest, _ ...grpc.CallOption) (*commercev1.GetEventSalesResponse, error) {
	return l.s.GetEventSales(ctx, in)
}
