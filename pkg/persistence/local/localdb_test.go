package local

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetDbPathRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"..", "../escape", "sub/../../escape", "/etc/passwd"} {
		_, err := GetDbPath(bad)
		require.Error(t, err, "path %q must be rejected", bad)
	}

	okPath, err := GetDbPath("unit_safe_db")
	require.NoError(t, err)
	require.Contains(t, okPath, filepath.Join("db", "unit_safe_db", "unit_safe_db"))
}

func TestGetDbFileInfoMissingFileReturnsZeroWithoutPanic(t *testing.T) {
	modTime, size := GetDbFileInfo(filepath.Join(t.TempDir(), "does-not-exist.ldb"))
	require.True(t, modTime.IsZero())
	require.Zero(t, size)
}
