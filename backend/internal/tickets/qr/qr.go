// Package qr is the signed ticket QR (spec 03 §3.1): a compact big-endian binary payload signed with Ed25519,
// carried as "DT1:" + base45 so the QR uses alphanumeric mode. packages/qr is the TS twin; both are pinned by
// testdata/vectors.json.
//
// Layout: fmt(1)=0x01 ‖ flags(1, bit0 seated) ‖ kid(2) ‖ ticket_id(16) ‖ show_id(16) ‖ ticket_type_no(2) ‖
// version(1) ‖ issued_at(4, unix s) ‖ seat_len(1, ≤24) ‖ seat_label(UTF-8) ‖ sig(64).
// sig = Ed25519 over DomainPrefix ‖ every byte before sig. No show time, price or buyer data is in the QR.
package qr

import (
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// Prefix starts every QR text; a different prefix (DT2: …) is a format this build does not read.
	Prefix = "DT1:"
	// DomainPrefix is signed before the payload bytes and never transmitted.
	DomainPrefix = "dticket/qr/v1"
	// MaxSeatLen is the seat_label limit in bytes.
	MaxSeatLen = 24
	// MaxTextLen is the longest valid text (a 24-byte seat: 132 bytes → 198 base45 characters, plus Prefix).
	// Parse refuses anything longer before decoding it (a scanner can hand over arbitrary input).
	MaxTextLen = len(Prefix) + (headerLen+MaxSeatLen+ed25519.SignatureSize)/2*3

	formatV1   = 0x01
	flagSeated = 0x01
	headerLen  = 44 // bytes before seat_label
)

var (
	ErrMalformed    = errors.New("qr: malformed")
	ErrBadSignature = errors.New("qr: bad signature")
	ErrUnknownKid   = errors.New("qr: unknown kid")
)

// Payload is what a QR carries. Seat == "" is general admission (flags bit0 clear).
type Payload struct {
	Kid      uint16
	TicketID uuid.UUID
	ShowID   uuid.UUID
	TypeNo   uint16
	Version  uint8
	IssuedAt time.Time // whole seconds; Parse returns it in UTC
	Seat     string
}

func (p Payload) marshal() ([]byte, error) {
	if len(p.Seat) > MaxSeatLen {
		return nil, fmt.Errorf("qr: seat label is %d bytes, max %d", len(p.Seat), MaxSeatLen)
	}
	if !utf8.ValidString(p.Seat) {
		return nil, errors.New("qr: seat label is not UTF-8")
	}
	at := p.IssuedAt.Unix()
	if at < 0 || at > 0xFFFFFFFF {
		return nil, errors.New("qr: issued_at does not fit uint32 unix seconds")
	}
	b := make([]byte, headerLen, headerLen+len(p.Seat)+ed25519.SignatureSize)
	b[0] = formatV1
	if p.Seat != "" {
		b[1] = flagSeated
	}
	binary.BigEndian.PutUint16(b[2:4], p.Kid)
	copy(b[4:20], p.TicketID[:])
	copy(b[20:36], p.ShowID[:])
	binary.BigEndian.PutUint16(b[36:38], p.TypeNo)
	b[38] = p.Version
	binary.BigEndian.PutUint32(b[39:43], uint32(at))
	b[43] = byte(len(p.Seat))
	return append(b, p.Seat...), nil
}

func signedMessage(body []byte) []byte {
	return append([]byte(DomainPrefix), body...)
}

// Sign returns the QR text for p, signed by key (p.Kid must name key for verifiers).
func Sign(p Payload, key ed25519.PrivateKey) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("qr: bad Ed25519 private key")
	}
	body, err := p.marshal()
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(key, signedMessage(body))
	return Prefix + encodeBase45(append(body, sig...)), nil
}

// Parse decodes s without checking the signature. signed is DomainPrefix ‖ the bytes before sig, i.e. exactly
// the message sig must verify over. Every structural problem is ErrMalformed.
func Parse(s string) (p Payload, signed, sig []byte, err error) {
	if len(s) > MaxTextLen {
		return Payload{}, nil, nil, ErrMalformed
	}
	rest, ok := strings.CutPrefix(s, Prefix)
	if !ok {
		return Payload{}, nil, nil, ErrMalformed
	}
	b, err := decodeBase45(rest)
	if err != nil || len(b) < headerLen+ed25519.SignatureSize {
		return Payload{}, nil, nil, ErrMalformed
	}
	seatLen := int(b[43])
	if b[0] != formatV1 || seatLen > MaxSeatLen || len(b) != headerLen+seatLen+ed25519.SignatureSize {
		return Payload{}, nil, nil, ErrMalformed
	}
	// only bit0 is defined in v1 (bit1 = dynamic QR is P3, not built), and it must agree with seat_len
	if b[1]&^flagSeated != 0 || (b[1]&flagSeated != 0) != (seatLen > 0) {
		return Payload{}, nil, nil, ErrMalformed
	}
	seat := b[headerLen : headerLen+seatLen]
	if !utf8.Valid(seat) {
		return Payload{}, nil, nil, ErrMalformed
	}
	p = Payload{
		Kid:      binary.BigEndian.Uint16(b[2:4]),
		TypeNo:   binary.BigEndian.Uint16(b[36:38]),
		Version:  b[38],
		IssuedAt: time.Unix(int64(binary.BigEndian.Uint32(b[39:43])), 0).UTC(),
		Seat:     string(seat),
	}
	copy(p.TicketID[:], b[4:20])
	copy(p.ShowID[:], b[20:36])
	body := b[:headerLen+seatLen]
	return p, signedMessage(body), append([]byte(nil), b[len(body):]...), nil
}

// Verify parses s and checks its signature against keys[kid]: ErrMalformed, ErrUnknownKid or ErrBadSignature.
// keys holds every kid a verifier accepts (ACTIVE and RETIRED); a REVOKED kid is simply absent.
func Verify(s string, keys map[uint16]ed25519.PublicKey) (Payload, error) {
	p, signed, sig, err := Parse(s)
	if err != nil {
		return Payload{}, err
	}
	pub, ok := keys[p.Kid]
	if !ok {
		return Payload{}, ErrUnknownKid
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, signed, sig) {
		return Payload{}, ErrBadSignature
	}
	return p, nil
}

// Code maps a Verify error to the shared result code (the packages/qr VerifyResult codes): OK for nil.
func Code(err error) string {
	switch {
	case err == nil:
		return "OK"
	case errors.Is(err, ErrUnknownKid):
		return "UNKNOWN_KID"
	case errors.Is(err, ErrBadSignature):
		return "BAD_SIGNATURE"
	default:
		return "MALFORMED"
	}
}
