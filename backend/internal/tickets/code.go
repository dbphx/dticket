// Package tickets issues the tickets of a paid order (job tickets.issue, queued by payments in the tx that
// makes the order PAID) and queues the ticket e-mail.
package tickets

import "crypto/rand"

// Alphabet is Crockford base32 (no I, L, O, U).
const Alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// CodeLen is the length of a ticket code (50 bits).
const CodeLen = 10

// NewCode returns a random ticket code: CodeLen chars of Alphabet from crypto/rand (256 is a multiple of 32:
// a byte's low 5 bits are uniform).
func NewCode() (string, error) {
	var b [CodeLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = Alphabet[b[i]&31]
	}
	return string(b[:]), nil
}
