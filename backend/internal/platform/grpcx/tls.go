package grpcx

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
)

// TLSFiles are a service's mTLS files (plan "gRPC rules": GRPC_TLS_CERT / GRPC_TLS_KEY / GRPC_TLS_CA, PEM).
// The certificate's first DNS SAN is the service name the peer's allowlist checks.
type TLSFiles struct {
	Cert, Key, CA string
}

// TLSFilesFromEnv reads GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA.
func TLSFilesFromEnv(env map[string]string) TLSFiles {
	return TLSFiles{Cert: env["GRPC_TLS_CERT"], Key: env["GRPC_TLS_KEY"], CA: env["GRPC_TLS_CA"]}
}

// Set reports whether any file is named.
func (f TLSFiles) Set() bool { return f.Cert != "" || f.Key != "" || f.CA != "" }

// Validate refuses a partial set: all three or none.
func (f TLSFiles) Validate() error {
	if f.Set() && (f.Cert == "" || f.Key == "" || f.CA == "") {
		return errors.New("GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA go together")
	}
	return nil
}

func (f TLSFiles) load() (tls.Certificate, *x509.CertPool, error) {
	if err := f.Validate(); err != nil {
		return tls.Certificate{}, nil, err
	}
	if !f.Set() {
		return tls.Certificate{}, nil, errors.New("no GRPC_TLS_* files")
	}
	cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("grpc tls key pair: %w", err)
	}
	pem, err := os.ReadFile(f.CA)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("grpc tls ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return tls.Certificate{}, nil, errors.New("grpc tls ca: no PEM certificate")
	}
	return cert, pool, nil
}

// ServerTLS is the mTLS server config of f: client certificates required and verified against f.CA.
func ServerTLS(f TLSFiles) (*tls.Config, error) {
	cert, pool, err := f.load()
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
		MinVersion: tls.VersionTLS13}, nil
}

// ClientTLS is the mTLS client config of f for the server named serverName (its certificate's SAN).
func ClientTLS(f TLSFiles, serverName string) (*tls.Config, error) {
	cert, pool, err := f.load()
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: pool, ServerName: serverName,
		MinVersion: tls.VersionTLS13}, nil
}
