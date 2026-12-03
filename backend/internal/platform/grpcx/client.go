package grpcx

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dticket/backend/internal/platform/tracing"
)

// ClientOptions configure Dial.
type ClientOptions struct {
	// Caller is this service's name, sent as x-dticket-caller (dev identity; prod uses the certificate).
	Caller string
	// TLS: the mTLS client config in prod; nil = plaintext (dev / compose).
	TLS *tls.Config
	// RetryReads are the idempotent read methods retried on UNAVAILABLE ("pkg.Service/Method", with or
	// without the leading "/", or "pkg.Service/*"); see ReadMethods. Every other method is never retried.
	RetryReads []string
}

// Retry policy of idempotent reads (plan "gRPC rules").
const retryPolicy = `{"maxAttempts":3,"initialBackoff":"0.05s","maxBackoff":"0.2s","backoffMultiplier":2,"retryableStatusCodes":["UNAVAILABLE"]}`

// ClientConnectParams bound the reconnect backoff: gRPC's default reaches 120 s between attempts, so a peer
// that restarted (rollout, HPA, pod kill) could stay unreachable from this client for minutes and every call
// fails UNAVAILABLE meanwhile. Capped at 3 s, a moved or restarted pod is found again within seconds.
var ClientConnectParams = grpc.ConnectParams{
	Backoff:           backoff.Config{BaseDelay: 200 * time.Millisecond, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 3 * time.Second},
	MinConnectTimeout: 2 * time.Second,
}

// Dial returns a client connection to target with the dticket client chain: otel (stats handler,
// propagates traceparent), x-dticket-caller and x-dticket-actor (WithActor) metadata, a refusal of calls
// without a deadline (every call sets one: plan "gRPC rules" deadlines), and the retry service config
// for RetryReads. The connection is lazy (grpc.NewClient): ctx is not used to connect.
func Dial(_ context.Context, target string, o ClientOptions) (*grpc.ClientConn, error) {
	sc, err := serviceConfig(o.RetryReads)
	if err != nil {
		return nil, err
	}
	creds := insecure.NewCredentials()
	if o.TLS != nil {
		creds = credentials.NewTLS(o.TLS)
	}
	caller := o.Caller
	return grpc.NewClient(target,
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(ClientKeepalive),
		grpc.WithConnectParams(ClientConnectParams),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithPropagators(tracing.Propagator()))),
		grpc.WithDefaultServiceConfig(sc),
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, inv grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			ctx, err := outgoing(ctx, method, caller)
			if err != nil {
				return err
			}
			err = inv(ctx, method, req, reply, cc, opts...)
			alertRefused(err, method, caller)
			return err
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, st grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			ctx, err := outgoing(ctx, method, caller)
			if err != nil {
				return nil, err
			}
			return st(ctx, desc, cc, method, opts...)
		}),
	)
}

// refusedPrefix starts the message of the server's allowlist refusal (server.go): told apart from a business
// PERMISSION_DENIED (ACCOUNT_BLOCKED …), which carries an ErrorInfo and its own message.
const refusedPrefix = "grpcx: caller "

// alertRefused logs alert=P1 when the server's allowlist refused this call: the client certificate's SAN (or
// the dev caller header) is not allowed for the method, a deployment error that otherwise degrades silently
// (e.g. the queue's blocklist refresh keeps its last set; final review I7). Reports whether it logged.
func alertRefused(err error, method, caller string) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.PermissionDenied || !strings.HasPrefix(st.Message(), refusedPrefix) {
		return false
	}
	slog.Default().Error("grpc call refused by the server's allowlist: check this service's certificate SAN and grpcx.Allowlist",
		"alert", "P1", "method", method, "caller", caller, "err", st.Message())
	return true
}

func outgoing(ctx context.Context, method, caller string) (context.Context, error) {
	if _, ok := ctx.Deadline(); !ok && !isInfraMethod(method) {
		return ctx, status.Errorf(codes.InvalidArgument, "grpcx: %s called without a deadline", method)
	}
	kv := []string{}
	if caller != "" {
		kv = append(kv, MDCaller, caller)
	}
	if a := outgoingActor(ctx); a != "" {
		kv = append(kv, MDActor, a)
	}
	if len(kv) > 0 {
		ctx = metadata.AppendToOutgoingContext(ctx, kv...)
	}
	return ctx, nil
}

type scName struct {
	Service string `json:"service"`
	Method  string `json:"method,omitempty"`
}

func serviceConfig(reads []string) (string, error) {
	names := make([]scName, 0, len(reads))
	for _, r := range reads {
		svc, m, ok := strings.Cut(strings.TrimPrefix(r, "/"), "/")
		if !ok || svc == "" || m == "" {
			return "", fmt.Errorf("grpcx: retry method %q is not pkg.Service/Method", r)
		}
		if m == "*" {
			m = ""
		}
		names = append(names, scName{Service: svc, Method: m})
	}
	if len(names) == 0 {
		return `{}`, nil
	}
	b, err := json.Marshal(names)
	if err != nil {
		return "", err
	}
	return `{"methodConfig":[{"name":` + string(b) + `,"retryPolicy":` + retryPolicy + `}]}`, nil
}

// readPrefixes name the idempotent reads (plan "gRPC rules"): retried on UNAVAILABLE.
var readPrefixes = []string{"Get", "List", "BatchGet", "Count"}

// ReadMethods lists the idempotent read methods of the services ("pkg.Service/Method" for each method
// named Get*, List*, BatchGet* or Count*), the usual ClientOptions.RetryReads.
func ReadMethods(descs ...grpc.ServiceDesc) []string {
	var out []string
	for _, d := range descs {
		for _, m := range d.Methods {
			for _, p := range readPrefixes {
				if strings.HasPrefix(m.MethodName, p) {
					out = append(out, d.ServiceName+"/"+m.MethodName)
					break
				}
			}
		}
	}
	return out
}
