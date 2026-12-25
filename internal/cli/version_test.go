package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestVersionCmd(t *testing.T) {
	orig := Version

	t.Cleanup(func() { Version = orig })

	Version = "0.2.0-test"

	rootCmd := NewRootCmd()

	var buf bytes.Buffer

	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"version"})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("version command failed: %v", err)
	}

	if got := strings.TrimSpace(buf.String()); got != "0.2.0-test" {
		t.Fatalf("expected version 0.2.0-test, got %q", got)
	}
}

func TestVersionFlag(t *testing.T) {
	orig := Version

	t.Cleanup(func() { Version = orig })

	Version = "0.2.0-flag"

	for _, flag := range []string{"--version", "-v"} {
		rootCmd := NewRootCmd()

		var buf bytes.Buffer

		rootCmd.SetOut(&buf)
		rootCmd.SetErr(&buf)
		rootCmd.SetArgs([]string{flag})

		if err := rootCmd.Execute(); err != nil {
			t.Fatalf("%s failed: %v", flag, err)
		}

		if got := strings.TrimSpace(buf.String()); !strings.Contains(got, "0.2.0-flag") {
			t.Fatalf("%s: expected output containing 0.2.0-flag, got %q", flag, got)
		}
	}
}
