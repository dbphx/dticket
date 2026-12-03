package kafkax

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/plain"
)

// Security is the transport security of a Kafka client. The zero value is plaintext without
// authentication (the testkit broker); dev and production use TLS + SASL PLAIN (GCP Managed Kafka the same).
type Security struct {
	TLS           bool
	CAFile        string // PEM CA bundle for the broker certificate; empty = system roots
	SASLMechanism string // "" or "PLAIN"
	Username      string
	Password      string
}

// SecurityFromEnv reads KAFKA_TLS, KAFKA_CA_FILE, KAFKA_SASL_MECHANISM, KAFKA_SASL_USERNAME and
// KAFKA_SASL_PASSWORD. SASL PLAIN needs TLS (the password would travel in clear) and both credentials.
func SecurityFromEnv(env map[string]string) (Security, error) {
	var s Security
	if v := strings.TrimSpace(env["KAFKA_TLS"]); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Security{}, fmt.Errorf("KAFKA_TLS %q: want true or false", v)
		}
		s.TLS = b
	}
	s.CAFile = strings.TrimSpace(env["KAFKA_CA_FILE"])
	s.SASLMechanism = strings.TrimSpace(env["KAFKA_SASL_MECHANISM"])
	s.Username = env["KAFKA_SASL_USERNAME"]
	s.Password = env["KAFKA_SASL_PASSWORD"]
	switch s.SASLMechanism {
	case "":
	case "PLAIN":
		if !s.TLS {
			return Security{}, fmt.Errorf("KAFKA_SASL_MECHANISM=PLAIN needs KAFKA_TLS=true")
		}
		if s.Username == "" || s.Password == "" {
			return Security{}, fmt.Errorf("KAFKA_SASL_MECHANISM=PLAIN needs KAFKA_SASL_USERNAME and KAFKA_SASL_PASSWORD")
		}
	default:
		return Security{}, fmt.Errorf("KAFKA_SASL_MECHANISM %q: only PLAIN is supported", s.SASLMechanism)
	}
	return s, nil
}

// SecurityFromGetter is SecurityFromEnv over a lookup function (the services' config loaders).
func SecurityFromGetter(get func(string) string) (Security, error) {
	m := map[string]string{}
	for _, k := range []string{"KAFKA_TLS", "KAFKA_CA_FILE", "KAFKA_SASL_MECHANISM", "KAFKA_SASL_USERNAME", "KAFKA_SASL_PASSWORD"} {
		m[k] = get(k)
	}
	return SecurityFromEnv(m)
}

// Opts returns the kgo options of s (none for the zero value).
func (s Security) Opts() ([]kgo.Opt, error) {
	var opts []kgo.Opt
	if s.TLS {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if s.CAFile != "" {
			pem, err := os.ReadFile(s.CAFile)
			if err != nil {
				return nil, fmt.Errorf("kafkax: read CA file %s: %w", s.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("kafkax: CA file %s has no PEM certificate", s.CAFile)
			}
			cfg.RootCAs = pool
		}
		opts = append(opts, kgo.DialTLSConfig(cfg))
	}
	switch s.SASLMechanism {
	case "":
	case "PLAIN":
		opts = append(opts, kgo.SASL(plain.Auth{User: s.Username, Pass: s.Password}.AsMechanism()))
	default:
		return nil, fmt.Errorf("kafkax: SASL mechanism %q not supported", s.SASLMechanism)
	}
	return opts, nil
}
