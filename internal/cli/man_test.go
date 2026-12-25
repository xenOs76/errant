package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManCmd(t *testing.T) {
	dest := t.TempDir()

	rootCmd := NewRootCmd()
	rootCmd.SetArgs([]string{"man", "--dest-dir", dest})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("man command failed: %v", err)
	}

	rootMan := filepath.Join(dest, "errant.1")
	if _, err := os.Stat(rootMan); err != nil {
		t.Fatalf("expected generated manpage %s: %v", rootMan, err)
	}
}
