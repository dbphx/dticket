package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKeysBuildEverySection53Key(t *testing.T) {
	k := NewKeys("main")
	require.Equal(t, "wr:main:", k.Prefix)
	require.Equal(t, []string{
		"wr:main:cfg", "wr:main:boot", "wr:main:issued", "wr:main:ceiling", "wr:main:serving",
		"wr:main:activeClock", "wr:main:passed", "wr:main:pre", "wr:main:pre:snap", "wr:main:active",
		"wr:main:bucket1", "wr:main:bucket2", "wr:main:health", "wr:main:leader", "wr:main:openLock",
		"wr:main:status",
	}, []string{k.Cfg, k.Boot, k.Issued, k.Ceiling, k.Serving, k.ActiveClock, k.Passed, k.Pre, k.PreSnap,
		k.Active, k.Bucket1, k.Bucket2, k.Health, k.Leader, k.OpenLock, k.Status})
	require.Equal(t, "wr:main:e:c1", k.Entry("c1"))
	require.Equal(t, "wr:main:rv:j1", k.RvJti("j1"))
	require.Equal(t, "wr:main:rvc:c1", k.RvCid("c1"))
	require.Equal(t, "wr:main:stats:1763640000", k.Stats(1763640000))
	require.Equal(t, "wr:main:carried", k.Carried)
	require.Equal(t, "wr:other:cfg", NewKeys("other").Cfg)
}
