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
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform/grpcx"
	wrconfig "github.com/dticket/backend/internal/wr/config"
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
// allowlist; Task 7 / 8 review: not only the plaintext header). ProfileService: commerce, catalog,
// notification and waiting-room reach the handler; CustomerAdminService: only commerce (risk) and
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

	for _, name := range []string{"commerce", "catalog", "notification", "waiting-room"} {
		require.Equal(t, codes.NotFound, profile(dial(name, name)), "ProfileService ← %s", name)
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

// The IDENTITY_MODE=inprocess rollback under mTLS (Task 8 fix round 1): the api serves identity's services on
// its own gRPC port with its commerce certificate. Both identity clients, the queue's (caller waiting-room)
// and the api's own (caller commerce, IDENTITY_GRPC=api:9023), must then expect the server name the
// rollback configures (IDENTITY_GRPC_SERVER_NAME=commerce), or every handshake fails: the queue's locked-set
// refresh would fail for ever and the admin block / unblock would answer 503. Real TLS 1.3 handshakes,
// against a server presenting the commerce certificate; the client configs come from the real config loaders.
func TestRollbackServerNameMTLS(t *testing.T) {
	p := newTestPKI(t)
	// the api's gRPC server in the rollback: commerce's certificate, identity's services registered on it
	srvTLS, err := grpcx.ServerTLS(p.files(t, "commerce"))
	require.NoError(t, err)
	s := grpcx.NewServer(grpcx.ServerOptions{Name: "commerce", Authz: grpcx.Allowlist, TLS: srvTLS})
	RegisterServices(s, &Admin{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)

	list := func(files grpcx.TLSFiles, serverName, caller string) codes.Code {
		cfg, err := grpcx.ClientTLS(files, serverName)
		require.NoError(t, err)
		cc, err := grpcx.Dial(context.Background(), ln.Addr().String(), grpcx.ClientOptions{Caller: caller, TLS: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err = identityv1.NewCustomerAdminServiceClient(cc).ListLockedCustomers(ctx, &identityv1.ListLockedCustomersRequest{PageToken: "bad"})
		return status.Code(err)
	}
	queueFiles, apiFiles := p.files(t, "waiting-room"), p.files(t, "commerce")
	tlsEnv := func(f grpcx.TLSFiles, extra map[string]string) map[string]string {
		m := map[string]string{"APP_ENV": "test", "GRPC_TLS_CERT": f.Cert, "GRPC_TLS_KEY": f.Key, "GRPC_TLS_CA": f.CA}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	// the queue (cmd/queue: wrconfig.IdentityGRPCServerName)
	qcfg, err := wrconfig.Load(tlsEnv(queueFiles, map[string]string{"WR_ROLE": "controller", "DATABASE_URL": "postgres://u:p@h/d",
		"REDIS_URL": "redis://h:6379", "IDENTITY_GRPC": "api:9023", "IDENTITY_GRPC_SERVER_NAME": "commerce"}))
	require.NoError(t, err)
	require.Equal(t, "commerce", qcfg.IdentityGRPCServerName)
	require.Equal(t, codes.InvalidArgument, list(queueFiles, qcfg.IdentityGRPCServerName, "waiting-room"),
		"queue → the api's identity services: handshake and allowlist pass (BAD_REQUEST from the handler)")
	qdef, err := wrconfig.Load(tlsEnv(queueFiles, map[string]string{"WR_ROLE": "controller", "DATABASE_URL": "postgres://u:p@h/d",
		"REDIS_URL": "redis://h:6379"}))
	require.NoError(t, err)
	require.Equal(t, "identity", qdef.IdentityGRPCServerName, "default: cmd/identity's certificate")
	require.Equal(t, codes.Unavailable, list(queueFiles, qdef.IdentityGRPCServerName, "waiting-room"),
		"without the setting the handshake with the commerce certificate fails")

	// the api itself (cmd/api: api.Config.IdentityGRPCServerName), IDENTITY_GRPC naming its own port; under
	// mTLS its backoffice also needs catalog's client certificate (INVENTORY_ADMIN=grpc, plan Task 11)
	catalogFiles := p.files(t, "catalog")
	apiEnv := func(extra map[string]string) map[string]string {
		m := map[string]string{"CATALOG_GRPC_TLS_CERT": catalogFiles.Cert, "CATALOG_GRPC_TLS_KEY": catalogFiles.Key}
		for k, v := range extra {
			m[k] = v
		}
		return tlsEnv(apiFiles, m)
	}
	acfg, err := api.LoadConfig(apiEnv(map[string]string{"IDENTITY_MODE": "inprocess", "IDENTITY_GRPC": "api:9023",
		"IDENTITY_GRPC_SERVER_NAME": "commerce"}))
	require.NoError(t, err)
	require.Equal(t, codes.InvalidArgument, list(apiFiles, acfg.IdentityGRPCServerName, "commerce"))
	aown, err := api.LoadConfig(apiEnv(map[string]string{"IDENTITY_MODE": "inprocess"}))
	require.NoError(t, err)
	require.Equal(t, "commerce", aown.IdentityGRPCServerName, "inprocess, IDENTITY_GRPC unset: its own server, commerce")
	aremote, err := api.LoadConfig(apiEnv(nil))
	require.NoError(t, err)
	require.Equal(t, "identity", aremote.IdentityGRPCServerName, "remote: cmd/identity")
	_, err = api.LoadConfig(tlsEnv(apiFiles, nil))
	require.ErrorContains(t, err, "CATALOG_GRPC_TLS_CERT", "INVENTORY_ADMIN=grpc under mTLS without catalog's certificate")
	inproc, err := api.LoadConfig(tlsEnv(apiFiles, map[string]string{"INVENTORY_ADMIN": "inprocess"}))
	require.NoError(t, err, "the rollback needs no certificate")
	require.False(t, inproc.CatalogGRPCTLS.Set())
	require.Equal(t, catalogFiles.Cert, aremote.CatalogGRPCTLS.Cert)
	require.Equal(t, apiFiles.CA, aremote.CatalogGRPCTLS.CA)
}
