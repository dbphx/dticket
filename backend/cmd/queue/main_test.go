package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Same precedence as the TS dev scripts (node --env-file-if-exists=.env.example … .env … .env.local):
// the process env wins, then .env.local, then .env, then .env.example.
func TestLoadEnvFilesPrecedence(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o600))
	}
	write(".env.example", "Q_T_A=example\nQ_T_B=example\nQ_T_C=example\nQ_T_P=example\n")
	write(".env", "Q_T_B=dotenv\nQ_T_C=dotenv\n")
	write(".env.local", "Q_T_C=local\n")
	for _, k := range []string{"Q_T_A", "Q_T_B", "Q_T_C"} {
		require.NoError(t, os.Unsetenv(k))
		t.Cleanup(func() { _ = os.Unsetenv(k) })
	}
	t.Setenv("Q_T_P", "process")

	require.NoError(t, loadEnvFiles(root))
	require.Equal(t, "example", os.Getenv("Q_T_A"))
	require.Equal(t, "dotenv", os.Getenv("Q_T_B"))
	require.Equal(t, "local", os.Getenv("Q_T_C"))
	require.Equal(t, "process", os.Getenv("Q_T_P"))
}

func TestLoadEnvFilesFindsRootFromCwd(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env.example"), []byte("Q_T_ROOT=found\n"), 0o600))
	sub := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	t.Chdir(sub)
	require.NoError(t, os.Unsetenv("Q_T_ROOT"))
	t.Cleanup(func() { _ = os.Unsetenv("Q_T_ROOT") })
	require.NoError(t, loadEnvFiles(""))
	require.Equal(t, "found", os.Getenv("Q_T_ROOT"))
}
