//go:build int

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

// -backfill-event-state in per-service mode: swapped owner DSNs are refused before any read or write
// (platform.VerifyDatabase on both pools); the right ones pass.
func TestBackfillEventStateVerifiesDatabases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dbs := testkit.StartServiceDBs(t)
	_, err := backfillEventState(ctx, dbs.Owner("commerce"), dbs.Owner("catalog"), true)
	require.ErrorContains(t, err, `pg database is "commerce", want "catalog"`)
	n, err := backfillEventState(ctx, dbs.Owner("catalog"), dbs.Owner("commerce"), true)
	require.NoError(t, err)
	require.Equal(t, 0, n, "empty databases")
}
