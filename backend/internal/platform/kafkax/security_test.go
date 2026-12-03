package kafkax

import (
	"strings"
	"testing"
)

func TestSecurityFromEnv(t *testing.T) {
	full := map[string]string{"KAFKA_TLS": "true", "KAFKA_SASL_MECHANISM": "PLAIN", "KAFKA_SASL_USERNAME": "u", "KAFKA_SASL_PASSWORD": "p", "KAFKA_CA_FILE": "/tls/ca.pem"}
	without := func(k string) map[string]string {
		m := map[string]string{}
		for kk, v := range full {
			if kk != k {
				m[kk] = v
			}
		}
		return m
	}
	cases := []struct {
		name    string
		env     map[string]string
		want    Security
		wantErr bool
	}{
		{"empty", map[string]string{}, Security{}, false},
		{"tls only", map[string]string{"KAFKA_TLS": "true"}, Security{TLS: true}, false},
		{"tls+plain", full, Security{TLS: true, CAFile: "/tls/ca.pem", SASLMechanism: "PLAIN", Username: "u", Password: "p"}, false},
		{"plain without tls", map[string]string{"KAFKA_SASL_MECHANISM": "PLAIN", "KAFKA_SASL_USERNAME": "u", "KAFKA_SASL_PASSWORD": "p"}, Security{}, true},
		{"scram", map[string]string{"KAFKA_TLS": "true", "KAFKA_SASL_MECHANISM": "SCRAM-SHA-256", "KAFKA_SASL_USERNAME": "u", "KAFKA_SASL_PASSWORD": "p"}, Security{}, true},
		{"missing password", without("KAFKA_SASL_PASSWORD"), Security{}, true},
		{"missing username", without("KAFKA_SASL_USERNAME"), Security{}, true},
		{"bad tls flag", map[string]string{"KAFKA_TLS": "maybe"}, Security{}, true},
	}
	for _, tc := range cases {
		got, err := SecurityFromEnv(tc.env)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: err = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestSecurity_OptsCount(t *testing.T) {
	o, err := Security{}.Opts()
	if err != nil || len(o) != 0 {
		t.Fatalf("zero: %d opts, err %v", len(o), err)
	}
	o, err = Security{TLS: true, SASLMechanism: "PLAIN", Username: "u", Password: "p"}.Opts()
	if err != nil || len(o) != 2 {
		t.Fatalf("tls+plain: %d opts, err %v", len(o), err)
	}
}

func TestSecurity_BadCAFile(t *testing.T) {
	_, err := Security{TLS: true, CAFile: "/no/such/ca.pem"}.Opts()
	if err == nil || !strings.Contains(err.Error(), "/no/such/ca.pem") {
		t.Fatalf("err = %v", err)
	}
}
