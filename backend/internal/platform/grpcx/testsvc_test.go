package grpcx

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
)

// A hand-written test service (no proto): GetThing (a read) and SetThing (a write).
const testService = "dticket.test.v1.TestService"

type testSrv struct {
	gets, sets atomic.Int32
	// answer is what both methods return (nil = ok).
	answer func(ctx context.Context) error
	// seen is the context of the last call (caller, actor).
	seen atomic.Value // context.Context
}

func testMethod(name string, count func(*testSrv) *atomic.Int32) grpc.MethodDesc {
	return grpc.MethodDesc{MethodName: name, Handler: func(srv any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
		in := new(emptypb.Empty)
		if err := dec(in); err != nil {
			return nil, err
		}
		h := func(ctx context.Context, _ any) (any, error) {
			s := srv.(*testSrv)
			count(s).Add(1)
			s.seen.Store(ctx)
			if s.answer != nil {
				if err := s.answer(ctx); err != nil {
					return nil, err
				}
			}
			return &emptypb.Empty{}, nil
		}
		if ic == nil {
			return h(ctx, in)
		}
		return ic(ctx, in, &grpc.UnaryServerInfo{Server: srv, FullMethod: "/" + testService + "/" + name}, h)
	}}
}

var testDesc = grpc.ServiceDesc{
	ServiceName: testService,
	HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{
		testMethod("GetThing", func(s *testSrv) *atomic.Int32 { return &s.gets }),
		testMethod("SetThing", func(s *testSrv) *atomic.Int32 { return &s.sets }),
	},
}

const (
	getThing = "/" + testService + "/GetThing"
	setThing = "/" + testService + "/SetThing"
)

// serve starts s with impl on a loopback port; stopped at cleanup.
func serve(t *testing.T, s *grpc.Server, impl *testSrv) string {
	t.Helper()
	s.RegisterService(&testDesc, impl)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return ln.Addr().String()
}

func call(ctx context.Context, cc *grpc.ClientConn, method string) error {
	return cc.Invoke(ctx, method, &emptypb.Empty{}, &emptypb.Empty{})
}

func withTimeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// testPKI is a CA and certificates signed by it (mTLS tests).
type testPKI struct {
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	pool  *x509.CertPool
}

func newPKI(t *testing.T) *testPKI {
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
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &testPKI{ca: ca, caKey: key, pool: pool}
}

var serial atomic.Int64

// cert is a leaf for the service name san (DNS SAN), usable as server and client certificate.
func (p *testPKI) cert(t *testing.T, san string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(100 + serial.Add(1)), Subject: pkix.Name{CommonName: san},
		DNSNames: []string{san}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (p *testPKI) serverTLS(t *testing.T, name string) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{p.cert(t, name)}, ClientCAs: p.pool,
		ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13}
}

func (p *testPKI) clientTLS(t *testing.T, caller, server string) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{p.cert(t, caller)}, RootCAs: p.pool, ServerName: server,
		MinVersion: tls.VersionTLS13}
}
