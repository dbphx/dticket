package grpcx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/keepalive"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	"github.com/dticket/backend/internal/platform/tracing"
)

// ServerOptions configure NewServer.
type ServerOptions struct {
	// Name is the service name (logs).
	Name string
	Log  *slog.Logger
	// Authz is the caller allowlist (map[fullMethod][]caller, "/pkg.Service/*" for a whole service);
	// usually Allowlist.
	Authz map[string][]string
	// TLS: mTLS in prod (the caller is the client certificate's SAN). nil = plaintext (dev / compose on
	// the internal network, gRPC ports unpublished).
	TLS *tls.Config
	// Dev relaxes the server for dev / compose: the caller is the x-dticket-caller header and a refused
	// caller is only logged, a call without a deadline is accepted, and reflection is registered. Off
	// (prod) a refused or unknown caller gets PERMISSION_DENIED and a call without a deadline
	// INVALID_ARGUMENT.
	Dev bool
}

// Server limits (explicit, not grpc-go defaults that may move).
const (
	MaxRecvMsgSize       = 4 << 20
	MaxConcurrentStreams = 1000
)

// Keepalive: clients ping at most every 30 s (ClientKeepalive); the server tolerates pings down to 10 s,
// pings an idle transport after 60 s and closes connections idle for 5 min.
var (
	serverKeepaliveEnforcement = keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}
	serverKeepalive            = keepalive.ServerParameters{MaxConnectionIdle: 5 * time.Minute, Time: 60 * time.Second, Timeout: 10 * time.Second}
	// ClientKeepalive is the client side of the policy above (Dial).
	ClientKeepalive = keepalive.ClientParameters{Time: 30 * time.Second, Timeout: 10 * time.Second, PermitWithoutStream: true}
)

// WatchInterval is how often a grpc.health.v1 Watch("") re-evaluates readiness.
var WatchInterval = 5 * time.Second

// NewServer returns a gRPC server with the dticket interceptor chain, in order: recovery → otel (stats
// handler, propagates traceparent) → deadline check → caller identity → authz allowlist → logging
// (method, code, duration, caller) → error mapping (a non-status error becomes INTERNAL, its text only
// in the log). grpc.health.v1 is registered (readiness: SetReadiness / health.Registry.GRPC), and
// reflection in dev only. The caller registers its services and calls Serve.
//
// Outside dev it refuses (panics at startup) a configuration that cannot authenticate callers: no TLS,
// or a TLS config without ClientAuth RequireAndVerifyClientCert.
func NewServer(o ServerOptions) *grpc.Server {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("grpc_server", o.Name)
	if !o.Dev && (o.TLS == nil || o.TLS.ClientAuth != tls.RequireAndVerifyClientCert) {
		panic("grpcx: server " + o.Name + " outside dev needs mTLS (TLS with ClientAuth RequireAndVerifyClientCert)")
	}
	c := chain{log: log, authz: o.Authz, dev: o.Dev}
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxRecvMsgSize),
		grpc.MaxConcurrentStreams(MaxConcurrentStreams),
		grpc.KeepaliveEnforcementPolicy(serverKeepaliveEnforcement),
		grpc.KeepaliveParams(serverKeepalive),
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithPropagators(tracing.Propagator()),
			otelgrpc.WithFilter(filters.Not(filters.HealthCheck())))),
		grpc.ChainUnaryInterceptor(c.recoverUnary, c.deadlineUnary, c.identityUnary, c.authzUnary, c.logUnary, c.mapUnary),
		grpc.ChainStreamInterceptor(c.recoverStream, c.deadlineStream, c.identityStream, c.authzStream, c.logStream, c.mapStream),
	}
	if o.TLS != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(o.TLS)))
	}
	s := grpc.NewServer(opts...)
	hs := &healthService{Server: health.NewServer()}
	healthServices.Store(s, hs)
	healthpb.RegisterHealthServer(s, hs)
	if o.Dev {
		reflection.Register(s)
	}
	return s
}

// healthServices maps a NewServer server to its health service (SetReadiness).
var healthServices sync.Map // *grpc.Server → *healthService

// healthService is grpc.health.v1: List / Watch of the stock server, and Check of the overall service
// ("") answers the readiness function when one is set.
type healthService struct {
	*health.Server
	mu    sync.RWMutex
	ready func(context.Context) error
}

func (h *healthService) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	h.mu.RLock()
	ready := h.ready
	h.mu.RUnlock()
	if req.GetService() == "" && ready != nil {
		if ready(ctx) != nil {
			return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_NOT_SERVING}, nil
		}
		return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
	}
	return h.Server.Check(ctx, req)
}

// Watch of the overall service ("") follows the readiness function: the current status at once, then
// every change, re-evaluated every WatchInterval. Other services: the stock server.
func (h *healthService) Watch(req *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	h.mu.RLock()
	ready := h.ready
	h.mu.RUnlock()
	if req.GetService() != "" || ready == nil {
		return h.Server.Watch(req, stream)
	}
	ctx := stream.Context()
	t := time.NewTicker(WatchInterval)
	defer t.Stop()
	last := healthpb.HealthCheckResponse_SERVICE_UNKNOWN
	for {
		st := healthpb.HealthCheckResponse_SERVING
		if ready(ctx) != nil {
			st = healthpb.HealthCheckResponse_NOT_SERVING
		}
		if st != last {
			if err := stream.Send(&healthpb.HealthCheckResponse{Status: st}); err != nil {
				return err
			}
			last = st
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-t.C:
		}
	}
}

// SetReadiness makes grpc.health.v1 Check("") of s (a NewServer server) answer ready: SERVING when it
// returns nil, NOT_SERVING otherwise. It reports false for a server NewServer did not build.
func SetReadiness(s *grpc.Server, ready func(context.Context) error) bool {
	v, ok := healthServices.Load(s)
	if !ok {
		return false
	}
	hs := v.(*healthService)
	hs.mu.Lock()
	hs.ready = ready
	hs.mu.Unlock()
	return true
}

type chain struct {
	log   *slog.Logger
	authz map[string][]string
	dev   bool
}

func (c chain) recovered(method string, rec any) error {
	c.log.Error("grpc panic", "method", method, "err", fmt.Sprint(rec), "stack", string(debug.Stack()))
	return Error("INTERNAL", nil, 0)
}

func (c chain) recoverUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			resp, err = nil, c.recovered(info.FullMethod, rec)
		}
	}()
	return h(ctx, req)
}

func (c chain) recoverStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = c.recovered(info.FullMethod, rec)
		}
	}()
	return h(srv, ss)
}

// checkDeadline: outside dev every call (but health / reflection) must carry a deadline.
func (c chain) checkDeadline(ctx context.Context, method string) error {
	if c.dev || isInfraMethod(method) {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		return status.Error(codes.InvalidArgument, "grpcx: call without a deadline")
	}
	return nil
}

func (c chain) deadlineUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if err := c.checkDeadline(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return h(ctx, req)
}

func (c chain) deadlineStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	if err := c.checkDeadline(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return h(srv, ss)
}

// identify is the caller of ctx: the verified client certificate's first DNS SAN when the connection is
// mTLS, else (dev only) the x-dticket-caller header. Outside dev a header alone identifies nobody.
func (c chain) identify(ctx context.Context, method string) string {
	header := firstMD(ctx, MDCaller)
	san := peerSAN(ctx)
	if san != "" {
		if header != "" && header != san {
			c.log.Warn("grpc caller header differs from the certificate", "method", method, "san", san, "header", header)
		}
		return san
	}
	if c.dev {
		return header
	}
	return ""
}

func peerSAN(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.AuthInfo == nil {
		return ""
	}
	ti, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.VerifiedChains) == 0 || len(ti.State.VerifiedChains[0]) == 0 {
		return ""
	}
	if names := ti.State.VerifiedChains[0][0].DNSNames; len(names) > 0 {
		return names[0]
	}
	return ""
}

func (c chain) identityUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	return h(withCaller(ctx, c.identify(ctx, info.FullMethod)), req)
}

func (c chain) identityStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	ctx := withCaller(ss.Context(), c.identify(ss.Context(), info.FullMethod))
	return h(srv, &ctxStream{ServerStream: ss, ctx: ctx})
}

func (c chain) checkAuthz(ctx context.Context, method string) error {
	caller := Caller(ctx)
	if allowed(c.authz, method, caller) {
		return nil
	}
	if c.dev {
		c.log.Warn("grpc caller not in the allowlist (dev: allowed)", "method", method, "caller", caller)
		return nil
	}
	c.log.Warn("grpc caller refused", "method", method, "caller", caller)
	return status.Errorf(codes.PermissionDenied, "grpcx: caller %q may not call %s", caller, method)
}

func (c chain) authzUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	if err := c.checkAuthz(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return h(ctx, req)
}

func (c chain) authzStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	if err := c.checkAuthz(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return h(srv, ss)
}

func (c chain) logCall(ctx context.Context, method string, start time.Time, err error) {
	if isInfraMethod(method) && err == nil {
		return
	}
	c.log.Info("grpc", "method", method, "code", status.Code(err).String(), "ms", time.Since(start).Milliseconds(),
		"caller", Caller(ctx))
}

func (c chain) logUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := h(ctx, req)
	c.logCall(ctx, info.FullMethod, start, err)
	return resp, err
}

func (c chain) logStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	start := time.Now()
	err := h(srv, ss)
	c.logCall(ss.Context(), info.FullMethod, start, err)
	return err
}

// mapErr keeps a status error, turns a context error into its status, and anything else into INTERNAL
// (the text only in the log: internals never cross a hop).
func (c chain) mapErr(method string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return status.FromContextError(err).Err()
	}
	c.log.Error("grpc handler failed", "method", method, "err", err.Error())
	return Error("INTERNAL", nil, 0)
}

func (c chain) mapUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	resp, err := h(ctx, req)
	return resp, c.mapErr(info.FullMethod, err)
}

func (c chain) mapStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	return c.mapErr(info.FullMethod, h(srv, ss))
}

type ctxStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *ctxStream) Context() context.Context { return s.ctx }
