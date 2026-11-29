// Package tickets is ticketing (plan services-split Task 5): it consumes the order events of commerce
// (order.paid with the order snapshot, refunds and cancels), issues the tickets of a paid order once (job
// tickets.issue) in the ticketing schema and publishes tickets.issued through its own outbox and relay.
// Run by cmd/ticketing (TICKETING_MODE=service), or inside cmd/api (TICKETING_MODE=inprocess, the rollback).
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
