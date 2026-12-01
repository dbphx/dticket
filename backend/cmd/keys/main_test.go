package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/tickets/qr"
	"github.com/dticket/backend/internal/wr/keys"
)

// parse reads the generated lines back the way the binaries' -envfile does (platform.LoadEnvFiles).
func parse(t *testing.T, path string, names []string) map[string]string {
	t.Helper()
	for _, k := range names {
		t.Setenv(k, "") // registers cleanup
		os.Unsetenv(k)
	}
	if err := platform.LoadEnvFiles(path); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, k := range names {
		env[k] = os.Getenv(k)
	}
	return env
}

func TestGenerateLoadsInTheBinaries(t *testing.T) {
	lines, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"WR_TICKET_KEYS", "WR_TICKET_ACTIVE_KID", "WR_ADMISSION_KEYS", "WR_ADMISSION_ACTIVE_KID",
		"IDENTITY_PRIVATE_JWK", "IDENTITY_KID", "OTP_PEPPER", "APP_ENV", "IDENTITY_DEV", "COOKIE_INSECURE",
		"TRUST_PROXY_HOPS", "IDENTITY_JWKS_URL", "IDENTITY_ISSUER", "IDENTITY_AUDIENCE",
		"TICKET_SIGNING_KEYS", "TICKET_SIGNING_ACTIVE_KID"}
	var names []string
	for _, l := range lines {
		names = append(names, l[0])
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v, want %v (same as tools/dev/keys-dev.ts)", names, want)
	}

	path := filepath.Join(t.TempDir(), ".env.local")
	if err := writeFile(path, "", lines); err != nil {
		t.Fatal(err)
	}
	env := parse(t, path, want)
	if _, err := keys.LoadTicketKeyring(env); err != nil {
		t.Fatalf("ticket keyring: %v", err)
	}
	if _, err := keys.LoadAdmissionSigner(env); err != nil {
		t.Fatalf("admission signer: %v", err)
	}
	if _, err := identity.NewSigner(env["IDENTITY_PRIVATE_JWK"], env["IDENTITY_KID"], env["IDENTITY_ISSUER"], env["IDENTITY_AUDIENCE"]); err != nil {
		t.Fatalf("identity signer: %v", err)
	}
	ts, err := qr.LoadSigner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ticket QR signer: %v", err)
	}
	if ts.ActiveKid() != 1 {
		t.Fatalf("ticket QR active kid %d, want 1", ts.ActiveKid())
	}
	if len(env["OTP_PEPPER"]) < 43 { // 32 bytes base64url
		t.Fatalf("OTP_PEPPER too short: %q", env["OTP_PEPPER"])
	}
	if env["APP_ENV"] != "development" || env["TRUST_PROXY_HOPS"] != "1" {
		t.Fatalf("dev flags: %v", env)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", st.Mode().Perm())
	}

	// two runs never share a key
	again, _ := generate()
	if again[0][1] == lines[0][1] || again[4][1] == lines[4][1] {
		t.Fatal("generate is not random")
	}
}

func TestRunKeepsAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", ".env.local")
	if msg, err := run(path, false, nil); err != nil || !strings.Contains(msg, "wrote") {
		t.Fatalf("first run: %q %v", msg, err)
	}
	first, _ := os.ReadFile(path)
	if msg, err := run(path, false, nil); err != nil || !strings.Contains(msg, "kept") {
		t.Fatalf("second run: %q %v", msg, err)
	}
	if second, _ := os.ReadFile(path); string(second) != string(first) {
		t.Fatal("an existing key file was rewritten without -force")
	}
	if _, err := run(path, true, nil); err != nil {
		t.Fatal(err)
	}
	if third, _ := os.ReadFile(path); string(third) == string(first) {
		t.Fatal("-force did not rotate")
	}
}

// An existing file older than a new key (e.g. TICKET_SIGNING_KEYS) gets only the missing names appended; every
// existing line stays byte-identical (keys-dev.ts does the same).
func TestRunAppendsMissingKeysOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env.local")
	old := "# mine\nWR_TICKET_KEYS='{\"k\":\"v\"}'\nexport OTP_PEPPER='keep-me'\nCUSTOM=1\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	msg, err := run(path, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "TICKET_SIGNING_KEYS") || strings.Contains(msg, "wrote WR_TICKET_KEYS") {
		t.Fatalf("msg %q", msg)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	if !strings.HasPrefix(got, old) {
		t.Fatalf("existing lines rewritten:\n%s", got)
	}
	added := strings.TrimPrefix(got, old)
	for _, k := range []string{"WR_TICKET_KEYS=", "OTP_PEPPER=", "CUSTOM="} {
		if strings.Contains(added, k) {
			t.Fatalf("%s re-added:\n%s", k, added)
		}
	}
	for _, k := range []string{"TICKET_SIGNING_KEYS=", "TICKET_SIGNING_ACTIVE_KID='1'", "IDENTITY_PRIVATE_JWK="} {
		if !strings.Contains(added, k) {
			t.Fatalf("%s missing:\n%s", k, added)
		}
	}
	// complete now: a second run changes nothing
	if msg, err := run(path, false, nil); err != nil || !strings.Contains(msg, "kept") {
		t.Fatalf("second run: %q %v", msg, err)
	}
	if again, _ := os.ReadFile(path); string(again) != got {
		t.Fatal("second run rewrote the file")
	}
}

func TestRunRefusesProduction(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env.local")
	for _, env := range []map[string]string{{"APP_ENV": "production"}, {"NODE_ENV": "production"}} {
		if _, err := run(path, false, env); err == nil {
			t.Fatalf("%v: want refusal", env)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("file written despite the refusal")
	}
}
