package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func newTestCmdWithORASFlags() *cobra.Command {
	c := &cobra.Command{Use: "test"}
	addORASPullFlags(c)
	return c
}

func TestBuildORASPullOptions_Default(t *testing.T) {
	t.Parallel()
	c := newTestCmdWithORASFlags()
	if err := c.ParseFlags(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts, err := buildORASPullOptions(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.NoCache || opts.Offline {
		t.Errorf("expected zero options, got %+v", opts)
	}
}

func TestBuildORASPullOptions_NoCacheOnly(t *testing.T) {
	t.Parallel()
	c := newTestCmdWithORASFlags()
	if err := c.ParseFlags([]string{"--no-cache"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts, err := buildORASPullOptions(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !opts.NoCache || opts.Offline {
		t.Errorf("expected NoCache only, got %+v", opts)
	}
}

func TestBuildORASPullOptions_OfflineOnly(t *testing.T) {
	t.Parallel()
	c := newTestCmdWithORASFlags()
	if err := c.ParseFlags([]string{"--offline"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	opts, err := buildORASPullOptions(c)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.NoCache || !opts.Offline {
		t.Errorf("expected Offline only, got %+v", opts)
	}
}

func TestBuildORASPullOptions_MutualExclusion(t *testing.T) {
	t.Parallel()
	c := newTestCmdWithORASFlags()
	if err := c.ParseFlags([]string{"--no-cache", "--offline"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	_, err := buildORASPullOptions(c)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "--no-cache") || !strings.Contains(err.Error(), "--offline") {
		t.Errorf("error message should mention both flags: %v", err)
	}
}

func TestDiscoveryCacheRoot(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	want := filepath.Join("/tmp/xdg-cache", "tazuna")

	t.Run("default uses the cache", func(t *testing.T) {
		c := newTestCmdWithORASFlags()
		if err := c.ParseFlags(nil); err != nil {
			t.Fatalf("parse: %v", err)
		}
		if got := discoveryCacheRoot(c); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("--no-cache disables the cache", func(t *testing.T) {
		c := newTestCmdWithORASFlags()
		if err := c.ParseFlags([]string{"--no-cache"}); err != nil {
			t.Fatalf("parse: %v", err)
		}
		if got := discoveryCacheRoot(c); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})

	t.Run("command without --no-cache does not use the cache", func(t *testing.T) {
		c := &cobra.Command{Use: "test"}
		if got := discoveryCacheRoot(c); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}
