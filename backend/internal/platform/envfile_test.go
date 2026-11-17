package platform

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadEnvFilesDoesNotOverride(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.env")
	b := filepath.Join(dir, "b.env")
	require.NoError(t, os.WriteFile(a, []byte("# c\nGO_T_SET=fromfile\nGO_T_NEW=one\nGO_T_Q=\"quoted\"\n"), 0o600))
	require.NoError(t, os.WriteFile(b, []byte("GO_T_NEW=two\nGO_T_B=b\n"), 0o600))
	t.Setenv("GO_T_SET", "fromenv")
	os.Unsetenv("GO_T_NEW")
	os.Unsetenv("GO_T_B")
	os.Unsetenv("GO_T_Q")
	t.Cleanup(func() { os.Unsetenv("GO_T_NEW"); os.Unsetenv("GO_T_B"); os.Unsetenv("GO_T_Q") })

	require.NoError(t, LoadEnvFiles(a, filepath.Join(dir, "missing.env"), b))
	require.Equal(t, "fromenv", os.Getenv("GO_T_SET"))
	require.Equal(t, "one", os.Getenv("GO_T_NEW"))
	require.Equal(t, "b", os.Getenv("GO_T_B"))
	require.Equal(t, "quoted", os.Getenv("GO_T_Q"))
}
