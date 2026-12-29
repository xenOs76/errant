package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xenos76/errant/internal/builder"
	"github.com/xenos76/errant/internal/config"
	"github.com/xenos76/errant/internal/tui"
)

func TestIsImageFile(t *testing.T) {
	tests := []struct {
		filename string
		expected bool
	}{
		{"test.qcow2", true},
		{"disk.img", true},
		{"installer.iso", true},
		{"download.part", false},
		{"README.md", false},
		{"", false},
	}

	for _, tt := range tests {
		got := isImageFile(tt.filename)
		if got != tt.expected {
			t.Errorf("isImageFile(%q) = %v, want %v", tt.filename, got, tt.expected)
		}
	}
}

func TestImageListCmd(t *testing.T) {
	tmpCache := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpCache)

	// Create fake images
	f1 := filepath.Join(tmpCache, "fake-ubuntu.qcow2")
	if err := os.WriteFile(f1, make([]byte, 1024), 0o644); err != nil {
		t.Fatalf("writing fake image: %v", err)
	}

	f2 := filepath.Join(tmpCache, "fake-debian.img")
	if err := os.WriteFile(f2, make([]byte, 2048), 0o644); err != nil {
		t.Fatalf("writing fake image: %v", err)
	}

	rootCmd := NewRootCmd()

	var buf bytes.Buffer

	rootCmd.SetOut(&buf)
	rootCmd.SetErr(&buf)
	rootCmd.SetArgs([]string{"image", "list"})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("executing image list failed: %v", err)
	}
}

func TestImagePruneCmd(t *testing.T) {
	tmpCache := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpCache)

	partFile := filepath.Join(tmpCache, "download.qcow2.part")
	if err := os.WriteFile(partFile, []byte("temp"), 0o644); err != nil {
		t.Fatalf("writing part file: %v", err)
	}

	imgFile := filepath.Join(tmpCache, "complete.qcow2")
	if err := os.WriteFile(imgFile, []byte("ready"), 0o644); err != nil {
		t.Fatalf("writing img file: %v", err)
	}

	// First prune without --all should only delete .part
	cmd1 := NewRootCmd()
	cmd1.SetArgs([]string{"image", "prune"})

	if err := cmd1.Execute(); err != nil {
		t.Fatalf("executing image prune: %v", err)
	}

	if _, err := os.Stat(partFile); !os.IsNotExist(err) {
		t.Error("expected part file to be removed")
	}

	if _, err := os.Stat(imgFile); err != nil {
		t.Errorf("expected complete image to remain, got err: %v", err)
	}

	// Prune with --all should remove complete image
	cmd2 := NewRootCmd()
	cmd2.SetArgs([]string{"image", "prune", "--all"})

	if err := cmd2.Execute(); err != nil {
		t.Fatalf("executing image prune --all: %v", err)
	}

	if _, err := os.Stat(imgFile); !os.IsNotExist(err) {
		t.Error("expected complete image to be removed with --all")
	}
}

func TestImageBuildCmd_MissingRecipe(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "Errantfile.yaml")

	content := `
version: "2"
project: test-image-build
network:
  subnet: "192.168.56.0/24"
topologies:
  standard:
    nodes:
      - name: vm-1
        ip: 192.168.56.10
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatalf("writing Errantfile: %v", err)
	}

	cmd := NewRootCmd()
	cmd.SetArgs([]string{"image", "build", "nonexistent-recipe", "-c", cfgPath})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for nonexistent recipe, got nil")
	}
}

func TestImageListCmd_EmptyCache(t *testing.T) {
	t.Setenv("ERRANT_CACHE_DIR", filepath.Join(t.TempDir(), "nonexistent"))

	cmd := NewRootCmd()
	cmd.SetArgs([]string{"image", "list"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected empty image list to succeed, got: %v", err)
	}
}

func TestImageBuildCmd_NoDeclaredAndSuccess(t *testing.T) {
	tmpDir := t.TempDir()
	tmpCache := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpCache)

	emptyCfg := filepath.Join(tmpDir, "Errantfile-empty.yaml")
	emptyContent := `
version: "1"
project: test-empty-images
network:
  subnet: "192.168.56.0/24"
topologies:
  standard:
    nodes:
      - name: vm-1
        ip: 192.168.56.10
`
	require.NoError(t, os.WriteFile(emptyCfg, []byte(emptyContent), 0o644))

	cmdEmpty := NewRootCmd()
	cmdEmpty.SetArgs([]string{"image", "build", "-c", emptyCfg})
	require.NoError(t, cmdEmpty.Execute())

	// Invalid nix:// URI should be handled by buildFromURIOrAlias and return parse error.
	cmdNix := NewRootCmd()
	cmdNix.SetArgs([]string{"image", "build", "nix://channel:nixos-26.05?%zz"})
	require.Error(t, cmdNix.Execute())

	// Valid declared golden image with pre-cached target + fake qemu binaries.
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)

	for _, tool := range []string{"qemu-img", "qemu-system-x86_64"} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}

	srcImg := filepath.Join(tmpDir, "base.qcow2")
	require.NoError(t, os.WriteFile(srcImg, []byte("base"), 0o600))

	imgCfg := config.ImageBuildConfig{
		Builder: "libvirt",
		Source:  srcImg,
	}
	cachedTarget := filepath.Join(tmpCache, builder.CacheKey("ubuntu-golden", imgCfg))
	require.NoError(t, os.WriteFile(cachedTarget, []byte("cached"), 0o600))

	validCfg := filepath.Join(tmpDir, "Errantfile.yaml")
	validContent := `
version: "1"
project: test-image-build
images:
  ubuntu-golden:
    builder: libvirt
    source: ` + srcImg + `
network:
  subnet: "192.168.56.0/24"
topologies:
  standard:
    nodes:
      - name: vm-1
        ip: 192.168.56.10
`
	require.NoError(t, os.WriteFile(validCfg, []byte(validContent), 0o644))

	cmdNamed := NewRootCmd()
	cmdNamed.SetArgs([]string{"image", "build", "ubuntu-golden", "-c", validCfg})
	require.NoError(t, cmdNamed.Execute())

	cmdAll := NewRootCmd()
	cmdAll.SetArgs([]string{"image", "build", "-c", validCfg})
	require.NoError(t, cmdAll.Execute())
}

func TestImageListAndPruneEdgeCases(t *testing.T) {
	tmpCache := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpCache)

	// Non-image file and subdirectory only.
	require.NoError(t, os.Mkdir(filepath.Join(tmpCache, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpCache, "notes.txt"), []byte("hi"), 0o644))

	listCmd := NewRootCmd()
	listCmd.SetArgs([]string{"image", "list"})
	require.NoError(t, listCmd.Execute())

	pruneNothing := NewRootCmd()
	pruneNothing.SetArgs([]string{"image", "prune"})
	require.NoError(t, pruneNothing.Execute())

	t.Setenv("ERRANT_CACHE_DIR", filepath.Join(t.TempDir(), "missing"))

	pruneMissing := NewRootCmd()
	pruneMissing.SetArgs([]string{"image", "prune"})
	require.NoError(t, pruneMissing.Execute())
}

func TestRunWithTUIHelper(t *testing.T) {
	origPlain := plainOutput
	plainOutput = true

	defer func() { plainOutput = origPlain }()

	r := tui.NewRunner("Test", []string{"step1"}, tui.Options{Plain: true})
	restore := bindRunnerOutputs(r)
	restore()

	err := runWithTUI(t.Context(), "Test", []string{"step1"}, func(runner *tui.Runner) error {
		runner.StartTask(0)
		runner.CompleteTask(0)

		return nil
	})
	require.NoError(t, err)
}
