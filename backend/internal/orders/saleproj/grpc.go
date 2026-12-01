package saleproj

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// SaleStateServer is dticket.commerce.v1.SaleStateService over Commands.
type SaleStateServer struct {
	commercev1.UnimplementedSaleStateServiceServer
	Commands *Commands
}

// StopSale implements commercev1.SaleStateServiceServer.
func (s *SaleStateServer) StopSale(ctx context.Context, req *commercev1.StopSaleRequest) (*commercev1.StopSaleResponse, error) {
	changed, err := s.Commands.StopSale(ctx, req.GetEventId())
	return &commercev1.StopSaleResponse{Changed: changed}, commandErr(err)
}

// ResumeSale implements commercev1.SaleStateServiceServer.
func (s *SaleStateServer) ResumeSale(ctx context.Context, req *commercev1.ResumeSaleRequest) (*commercev1.ResumeSaleResponse, error) {
	changed, err := s.Commands.ResumeSale(ctx, req.GetEventId())
	return &commercev1.ResumeSaleResponse{Changed: changed}, commandErr(err)
}

// CancelEvent implements commercev1.SaleStateServiceServer.
func (s *SaleStateServer) CancelEvent(ctx context.Context, req *commercev1.CancelEventRequest) (*commercev1.CancelEventResponse, error) {
	changed, err := s.Commands.CancelEvent(ctx, req.GetEventId(), req.GetShowIds())
	return &commercev1.CancelEventResponse{Changed: changed}, commandErr(err)
}

// CancelShow implements commercev1.SaleStateServiceServer.
func (s *SaleStateServer) CancelShow(ctx context.Context, req *commercev1.CancelShowRequest) (*commercev1.CancelShowResponse, error) {
	changed, err := s.Commands.CancelShow(ctx, req.GetEventId(), req.GetShowId(), req.GetCancelEvent())
	return &commercev1.CancelShowResponse{Changed: changed}, commandErr(err)
}

// commandErr maps a command's error to the error contract (grpcx reasons): buyers holding the rows past
// lock_timeout → ADMIN_BUSY_RETRY, a cancelled event → INVALID_STATE_TRANSITION, a bad id → VALIDATION_FAILED.
// Anything else stays as it is (INTERNAL / UNKNOWN: catalog answers 503, nothing changed on its side).
func commandErr(err error) error {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pe) && (pe.Code == "55P03" || pe.Code == "57014"):
		return grpcx.Error("ADMIN_BUSY_RETRY", nil, 0)
	case errors.Is(err, ErrEventCancelled):
		return grpcx.Error("INVALID_STATE_TRANSITION", map[string]any{"from": "CANCELLED"}, 0)
	case errors.Is(err, ErrInvalidID):
		return grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{err.Error()}}, 0)
	}
	return err
}

// SaleControlServer is dticket.commerce.v1.SaleControlService: ApplyEventState over the same apply as the
// Kafka consumer.
type SaleControlServer struct {
	commercev1.UnimplementedSaleControlServiceServer
	Pool *pgxpool.Pool
}

// ApplyEventState implements commercev1.SaleControlServiceServer.
func (s *SaleControlServer) ApplyEventState(ctx context.Context, req *commercev1.ApplyEventStateRequest) (*commercev1.ApplyEventStateResponse, error) {
	st := req.GetState()
	if st == nil || validIDs(st.GetEventId()) != nil || st.GetVersion() <= 0 || st.GetStatus() == "" {
		return nil, grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"state: event_id, version and status are required"}}, 0)
	}
	for _, sh := range st.GetShows() {
		if validIDs(sh.GetShowId()) != nil || sh.GetStartsAt() == nil {
			return nil, grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"state.shows: show_id and starts_at are required"}}, 0)
		}
	}
	if badTicketTypes(st) {
		return nil, grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"state.shows.ticket_types: id, mode, sale window and a GA initial capacity are required"}}, 0)
	}
	r, err := ApplyEventState(ctx, s.Pool, st)
	if err != nil {
		return nil, commandErr(err)
	}
	return &commercev1.ApplyEventStateResponse{AppliedVersion: r.Version, AlreadyApplied: r.AlreadyApplied}, nil
}

// MaxAppliedVersions bounds one GetAppliedVersions request.
const MaxAppliedVersions = 200

// GetAppliedVersions implements commercev1.SaleControlServiceServer: sale_event.version per known event, with
// commerce's sale state of it (stopped, cancelled, cancelled shows) for catalog's drift check.
func (s *SaleControlServer) GetAppliedVersions(ctx context.Context, req *commercev1.GetAppliedVersionsRequest) (*commercev1.GetAppliedVersionsResponse, error) {
	ids := req.GetEventIds()
	if len(ids) > MaxAppliedVersions || validIDs(ids...) != nil {
		return nil, grpcx.Error("VALIDATION_FAILED", map[string]any{"issues": []string{"event_ids: at most 200 uuids"}}, 0)
	}
	out := &commercev1.GetAppliedVersionsResponse{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT e.id::text, e.version, e.sale_stopped, e.cancelled,
         coalesce((SELECT array_agg(sh.id::text ORDER BY sh.id) FROM sale_show sh
           WHERE sh.event_id = e.id AND sh.status = 'CANCELLED'), '{}')
       FROM sale_event e WHERE e.id = ANY($1::uuid[]) ORDER BY e.id`, ids)
	if err != nil {
		return nil, err
	}
	var id string
	var v int64
	var stopped, cancelled bool
	var shows []string
	_, err = pgx.ForEachRow(rows, []any{&id, &v, &stopped, &cancelled, &shows}, func() error {
		out.Versions = append(out.Versions, &commercev1.AppliedVersion{EventId: id, Version: v, SaleStopped: stopped,
			Cancelled: cancelled, CancelledShowIds: append([]string(nil), shows...)})
		return nil
	})
	return out, err
}

// Register adds SaleStateService and SaleControlService to a commerce gRPC server (allowlist: catalog).
func Register(s grpc.ServiceRegistrar, pool *pgxpool.Pool, log *slog.Logger) {
	commercev1.RegisterSaleStateServiceServer(s, &SaleStateServer{Commands: &Commands{Pool: pool, Log: log}})
	commercev1.RegisterSaleControlServiceServer(s, &SaleControlServer{Pool: pool})
}

// LocalSaleState is a SaleStateService client that calls the server in-process (catalog and commerce in one
// binary until Task 12, which swaps in commercev1.NewSaleStateServiceClient on a gRPC connection). Errors are
// the server's, so catalog maps them the same way in both cases.
func LocalSaleState(pool *pgxpool.Pool, log *slog.Logger) commercev1.SaleStateServiceClient {
	return localSaleState{&SaleStateServer{Commands: &Commands{Pool: pool, Log: log}}}
}

type localSaleState struct{ s *SaleStateServer }

func (l localSaleState) StopSale(ctx context.Context, in *commercev1.StopSaleRequest, _ ...grpc.CallOption) (*commercev1.StopSaleResponse, error) {
	return l.s.StopSale(ctx, in)
}

func (l localSaleState) ResumeSale(ctx context.Context, in *commercev1.ResumeSaleRequest, _ ...grpc.CallOption) (*commercev1.ResumeSaleResponse, error) {
	return l.s.ResumeSale(ctx, in)
}

func (l localSaleState) CancelEvent(ctx context.Context, in *commercev1.CancelEventRequest, _ ...grpc.CallOption) (*commercev1.CancelEventResponse, error) {
	return l.s.CancelEvent(ctx, in)
}

func (l localSaleState) CancelShow(ctx context.Context, in *commercev1.CancelShowRequest, _ ...grpc.CallOption) (*commercev1.CancelShowResponse, error) {
	return l.s.CancelShow(ctx, in)
}

// LocalSaleControl is a SaleControlService client that calls the server in-process (catalog's push of a
// snapshot after its commit; Task 12 swaps in commercev1.NewSaleControlServiceClient).
func LocalSaleControl(pool *pgxpool.Pool) commercev1.SaleControlServiceClient {
	return localSaleControl{&SaleControlServer{Pool: pool}}
}

type localSaleControl struct{ s *SaleControlServer }

func (l localSaleControl) GetAppliedVersions(ctx context.Context, in *commercev1.GetAppliedVersionsRequest, _ ...grpc.CallOption) (*commercev1.GetAppliedVersionsResponse, error) {
	return l.s.GetAppliedVersions(ctx, in)
}

func (l localSaleControl) ApplyEventState(ctx context.Context, in *commercev1.ApplyEventStateRequest, _ ...grpc.CallOption) (*commercev1.ApplyEventStateResponse, error) {
	return l.s.ApplyEventState(ctx, in)
}
