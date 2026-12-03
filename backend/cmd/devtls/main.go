// Command devtls writes the dev CA and one server certificate for the local stack (Redis, Kafka, PgBouncer
// over TLS, like their managed GCP counterparts). Development only: it refuses APP_ENV=production, and the
// private keys are world-readable so containers running as any user can load them.
//
//	devtls -out .dev/tls [-force]
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

const validity = 825 * 24 * time.Hour

var (
	serverDNS = []string{"localhost", "redis", "kafka", "pgbouncer"}
	serverIPs = []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
)

func main() {
	out := flag.String("out", ".dev/tls", "output directory")
	force := flag.Bool("force", false, "regenerate files that already exist")
	flag.Parse()
	if err := run(*out, *force); err != nil {
		fmt.Fprintln(os.Stderr, "devtls:", err)
		os.Exit(1)
	}
}

func run(dir string, force bool) error {
	if os.Getenv("APP_ENV") == "production" {
		return errors.New("refusing to run with APP_ENV=production")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := []string{"ca.pem", "ca-key.pem", "server.pem", "server-key.pem", "server-bundle.pem"}
	if !force {
		missing := false
		for _, f := range files {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				missing = true
			}
		}
		if !missing {
			fmt.Println("devtls: files already exist in", dir, "(use -force to regenerate)")
			return nil
		}
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now().Add(-time.Minute)
	caTpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "dticket dev CA"},
		NotBefore: now, NotAfter: now.Add(validity),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	srvTpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "dticket dev server"},
		NotBefore: now, NotAfter: now.Add(validity),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:    serverDNS, IPAddresses: serverIPs,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caPEM := pemBlock("CERTIFICATE", caDER)
	srvPEM := pemBlock("CERTIFICATE", srvDER)
	caKeyPEM, err := keyPEM(caKey)
	if err != nil {
		return err
	}
	srvKeyPEM, err := keyPEM(srvKey)
	if err != nil {
		return err
	}
	// server-bundle.pem: key then the chain, the layout of a Kafka PEM keystore.
	bundle := append(append(append([]byte{}, srvKeyPEM...), srvPEM...), caPEM...)
	for name, data := range map[string][]byte{
		"ca.pem": caPEM, "ca-key.pem": caKeyPEM, "server.pem": srvPEM, "server-key.pem": srvKeyPEM, "server-bundle.pem": bundle,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o644); err != nil { // WriteFile keeps the mode of an existing file (-force)
			return err
		}
	}
	fmt.Println("devtls: wrote", files, "to", dir)
	return nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		panic(err)
	}
	return n
}

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func keyPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pemBlock("PRIVATE KEY", der), nil
}
