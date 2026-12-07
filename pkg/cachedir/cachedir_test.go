package cachedir_test

import (
	"path/filepath"
	"testing"

	"github.com/pepabo/tazuna/pkg/cachedir"
	"github.com/stretchr/testify/require"
)

func TestRoot_XDGCacheHome(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	got, err := cachedir.Root()
	require.NoError(t, err)
	require.Equal(t, filepath.Join("/tmp/xdg-cache", "tazuna"), got)
}

func TestRoot_Home(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", home)
	got, err := cachedir.Root()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, ".cache", "tazuna"), got)
}
