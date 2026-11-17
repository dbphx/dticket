package core

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

type golden struct {
	Keys    map[string]string `json:"keys"`
	KeyFns  map[string]string `json:"keyFns"`
	Shuffle struct {
		SeedHex string `json:"seedHex"`
		Items   []int  `json:"items"`
		Out     []int  `json:"out"`
	} `json:"shuffle"`
	Step []struct {
		Input struct {
			Rate, BrakeFactor, RedeemRatio, Backlog, Active, MaxActive, Issued, Serving float64
		} `json:"input"`
		Out int `json:"out"`
	} `json:"step"`
	Ticket struct {
		Kid            string        `json:"kid"`
		KeyHex         string        `json:"keyHex"`
		Payload        TicketPayload `json:"payload"`
		Token          string        `json:"token"`
		PayloadNullSeq TicketPayload `json:"payloadNullSeq"`
		TokenNullSeq   string        `json:"tokenNullSeq"`
	} `json:"ticket"`
	Retry []struct {
		Backlog, EffRate, Rand float64
		Out                    int
	} `json:"retry"`
}

func loadGolden(t *testing.T) golden {
	t.Helper()
	b, err := os.ReadFile("testdata/golden.json")
	require.NoError(t, err)
	var g golden
	require.NoError(t, json.Unmarshal(b, &g))
	return g
}

func goldenRing(t *testing.T, g golden) TicketKeyring {
	key, err := hex.DecodeString(g.Ticket.KeyHex)
	require.NoError(t, err)
	return TicketKeyring{ActiveKid: g.Ticket.Kid, Keys: map[string][]byte{g.Ticket.Kid: key}, Compromised: map[string]bool{}}
}

func TestGoldenKeys(t *testing.T) {
	g := loadGolden(t)
	k := NewKeys("main")
	got := map[string]string{
		"prefix": k.Prefix, "cfg": k.Cfg, "boot": k.Boot, "issued": k.Issued, "ceiling": k.Ceiling,
		"serving": k.Serving, "activeClock": k.ActiveClock, "passed": k.Passed, "pre": k.Pre, "preSnap": k.PreSnap,
		"active": k.Active, "bucket1": k.Bucket1, "bucket2": k.Bucket2, "health": k.Health, "leader": k.Leader,
		"openLock": k.OpenLock, "openSeal": k.OpenSeal, "gap": k.Gap, "status": k.Status,
		"failoverEvent": k.FailoverEvent, "writerLag": k.WriterLag,
	}
	require.Equal(t, g.Keys, got)
	require.Equal(t, g.KeyFns, map[string]string{
		"entry": k.Entry("c1"), "rvJti": k.RvJti("j1"), "rvCid": k.RvCid("c1"),
		"stats": k.Stats(1763640000), "rlJoin": k.RlJoin("c1"),
	})
}

func TestGoldenShuffle(t *testing.T) {
	g := loadGolden(t)
	seed, err := hex.DecodeString(g.Shuffle.SeedHex)
	require.NoError(t, err)
	out, err := SeededShuffle(g.Shuffle.Items, seed)
	require.NoError(t, err)
	require.Equal(t, g.Shuffle.Out, out)
}

func TestGoldenStep(t *testing.T) {
	g := loadGolden(t)
	require.Len(t, g.Step, 5)
	for _, c := range g.Step {
		in := StepInput{Rate: c.Input.Rate, BrakeFactor: c.Input.BrakeFactor, RedeemRatio: c.Input.RedeemRatio,
			Backlog: c.Input.Backlog, Active: c.Input.Active, MaxActive: c.Input.MaxActive,
			Issued: c.Input.Issued, Serving: c.Input.Serving}
		require.Equal(t, c.Out, ComputeStep(in), "%+v", in)
	}
	for _, c := range g.Retry {
		x := c.Rand
		require.Equal(t, c.Out, RetryAfterMs(c.Backlog, c.EffRate, func() float64 { return x }))
	}
}

func TestGoldenTicketVerifies(t *testing.T) {
	g := loadGolden(t)
	r := goldenRing(t, g)
	p, err := VerifyTicket(g.Ticket.Token, r)
	require.NoError(t, err)
	require.Equal(t, g.Ticket.Payload, p)
	p2, err := VerifyTicket(g.Ticket.TokenNullSeq, r)
	require.NoError(t, err)
	require.Nil(t, p2.Seq)
}

func TestGoTicketMatchesTSBytes(t *testing.T) {
	g := loadGolden(t)
	r := goldenRing(t, g)
	tok, err := SignTicket(g.Ticket.Payload, r)
	require.NoError(t, err)
	require.Equal(t, g.Ticket.Token, tok)
	tok, err = SignTicket(g.Ticket.PayloadNullSeq, r)
	require.NoError(t, err)
	require.Equal(t, g.Ticket.TokenNullSeq, tok)
}
