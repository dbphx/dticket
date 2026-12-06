package wrredis_test

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/contracts/wrredis"
)

// keysGolden is the Redis key contract between the waiting room (owner) and commerce (the guard, apihealth):
// a key renamed on one side only would silently split them, so both sides build their keys here and this
// file pins every name.
type keysGolden struct {
	Qid    string            `json:"qid"`
	Keys   map[string]string `json:"keys"`
	KeyFns map[string]string `json:"keyFns"`
}

func TestKeysGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/keys.golden.json")
	require.NoError(t, err)
	var g keysGolden
	require.NoError(t, json.Unmarshal(raw, &g))
	k := wrredis.NewKeys(g.Qid)
	got := map[string]string{
		"prefix": k.Prefix, "cfg": k.Cfg, "boot": k.Boot, "issued": k.Issued, "ceiling": k.Ceiling, "serving": k.Serving,
		"activeClock": k.ActiveClock, "passed": k.Passed, "pre": k.Pre, "preSnap": k.PreSnap, "active": k.Active,
		"bucket1": k.Bucket1, "bucket2": k.Bucket2, "health": k.Health, "leader": k.Leader, "openLock": k.OpenLock,
		"openSeal": k.OpenSeal, "gap": k.Gap, "status": k.Status, "failoverEvent": k.FailoverEvent,
		"writerLag": k.WriterLag, "apiHealth": k.ApiHealth, "touched": k.Touched, "touchedCursor": k.TouchedCursor,
		"carried": k.Carried, "armed": k.Armed, "door": k.Door, "line": k.Line,
	}
	require.Equal(t, g.Keys, got)
	require.Equal(t, g.KeyFns, map[string]string{
		"entry": k.Entry("c1"), "rvJti": k.RvJti("j1"), "rvCid": k.RvCid("c1"), "stats": k.Stats(1763640000),
		"rlJoin": k.RlJoin("c1"), "armedValue": wrredis.ArmedValue(7, "s1"),
	})
	ep, sid, ok := wrredis.ParseArmed("7:s1")
	require.Equal(t, []any{int64(7), "s1", true}, []any{ep, sid, ok})
	for _, bad := range []string{"", "s1", "0:s1", "x:s1", "7:"} {
		_, _, ok := wrredis.ParseArmed(bad)
		require.False(t, ok, bad)
	}
}

// The shared scripts' SHA1 (EVALSHA) is pinned: a change to a script both sides run is a contract change,
// made here on purpose (and mirrored in the golden), never by drift. The guard and wr/store check that they
// load exactly these (TestGuardLoadsContractScripts, TestStoreLoadsContractScripts).
func TestScriptsHashStable(t *testing.T) {
	golden := map[string]string{
		"hold_budget": "b2f4edc4feeb761d243b82747ee45840b60108d5",
	}
	scripts := wrredis.Scripts()
	require.Len(t, scripts, len(golden))
	for name, sha := range golden {
		s, ok := scripts[name]
		require.True(t, ok, name)
		sum := sha1.Sum([]byte(wrredis.Source(name)))
		require.Equal(t, hex.EncodeToString(sum[:]), s.Hash(), "%s: the script's hash is the SHA1 of its source", name)
		require.Equal(t, sha, s.Hash(), "%s: the shared script changed: update this golden on purpose", name)
	}
	require.Equal(t, scripts["hold_budget"].Hash(), wrredis.HoldBudget.Hash())
}
