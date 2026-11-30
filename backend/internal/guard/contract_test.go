package guard

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/contracts/wrredis"
)

// Commerce's side of the shared Redis contract: valve 2 runs the contract's hold_budget.lua (the SHA the
// queue's store pins too) and builds its keys with the contract's builder.
func TestGuardLoadsContractScripts(t *testing.T) {
	require.Equal(t, wrredis.Scripts()["hold_budget"].Hash(), holdBudgetScript.Hash())
	require.Equal(t, "b2f4edc4feeb761d243b82747ee45840b60108d5", holdBudgetScript.Hash())
	v := NewHoldValve(HoldValveOptions{Qid: "ev1"})
	require.Equal(t, wrredis.NewKeys("ev1"), v.k)
}
