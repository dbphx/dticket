// Package keys loads the signing keys: the HMAC ticket keyring (spec 06 §5.1) and the Ed25519 admission
// JWT signer (spec 06 §5.2).
package keys

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dticket/backend/internal/wr/core"
)

func ringFail(msg string) error { return fmt.Errorf("invalid ticket keyring config: %s", msg) }

// nodeBase64 decodes like Node's Buffer.from(s, "base64"): standard and URL-safe alphabets, padding and
// unknown characters ignored, decoding stops at the first '='.
func nodeBase64(s string) []byte {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '=':
			goto done
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			b.WriteRune(c)
		case c == '-':
			b.WriteByte('+')
		case c == '_':
			b.WriteByte('/')
		}
	}
done:
	str := b.String()
	if len(str)%4 == 1 { // a dangling sextet carries no byte
		str = str[:len(str)-1]
	}
	out, err := base64.RawStdEncoding.DecodeString(str) // non-strict: trailing bits are ignored, as in Node
	if err != nil {
		return nil
	}
	return out
}

// LoadTicketKeyring loads the HMAC ticket keyring from env (WR_TICKET_KEYS, WR_TICKET_ACTIVE_KID,
// WR_TICKET_COMPROMISED_KIDS). Errors are clear and name the variable.
func LoadTicketKeyring(env map[string]string) (core.TicketKeyring, error) {
	var zero core.TicketKeyring
	var problems []string
	rawKeys, active := env["WR_TICKET_KEYS"], env["WR_TICKET_ACTIVE_KID"]
	if rawKeys == "" {
		problems = append(problems, "WR_TICKET_KEYS is required")
	}
	if active == "" {
		problems = append(problems, "WR_TICKET_ACTIVE_KID is required")
	}
	if len(problems) > 0 {
		return zero, ringFail(strings.Join(problems, "; "))
	}

	var raw any
	if err := json.Unmarshal([]byte(rawKeys), &raw); err != nil {
		return zero, ringFail("WR_TICKET_KEYS is not valid JSON")
	}
	const shape = `WR_TICKET_KEYS must be a non-empty JSON object {"<kid>":"<base64>"}`
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return zero, ringFail(shape)
	}
	keys := make(map[string][]byte, len(m))
	for kid, v := range m {
		s, isStr := v.(string)
		if kid == "" || !isStr {
			return zero, ringFail(shape)
		}
		buf := nodeBase64(s)
		if len(buf) < 32 {
			return zero, ringFail(fmt.Sprintf("key %q must decode to at least 32 bytes (got %d)", kid, len(buf)))
		}
		keys[kid] = buf
	}
	if _, ok := keys[active]; !ok {
		return zero, ringFail(fmt.Sprintf("active kid %q not found in WR_TICKET_KEYS", active))
	}
	compromised := map[string]bool{}
	for _, s := range strings.Split(env["WR_TICKET_COMPROMISED_KIDS"], ",") {
		if s = strings.TrimSpace(s); s != "" {
			compromised[s] = true
		}
	}
	return core.TicketKeyring{ActiveKid: active, Keys: keys, Compromised: compromised}, nil
}
