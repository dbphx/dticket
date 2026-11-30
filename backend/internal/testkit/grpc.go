package testkit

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

	"google.golang.org/grpc"

	"github.com/dticket/backend/internal/platform/grpcx"
)

// StartCommerceGRPC serves commerce's gRPC services (register adds them, e.g. inventory/admin.Register) on a
// loopback port with the real grpcx chain and allowlist, plaintext with the dev caller header (as compose
// runs it), and returns a client connection that calls it as catalog (grpcx.Dial: deadlines required, the
// retry policy on the reads of retryReads). Both are closed at cleanup.
func StartCommerceGRPC(t testing.TB, register func(grpc.ServiceRegistrar), retryReads ...string) *grpc.ClientConn {
	t.Helper()
	s := grpcx.NewServer(grpcx.ServerOptions{Name: "commerce", Authz: grpcx.Allowlist, Dev: true})
	register(s)
	addr := serve(t, s)
	cc, err := grpcx.Dial(context.Background(), addr, grpcx.ClientOptions{Caller: "catalog", RetryReads: retryReads})
	if err != nil {
		t.Fatalf("dial commerce grpc: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// StartCommerceGRPCTLS is StartCommerceGRPC in prod mode: mTLS with the server certificate files (the caller
// is the client certificate's SAN, a refused caller gets PERMISSION_DENIED). It returns the address; the test
// dials it with the client certificate it wants (grpcx.ClientTLS).
func StartCommerceGRPCTLS(t testing.TB, register func(grpc.ServiceRegistrar), server grpcx.TLSFiles) string {
	t.Helper()
	cfg, err := grpcx.ServerTLS(server)
	if err != nil {
		t.Fatalf("server tls: %v", err)
	}
	s := grpcx.NewServer(grpcx.ServerOptions{Name: "commerce", Authz: grpcx.Allowlist, TLS: cfg})
	register(s)
	return serve(t, s)
}

func serve(t testing.TB, s *grpc.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(s.Stop)
	return ln.Addr().String()
}

// PKI is a throwaway CA that issues one certificate per service name (DNS SAN = the name), as PEM files.
type PKI struct {
	dir   string
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
}

// NewPKI creates the CA in a temporary directory.
func NewPKI(t testing.TB) *PKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	must(t, err)
	ca, err := x509.ParseCertificate(der)
	must(t, err)
	p := &PKI{dir: t.TempDir(), ca: ca, caKey: key}
	must(t, os.WriteFile(filepath.Join(p.dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return p
}

// Files issues a certificate for name (server and client use) and returns its files with the CA.
func (p *PKI) Files(t testing.TB, name string) grpcx.TLSFiles {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	must(t, err)
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.ca, &key.PublicKey, p.caKey)
	must(t, err)
	kb, err := x509.MarshalECPrivateKey(key)
	must(t, err)
	f := grpcx.TLSFiles{Cert: filepath.Join(p.dir, name+".pem"), Key: filepath.Join(p.dir, name+"-key.pem"), CA: filepath.Join(p.dir, "ca.pem")}
	must(t, os.WriteFile(f.Cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	must(t, os.WriteFile(f.Key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	return f
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
