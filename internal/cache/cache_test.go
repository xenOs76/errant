package cache

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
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

	expectedFile := filepath.Join(tmpDir, "test-distro.qcow2")
	if cachedPath != expectedFile {
		t.Errorf("expected %s, got %s", expectedFile, cachedPath)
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

	if filepath.Base(cachedPath) != "distro.img" {
		t.Errorf("expected distro.img, got %s", filepath.Base(cachedPath))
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
