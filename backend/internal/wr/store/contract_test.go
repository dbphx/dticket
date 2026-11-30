package store

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/contracts/wrredis"
)

// The queue's side of the shared Redis contract: the store's own scripts and the contract's shared ones are
// distinct (no name clash, nothing duplicated into lua/), and the shared ones are exactly the contract's SHAs.
func TestStoreLoadsContractScripts(t *testing.T) {
	shared := ContractScripts()
	require.NotEmpty(t, shared)
	for name, s := range shared {
		require.Equal(t, wrredis.Scripts()[name].Hash(), s.Hash(), name)
		_, own := luaFS.ReadFile("lua/" + name + ".lua")
		require.Error(t, own, "%s.lua lives in the contract package only", name)
	}
	require.Equal(t, "b2f4edc4feeb761d243b82747ee45840b60108d5", shared["hold_budget"].Hash())
}
