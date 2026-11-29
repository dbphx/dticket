package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

func TestCfgHashRoundTrip(t *testing.T) {
	vi, closes := "Hạng GA đã hết vé.", int64(1_763_650_000_000)
	c := WrCfg{
		State: core.StatePaused, SessionID: "s1", Epoch: 7, Gen: 3, Version: 12, Rate: 70, Burst: 140, MaxActive: 21000,
		HoldRate: 150, HoldBudget: 6, AdmissionTtlS: 900, RedeemWindowS: 600, BrakeFactor: 0.49, HardPause: true,
		AutoBrake: true, RequirePhoneVerified: false, TurnstileMode: "strict", MessageVi: &vi,
		OpensAt: 1_763_640_000_000, PrequeueAt: 1_763_639_100_000, ClosesAt: &closes,
	}
	h := CfgToHash(c)
	require.Equal(t, "0.49", h["brakeFactor"])
	require.Equal(t, "70", h["rate"])
	require.Equal(t, "", h["messageEn"])
	require.Equal(t, "", h["autoHardPausedAt"])
	require.Equal(t, "1", h["hardPause"])
	require.Equal(t, c, HashToCfg(h))
	// absent autoBrake defaults to true; unknown turnstileMode to managed
	delete(h, "autoBrake")
	h["turnstileMode"] = "weird"
	got := HashToCfg(h)
	require.True(t, got.AutoBrake)
	require.Equal(t, "managed", got.TurnstileMode)
}

func TestEntryHashRoundTrip(t *testing.T) {
	seq, exp, jti := int64(3), int64(1_763_640_000_000), "j"
	e := Entry{Seq: &seq, Status: core.EntryAdmitted, Jti: &jti, AdmExp: &exp, HoldsUsed: 2}
	require.Equal(t, e, hashToEntry(EntryToHash(e)))
	require.Equal(t, Entry{Status: core.EntryPre}, hashToEntry(EntryToHash(Entry{Status: core.EntryPre})))
}

// Every file in lua/ is wired to exactly one script, and common.lua is the shared prefix.
func TestEmbeddedScriptsMatchDisk(t *testing.T) {
	files, err := filepath.Glob("lua/*.lua")
	require.NoError(t, err)
	require.Len(t, files, 40)
	used := map[string]bool{"common": true}
	for _, f := range scriptFiles {
		used[f] = true
	}
	require.Len(t, scripts, 39)
	for _, f := range files {
		name := filepath.Base(f[:len(f)-len(".lua")])
		require.True(t, used[name], "lua/%s.lua is not wired to a script", name)
		disk, err := os.ReadFile(f)
		require.NoError(t, err)
		require.Equal(t, string(disk), readLua(name))
	}
}
