package core

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// TicketPayload field order is the TS object-literal order of signTicket; do not reorder (byte-exact JSON).
type TicketPayload struct {
	V   int    `json:"v"`
	Kid string `json:"kid"`
	Qid string `json:"qid"`
	Ep  int64  `json:"ep"`
	Cid string `json:"cid"`
	Seq *int64 `json:"seq"`
	Iat int64  `json:"iat"`
}

type TicketKeyring struct {
	ActiveKid   string
	Keys        map[string][]byte
	Compromised map[string]bool
}

var b64 = base64.RawURLEncoding

func mac(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func invalid() error { return NewWrError(ErrTicketInvalid, nil) }

// marshalJS emits JSON without Go's HTML escaping, as JSON.stringify does.
func marshalJS(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// SignTicket signs with the key named by p.Kid (callers normally pass ring.ActiveKid).
func SignTicket(p TicketPayload, ring TicketKeyring) (string, error) {
	key, ok := ring.Keys[p.Kid]
	if !ok {
		return "", fmt.Errorf("unknown ticket kid: %s", p.Kid)
	}
	if ring.Compromised[p.Kid] {
		return "", fmt.Errorf("refusing to sign with compromised kid: %s", p.Kid)
	}
	raw, err := marshalJS(p)
	if err != nil {
		return "", err
	}
	body := b64.EncodeToString(raw)
	return body + "." + b64.EncodeToString(mac(key, body)), nil
}

type rawTicket struct {
	V   *float64         `json:"v"`
	Kid *string          `json:"kid"`
	Qid *string          `json:"qid"`
	Ep  *float64         `json:"ep"`
	Cid *string          `json:"cid"`
	Seq *json.RawMessage `json:"seq"`
	Iat *float64         `json:"iat"`
}

func VerifyTicket(token string, ring TicketKeyring) (TicketPayload, error) {
	var zero TicketPayload
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return zero, invalid()
	}
	body, sig := parts[0], parts[1]
	rawBody, err := b64.DecodeString(body)
	if err != nil {
		return zero, invalid()
	}
	var r rawTicket
	if err := json.Unmarshal(rawBody, &r); err != nil || r.Kid == nil {
		return zero, invalid()
	}
	key, ok := ring.Keys[*r.Kid]
	if !ok || ring.Compromised[*r.Kid] {
		return zero, invalid()
	}
	given, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(given, mac(key, body)) {
		return zero, invalid()
	}
	if r.V == nil || *r.V != 1 || r.Qid == nil || r.Cid == nil || r.Ep == nil || r.Iat == nil || r.Seq == nil && !seqPresent(rawBody) {
		return zero, invalid()
	}
	p := TicketPayload{V: 1, Kid: *r.Kid, Qid: *r.Qid, Cid: *r.Cid, Ep: int64(*r.Ep), Iat: int64(*r.Iat)}
	if math.IsNaN(*r.Ep) || math.IsInf(*r.Ep, 0) || math.IsNaN(*r.Iat) || math.IsInf(*r.Iat, 0) {
		return zero, invalid()
	}
	if r.Seq != nil && string(*r.Seq) != "null" {
		var f float64
		if json.Unmarshal(*r.Seq, &f) != nil {
			return zero, invalid()
		}
		s := int64(f)
		p.Seq = &s
	}
	return p, nil
}

// seqPresent distinguishes `"seq":null` (valid) from a missing seq key (invalid, as in TS).
func seqPresent(raw []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m["seq"]
	return ok
}
