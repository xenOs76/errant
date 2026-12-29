package cache

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xenos76/errant/internal/builder"
	"github.com/xenos76/errant/internal/config"
)

func TestGetCacheDir(t *testing.T) {
	t.Setenv("ERRANT_CACHE_DIR", "/custom/cache/dir")

	if got := GetCacheDir(); got != "/custom/cache/dir" {
		t.Errorf("expected /custom/cache/dir, got %s", got)
	}

	t.Setenv("ERRANT_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", "/custom/xdg")

	if got := GetCacheDir(); got != "/custom/xdg/errant/images" {
		t.Errorf("expected /custom/xdg/errant/images, got %s", got)
	}

	t.Setenv("XDG_CACHE_HOME", "")

	if got := GetCacheDir(); got == "" {
		t.Error("expected non-empty fallback cache dir")
	}
}

func TestResolveImageLocalFile(t *testing.T) {
	localPath := "/tmp/local.img"

	got, err := ResolveImage(localPath)
	if err != nil {
		t.Fatalf("ResolveImage failed: %v", err)
	}

	if got != localPath {
		t.Errorf("expected %s, got %s", localPath, got)
	}
}

func TestResolveImageRemote(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpDir)

	// Start mock HTTP server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("mock image data"))
	}))
	defer server.Close()

	remoteURL := server.URL + "/test-distro.qcow2"

	cachedPath, err := ResolveImage(remoteURL)
	if err != nil {
		t.Fatalf("ResolveImage failed: %v", err)
	}

	if filepath.Dir(cachedPath) != tmpDir || !strings.HasSuffix(cachedPath, "-test-distro.qcow2") {
		t.Errorf("expected <hash>-test-distro.qcow2 in %s, got %s", tmpDir, cachedPath)
	}

	// Second resolve should hit cache directly
	secondPath, err := ResolveImage(remoteURL)
	if err != nil {
		t.Fatalf("second ResolveImage failed: %v", err)
	}

	if secondPath != cachedPath {
		t.Errorf("expected cached path %s, got %s", cachedPath, secondPath)
	}
}

func TestResolveClusterImageAndErrors(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpDir)

	if got, err := ResolveClusterImage(t.Context(), "", nil); err != nil || got != "" {
		t.Fatalf("ResolveClusterImage empty = (%q, %v), want empty", got, err)
	}

	gotLocal, err := ResolveClusterImage(t.Context(), "/local/image.qcow2", nil)
	if err != nil || gotLocal != "/local/image.qcow2" {
		t.Fatalf("ResolveClusterImage local = (%q, %v), want /local/image.qcow2", gotLocal, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing.img" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("cluster image"))
	}))
	defer server.Close()

	cachedPath, err := ResolveClusterImage(t.Context(), server.URL+"/distro.img", nil)
	if err != nil {
		t.Fatalf("ResolveClusterImage remote failed: %v", err)
	}

	if !strings.HasSuffix(filepath.Base(cachedPath), "-distro.img") {
		t.Errorf("expected <hash>-distro.img, got %s", filepath.Base(cachedPath))
	}

	if _, err := ResolveImage(server.URL + "/missing.img"); err == nil {
		t.Fatal("expected error for HTTP 404 image download")
	}

	if _, err := ResolveImage("http://127.0.0.1:1/unreachable.img"); err == nil {
		t.Fatal("expected error for unreachable server")
	}

	if _, err := ResolveClusterImage(t.Context(), "nix://channel:nixos-26.05?%zz", nil); err == nil {
		t.Fatal("expected error for invalid nix URI")
	}
}

func TestSetOutputAndDeclaredImages(t *testing.T) {
	var buf bytes.Buffer

	restore := SetOutput(&buf)
	_, _ = cacheStdout.Write([]byte("cached\n"))

	restore()

	require.Equal(t, "cached\n", buf.String())

	tmpDir := t.TempDir()
	t.Setenv("ERRANT_CACHE_DIR", tmpDir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("source-image"))
	}))
	defer server.Close()

	// Root URL without filename should fall back to image-<hash>.img.
	rootPath, err := resolveRemoteImage(t.Context(), server.URL+"/", tmpDir)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(filepath.Base(rootPath), "image-"))
	require.FileExists(t, rootPath)

	// Golden declared image with pre-cached target should resolve source and return cached target.
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)

	for _, tool := range []string{"qemu-img", "qemu-system-x86_64", "nix"} {
		require.NoError(t, os.WriteFile(filepath.Join(binDir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}

	goldenCfg := config.ImageBuildConfig{
		Builder: "libvirt",
		Source:  server.URL + "/base.qcow2",
	}
	targetPath := filepath.Join(tmpDir, builder.CacheKey("ubuntu-golden", goldenCfg))
	require.NoError(t, os.WriteFile(targetPath, []byte("golden"), 0o600))

	declared := map[string]config.ImageBuildConfig{
		"ubuntu-golden": goldenCfg,
		"bad-golden": {
			Builder: "libvirt",
			Source:  "http://127.0.0.1:1/unreachable.qcow2",
		},
		"nix-img": {
			Builder: "nixos-generators",
			Format:  "qcow",
			Flake:   ".#vm",
		},
	}

	gotGolden, err := ResolveClusterImage(t.Context(), "ubuntu-golden", declared)
	require.NoError(t, err)
	require.Equal(t, targetPath, gotGolden)

	_, err = ResolveClusterImage(t.Context(), "bad-golden", declared)
	require.ErrorContains(t, err, "resolving source image")

	nixTarget := filepath.Join(tmpDir, builder.CacheKey("nix-img", declared["nix-img"]))
	require.NoError(t, os.WriteFile(nixTarget, []byte("nix"), 0o600))

	gotNix, err := ResolveClusterImage(t.Context(), "nix-img", declared)
	require.NoError(t, err)
	require.Equal(t, nixTarget, gotNix)
}
