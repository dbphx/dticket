package identity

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

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// testPKI writes a CA and one certificate per service name (DNS SAN = the name) as PEM files.
type testPKI struct {
	dir   string
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
}

func newTestPKI(t *testing.T) *testPKI {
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
	p := &testPKI{dir: t.TempDir(), ca: ca, caKey: key}
	require.NoError(t, os.WriteFile(filepath.Join(p.dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

func (p *testPKI) files(t *testing.T, name string) grpcx.TLSFiles {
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

// Identity's gRPC in prod mode (real TLS 1.3 mTLS, the caller is the client certificate's SAN, the real
// allowlist; Task 7 / 8 review: not only the plaintext header). ProfileService: commerce and
// waiting-room reach the handler (catalog and notification no longer: they never call identity); CustomerAdminService: only commerce (risk) and
// waiting-room (admin block). Any other certificate is PERMISSION_DENIED, also when its header claims an
// allowed name; a client without a certificate does not get through the handshake. The handler answers
// before any database read (a non-uuid id is NOT_FOUND, a bad page token BAD_REQUEST), so no database is
// needed.
func TestIdentityGRPCCallerNamesMTLS(t *testing.T) {
	p := newTestPKI(t)
	s, err := NewGRPCServer(GRPCServerOptions{TLS: p.files(t, "identity"), Admin: &Admin{}})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)

	type clients struct {
		profile identityv1.ProfileServiceClient
		admin   identityv1.CustomerAdminServiceClient
	}
	dial := func(cert, header string) clients {
		cfg, err := grpcx.ClientTLS(p.files(t, cert), "identity")
		require.NoError(t, err)
		cc, err := grpcx.Dial(context.Background(), ln.Addr().String(), grpcx.ClientOptions{Caller: header, TLS: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		return clients{identityv1.NewProfileServiceClient(cc), identityv1.NewCustomerAdminServiceClient(cc)}
	}
	ctx := func() context.Context {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		t.Cleanup(cancel)
		return c
	}
	profile := func(c clients) codes.Code {
		_, err := c.profile.GetBuyerProfile(ctx(), &identityv1.GetBuyerProfileRequest{CustomerId: "not-a-uuid"})
		return status.Code(err)
	}
	block := func(c clients) codes.Code {
		_, err := c.admin.BlockCustomer(grpcx.WithActor(ctx(), "0190a1b2-0000-7000-8000-000000000001"),
			&identityv1.BlockCustomerRequest{CustomerId: "not-a-uuid"})
		return status.Code(err)
	}
	unblock := func(c clients) codes.Code {
		_, err := c.admin.UnblockCustomer(ctx(), &identityv1.UnblockCustomerRequest{CustomerId: "not-a-uuid"})
		return status.Code(err)
	}
	locked := func(c clients) codes.Code {
		_, err := c.admin.ListLockedCustomers(ctx(), &identityv1.ListLockedCustomersRequest{PageToken: "bad"})
		return status.Code(err)
	}

	for _, name := range []string{"commerce", "waiting-room"} {
		require.Equal(t, codes.NotFound, profile(dial(name, name)), "ProfileService ← %s", name)
	}
	for _, name := range []string{"catalog", "notification"} {
		require.Equal(t, codes.PermissionDenied, profile(dial(name, name)), "ProfileService: not %s", name)
	}
	for _, name := range []string{"commerce", "waiting-room"} {
		c := dial(name, name)
		require.Equal(t, codes.NotFound, block(c), "BlockCustomer ← %s", name)
		require.Equal(t, codes.NotFound, unblock(c), "UnblockCustomer ← %s", name)
		require.Equal(t, codes.InvalidArgument, locked(c), "ListLockedCustomers ← %s (BAD_REQUEST)", name)
	}
	for _, name := range []string{"catalog", "notification", "ticketing"} {
		for _, header := range []string{name, "commerce", "waiting-room"} { // a forged header does not help
			c := dial(name, header)
			require.Equal(t, codes.PermissionDenied, block(c), "BlockCustomer ← %s (header %s)", name, header)
			require.Equal(t, codes.PermissionDenied, unblock(c), "UnblockCustomer ← %s (header %s)", name, header)
			require.Equal(t, codes.PermissionDenied, locked(c), "ListLockedCustomers ← %s (header %s)", name, header)
		}
	}
	require.Equal(t, codes.PermissionDenied, profile(dial("ticketing", "commerce")), "ProfileService: not ticketing")

	// no client certificate: the TLS handshake fails (RequireAndVerifyClientCert)
	cfg, err := grpcx.ClientTLS(p.files(t, "commerce"), "identity")
	require.NoError(t, err)
	cfg.Certificates = nil
	cc, err := grpcx.Dial(context.Background(), ln.Addr().String(), grpcx.ClientOptions{Caller: "commerce", TLS: cfg})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	_, err = identityv1.NewProfileServiceClient(cc).GetBuyerProfile(ctx(), &identityv1.GetBuyerProfileRequest{CustomerId: "x"})
	require.Equal(t, codes.Unavailable, status.Code(err), err)
}
