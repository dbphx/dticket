// Command keys writes dev signing keys as KEY='value' lines: the Go twin of tools/dev/keys-dev.ts (same
// names and dev flags), for the compose `full` profile where no Node is available. The file is meant to be
// read with the binaries' -envfile -root <dir> (it is named .env.local), so the process env set by compose
// still wins over it.
//
// An existing file keeps every line it has (keys survive `docker compose up` again); names it lacks (a key
// added after it was written, e.g. TICKET_SIGNING_KEYS) are appended, as keys-dev.ts does. -force rewrites
// the whole file. Refused with APP_ENV=production or NODE_ENV=production.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func main() {
	out := flag.String("out", ".env.local", "file to write (created 0600, parent dirs included)")
	force := flag.Bool("force", false, "rotate: overwrite an existing file")
	flag.Parse()
	msg, err := run(*out, *force, map[string]string{"APP_ENV": os.Getenv("APP_ENV"), "NODE_ENV": os.Getenv("NODE_ENV")})
	if err != nil {
		fmt.Fprintln(os.Stderr, "keys:", err)
		os.Exit(1)
	}
	fmt.Println(msg) // names only, never values
}

// run writes the keys to path unless it exists (and !force); env is APP_ENV / NODE_ENV.
func run(path string, force bool, env map[string]string) (string, error) {
	if strings.TrimSpace(env["APP_ENV"]) == "production" || strings.TrimSpace(env["NODE_ENV"]) == "production" {
		return "", errors.New("refuses to run with NODE_ENV=production or APP_ENV=production")
	}
	lines, err := generate()
	if err != nil {
		return "", err
	}
	var prefix string
	if old, err := os.ReadFile(path); err == nil && !force {
		present := map[string]bool{}
		for _, l := range strings.Split(string(old), "\n") {
			if m := envKey.FindStringSubmatch(l); m != nil {
				present[m[1]] = true
			}
		}
		missing := lines[:0:0]
		for _, l := range lines {
			if !present[l[0]] {
				missing = append(missing, l)
			}
		}
		if len(missing) == 0 {
			return "kept existing " + path + " (use -force to rotate)", nil
		}
		lines, prefix = missing, string(old)
		if prefix != "" && !strings.HasSuffix(prefix, "\n") {
			prefix += "\n"
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := writeFile(path, prefix, lines); err != nil {
		return "", err
	}
	names := make([]string, len(lines))
	for i, l := range lines {
		names[i] = l[0]
	}
	return "wrote " + strings.Join(names, ", ") + " to " + path, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	D   string `json:"d"`
}

func ed25519JWK() (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(jwk{Kty: "OKP", Crv: "Ed25519",
		X: base64.RawURLEncoding.EncodeToString(pub), D: base64.RawURLEncoding.EncodeToString(priv.Seed())})
	return string(b), err
}

func random32() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return b
}

// generate returns the [name, value] pairs of tools/dev/keys-dev.ts, in its order.
func generate() ([][2]string, error) {
	ticket, err := json.Marshal(map[string]string{
		"wrt-dev-1": base64.StdEncoding.EncodeToString(random32()),
		"wrt-dev-2": base64.StdEncoding.EncodeToString(random32()),
	})
	if err != nil {
		return nil, err
	}
	adm, err := ed25519JWK()
	if err != nil {
		return nil, err
	}
	admKeys, err := json.Marshal([]map[string]json.RawMessage{{"kid": json.RawMessage(`"wra-dev-1"`), "privateJwk": json.RawMessage(adm)}})
	if err != nil {
		return nil, err
	}
	id, err := ed25519JWK()
	if err != nil {
		return nil, err
	}
	qrKey, err := ed25519JWK()
	if err != nil {
		return nil, err
	}
	ticketKeys, err := json.Marshal([]map[string]json.RawMessage{{"kid": json.RawMessage(`1`), "privateJwk": json.RawMessage(qrKey)}})
	if err != nil {
		return nil, err
	}
	return [][2]string{
		{"WR_TICKET_KEYS", string(ticket)},
		{"WR_TICKET_ACTIVE_KID", "wrt-dev-1"},
		{"WR_ADMISSION_KEYS", string(admKeys)},
		{"WR_ADMISSION_ACTIVE_KID", "wra-dev-1"},
		{"IDENTITY_PRIVATE_JWK", id},
		{"IDENTITY_KID", "idk-dev-1"},
		{"OTP_PEPPER", base64.RawURLEncoding.EncodeToString(random32())},
		{"APP_ENV", "development"},
		{"IDENTITY_DEV", "1"},
		{"COOKIE_INSECURE", "1"},
		{"TRUST_PROXY_HOPS", "1"},
		{"IDENTITY_JWKS_URL", "http://localhost:4021/v1/auth/.well-known/jwks.json"},
		{"IDENTITY_ISSUER", "dticket-identity"},
		{"IDENTITY_AUDIENCE", "web"},
		// ticket QR signing (backend/internal/tickets/qr): kid is an integer (uint16 in the QR)
		{"TICKET_SIGNING_KEYS", string(ticketKeys)},
		{"TICKET_SIGNING_ACTIVE_KID", "1"},
	}, nil
}

// envKey matches a KEY= line the way keys-dev.ts does.
var envKey = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=`)

// writeFile writes prefix (an existing file's content, kept verbatim) then KEY='value' lines (the keys-dev.ts
// format) with mode 0600, atomically.
func writeFile(path, prefix string, lines [][2]string) error {
	var b strings.Builder
	b.WriteString(prefix)
	for _, l := range lines {
		if strings.ContainsAny(l[1], "'\n") {
			return fmt.Errorf("%s: value not representable in single quotes", l[0])
		}
		b.WriteString(l[0] + "='" + l[1] + "'\n")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after the rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(b.String()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
