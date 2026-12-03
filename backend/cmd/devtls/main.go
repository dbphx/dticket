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
	// the compose service names, plus their OrbStack container domains (<service>.<project>.orb.local) for the pods
	// of the dev-hpa overlay (OrbStack Kubernetes), which reach the dticket-full data stack by those names
	serverDNS = []string{"localhost", "redis", "kafka", "pgbouncer",
		"redis.dticket-full.orb.local", "kafka.dticket-full.orb.local", "pgbouncer.dticket-full.orb.local"}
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
		// a server certificate from an older devtls (fewer SANs) is re-issued; the CA is kept below
		if !missing && !serverCoversSANs(dir) {
			missing = true
			fmt.Println("devtls: server certificate lacks a SAN, re-issuing it (CA kept)")
		}
		if !missing {
			fmt.Println("devtls: files already exist in", dir, "(use -force to regenerate)")
			return nil
		}
	}
	now := time.Now().Add(-time.Minute)
	// An existing CA is reused (only -force or a missing CA creates one): rotating it would break a running
	// Redis / Kafka whose clients trust the old ca.pem.
	var caKey *ecdsa.PrivateKey
	var caCert *x509.Certificate
	var caDER []byte
	reuseCA := false
	if !force {
		caKey, caCert, caDER = loadCA(dir)
		reuseCA = caCert != nil
	}
	if !reuseCA {
		var err error
		if caKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return err
		}
		caTpl := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: "dticket dev CA"},
			NotBefore: now, NotAfter: now.Add(validity),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		if caDER, err = x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey); err != nil {
			return err
		}
		if caCert, err = x509.ParseCertificate(caDER); err != nil {
			return err
		}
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
	out := map[string][]byte{"server.pem": srvPEM, "server-key.pem": srvKeyPEM, "server-bundle.pem": bundle}
	if !reuseCA {
		out["ca.pem"], out["ca-key.pem"] = caPEM, caKeyPEM
	}
	for name, data := range out {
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

// loadCA reads ca.pem and ca-key.pem from dir; all nil when either is missing or unreadable.
func loadCA(dir string) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	certPEM, err1 := os.ReadFile(filepath.Join(dir, "ca.pem"))
	keyBytes, err2 := os.ReadFile(filepath.Join(dir, "ca-key.pem"))
	if err1 != nil || err2 != nil {
		return nil, nil, nil
	}
	cb, _ := pem.Decode(certPEM)
	kb, _ := pem.Decode(keyBytes)
	if cb == nil || kb == nil {
		return nil, nil, nil
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	key, ok := k.(*ecdsa.PrivateKey)
	if err != nil || !ok {
		return nil, nil, nil
	}
	return key, cert, cb.Bytes
}

// serverCoversSANs reports whether dir/server.pem names every serverDNS entry (false when unreadable).
func serverCoversSANs(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "server.pem"))
	if err != nil {
		return false
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return false
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return false
	}
	have := map[string]bool{}
	for _, n := range c.DNSNames {
		have[n] = true
	}
	for _, n := range serverDNS {
		if !have[n] {
			return false
		}
	}
	return true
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
