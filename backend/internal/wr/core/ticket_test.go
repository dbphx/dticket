package core

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func ring() TicketKeyring {
	return TicketKeyring{
		ActiveKid:   "k1",
		Keys:        map[string][]byte{"k1": bytes.Repeat([]byte{1}, 32), "k0": bytes.Repeat([]byte{2}, 32)},
		Compromised: map[string]bool{},
	}
}

func payload(kid string) TicketPayload {
	seq := int64(10)
	return TicketPayload{V: 1, Kid: kid, Qid: "main", Ep: 7, Cid: "c1", Seq: &seq, Iat: 1}
}

func requireInvalid(t *testing.T, err error) {
	t.Helper()
	var we *WrError
	require.ErrorAs(t, err, &we)
	require.Equal(t, ErrTicketInvalid, we.Code)
}

func TestTicketRoundTripAndTamper(t *testing.T) {
	tok, err := SignTicket(payload("k1"), ring())
	require.NoError(t, err)
	p, err := VerifyTicket(tok, ring())
	require.NoError(t, err)
	require.Equal(t, int64(10), *p.Seq)
	parts := strings.Split(tok, ".")
	raw, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	m["seq"] = 1
	nb, _ := json.Marshal(m)
	forged := base64.RawURLEncoding.EncodeToString(nb) + "." + parts[1]
	_, err = VerifyTicket(forged, ring())
	requireInvalid(t, err)
}

func TestTicketRejectsCompromisedKid(t *testing.T) {
	r := ring()
	tok, err := SignTicket(payload("k0"), r)
	require.NoError(t, err)
	r.Compromised["k0"] = true
	_, err = VerifyTicket(tok, r)
	requireInvalid(t, err)
}

func TestTicketAcceptsNonActiveKnownKid(t *testing.T) {
	tok, err := SignTicket(payload("k0"), ring())
	require.NoError(t, err)
	p, err := VerifyTicket(tok, ring())
	require.NoError(t, err)
	require.Equal(t, "k0", p.Kid)
}

func TestTicketRejectsUnknownAndMalformed(t *testing.T) {
	r := ring()
	_, err := SignTicket(payload("nope"), r)
	require.Error(t, err)
	for _, bad := range []string{"", "abc", "a.b.c", ".", "x.y"} {
		_, err := VerifyTicket(bad, r)
		requireInvalid(t, err)
	}
}

func TestTicketSeqNull(t *testing.T) {
	p := payload("k1")
	p.Seq = nil
	tok, err := SignTicket(p, ring())
	require.NoError(t, err)
	got, err := VerifyTicket(tok, ring())
	require.NoError(t, err)
	require.Nil(t, got.Seq)
}

func TestWrErrorStatuses(t *testing.T) {
	require.Equal(t, 410, NewWrError(ErrTicketExpired, nil).HTTPStatus())
	require.Equal(t, 400, HTTPStatus[ErrTicketInvalid])
	require.Equal(t, 429, HTTPStatus[ErrBusy])
	require.Equal(t, 503, HTTPStatus[ErrInventoryBusy])
	require.Equal(t, 403, HTTPStatus[ErrAdmissionExpired])
	require.Equal(t, StateOff, ToWrState(SessionScheduled))
	require.Equal(t, StateOff, ToWrState(SessionEnded))
	require.Equal(t, StateActive, ToWrState(SessionActive))
	require.Equal(t, "WR_TICKET_EXPIRED", NewWrError(ErrTicketExpired, nil).Error())
}
