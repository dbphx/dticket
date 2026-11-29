package commerce_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/commerce"
	"github.com/dticket/backend/internal/platform/grpcx"
)

type fakeOrders map[string]string

func (f fakeOrders) OrderStatus(_ context.Context, id string) (string, string, error) {
	st, ok := f[id]
	if !ok {
		return "", "", grpcx.Error("ORDER_NOT_FOUND", nil, 0)
	}
	return st, "00000000-0000-4000-8000-0000000000e1", nil
}

// pki writes a CA and one certificate per service name (DNS SAN = the name) as PEM files under dir.
type pki struct {
	dir   string
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	p := &pki{dir: t.TempDir(), ca: ca, caKey: key}
	require.NoError(t, os.WriteFile(filepath.Join(p.dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

func (p *pki) files(t *testing.T, name string) grpcx.TLSFiles {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	kb, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	f := grpcx.TLSFiles{Cert: filepath.Join(p.dir, name+".pem"), Key: filepath.Join(p.dir, name+"-key.pem"), CA: filepath.Join(p.dir, "ca.pem")}
	require.NoError(t, os.WriteFile(f.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(f.Key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	return f
}

// OrderQueryService in prod mode (mTLS, the caller is the certificate's SAN, the real allowlist): notification
// reads the status, catalog is refused with PERMISSION_DENIED (even when it claims to be notification in the
// header), an unknown order is ORDER_NOT_FOUND.
func TestGetOrderStatusAuthz(t *testing.T) {
	p := newPKI(t)
	const paid = "00000000-0000-4000-8000-0000000000a1"
	s, err := commerce.NewGRPCServer(commerce.ServerOptions{TLS: p.files(t, "commerce"), Orders: fakeOrders{paid: "PAID"}})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)

	client := func(caller, header string) commercev1.OrderQueryServiceClient {
		cfg, err := grpcx.ClientTLS(p.files(t, caller), "commerce")
		require.NoError(t, err)
		cc, err := grpcx.Dial(context.Background(), ln.Addr().String(), grpcx.ClientOptions{Caller: header, TLS: cfg,
			RetryReads: grpcx.ReadMethods(commercev1.OrderQueryService_ServiceDesc)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		return commercev1.NewOrderQueryServiceClient(cc)
	}
	call := func(c commercev1.OrderQueryServiceClient, id string) (*commercev1.GetOrderStatusResponse, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return c.GetOrderStatus(ctx, &commercev1.GetOrderStatusRequest{OrderId: id})
	}

	notif := client("notification", "notification")
	r, err := call(notif, paid)
	require.NoError(t, err)
	require.Equal(t, "PAID", r.GetStatus())
	require.Equal(t, "00000000-0000-4000-8000-0000000000e1", r.GetEventId())
	_, err = call(notif, "00000000-0000-4000-8000-0000000000ff")
	st, _, _, _, _ := grpcx.HTTPError(err)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, 404, st)

	for _, c := range []commercev1.OrderQueryServiceClient{client("catalog", "catalog"), client("catalog", "notification")} {
		_, err = call(c, paid)
		require.Equal(t, codes.PermissionDenied, status.Code(err), err)
	}
}
