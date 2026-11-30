package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
)

// The commerce client retries the idempotent reads on UNAVAILABLE, the drift check's GetAppliedVersions
// included (its proto comment: "A read: retried on UNAVAILABLE"); writes never.
func TestCommerceRetryReads(t *testing.T) {
	reads := commerceRetryReads()
	m := func(full string) string { return strings.TrimPrefix(full, "/") } // ReadMethods: "pkg.Service/Method"
	require.Contains(t, reads, m(commercev1.SaleControlService_GetAppliedVersions_FullMethodName))
	require.Contains(t, reads, m(commercev1.InventoryAdminService_GetInventory_FullMethodName))
	require.Contains(t, reads, m(commercev1.ReportService_GetEventSales_FullMethodName))
	require.NotContains(t, reads, m(commercev1.SaleControlService_ApplyEventState_FullMethodName))
	require.NotContains(t, reads, m(commercev1.InventoryAdminService_SetCapacity_FullMethodName))
}
