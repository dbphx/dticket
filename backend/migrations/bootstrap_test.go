package migrations

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// A concurrent -create-databases run may create the database or role between the existence check and CREATE.
func TestAlreadyExists(t *testing.T) {
	require.True(t, alreadyExists(fmt.Errorf("x: %w", &pgconn.PgError{Code: "42P04"})), "duplicate_database")
	require.True(t, alreadyExists(&pgconn.PgError{Code: "42710"}), "duplicate_object (role)")
	require.False(t, alreadyExists(&pgconn.PgError{Code: "42501"}))
	require.False(t, alreadyExists(errors.New("boom")))
	require.False(t, alreadyExists(nil))
}

// ErrLegacyDatabase sends the operator to the cutover README; the file it names must exist in the repo.
func TestErrLegacyDatabaseNamesAnExistingFile(t *testing.T) {
	const doc = "tools/dev/db-split/README.md"
	require.Contains(t, ErrLegacyDatabase.Error(), doc)
	_, err := os.Stat(filepath.Join("..", "..", doc))
	require.NoError(t, err)
}
