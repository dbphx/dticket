package orders

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
)

// The create route must never be mounted without the AdmissionGuard (fail closed).
func TestNewRequiresGuard(t *testing.T) {
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{})
	require.Panics(t, func() { New(NewService(nil, nil), auth, nil) })
	require.Panics(t, func() { New(nil, auth, nil) })
}
