package notification

import (
	"context"
	"time"

	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// OrderStatusTimeout is the deadline of GetOrderStatus (plan "gRPC rules": status reads 300 ms; the retries
// on UNAVAILABLE run inside it).
const OrderStatusTimeout = 300 * time.Millisecond

// CommerceOrders is admin.OrderSource over commerce.v1.OrderQueryService/GetOrderStatus (caller
// notification, a retried read).
type CommerceOrders struct {
	cc     *grpc.ClientConn
	client commercev1.OrderQueryServiceClient
}

// DialCommerce connects (lazily) to commerce's gRPC address. tls nil = plaintext (dev / compose).
func DialCommerce(ctx context.Context, addr string, tls grpcx.TLSFiles) (*CommerceOrders, error) {
	o := grpcx.ClientOptions{Caller: "notification", RetryReads: grpcx.ReadMethods(commercev1.OrderQueryService_ServiceDesc)}
	if tls.Set() {
		cfg, err := grpcx.ClientTLS(tls, "commerce")
		if err != nil {
			return nil, err
		}
		o.TLS = cfg
	}
	cc, err := grpcx.Dial(ctx, addr, o)
	if err != nil {
		return nil, err
	}
	return &CommerceOrders{cc: cc, client: commercev1.NewOrderQueryServiceClient(cc)}, nil
}

// OrderStatus implements admin.OrderSource.
func (c *CommerceOrders) OrderStatus(ctx context.Context, orderID string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, OrderStatusTimeout)
	defer cancel()
	r, err := c.client.GetOrderStatus(ctx, &commercev1.GetOrderStatusRequest{OrderId: orderID})
	if err != nil {
		return "", "", err
	}
	return r.GetStatus(), r.GetEventId(), nil
}

// Close closes the connection.
func (c *CommerceOrders) Close() error { return c.cc.Close() }
