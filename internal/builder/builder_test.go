package builder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xenos76/errant/internal/config"
)

func TestIsNixURI(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"nix://channel:nixos-26.05?format=qcow", true},
		{"nix://flake:nixpkgs#nixos-26.05", true},
		{"https://cloud-images.ubuntu.com/noble.img", false},
		{"/path/to/image.qcow2", false},
		{"ubuntu/noble64", false},
	}

	for _, tt := range tests {
		got := IsNixURI(tt.input)
		if got != tt.want {
			t.Errorf("IsNixURI(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestParseNixURI(t *testing.T) {
	tests := []struct {
		name        string
		uri         string
		wantChannel string
		wantFlake   string
		wantFormat  string
	}{
		{
			name:        "ChannelWithFormat",
			uri:         "nix://channel:nixos-26.05?format=qcow",
			wantChannel: "nixos-26.05",
			wantFormat:  "qcow",
		},
		{
			name:       "FlakeURI",
			uri:        "nix://flake:nixpkgs#nixos-26.05?format=openstack",
			wantFlake:  "nixpkgs#nixos-26.05",
			wantFormat: "openstack",
		},
		{
			name:        "BareChannel",
			uri:         "nix://nixos-24.11",
			wantChannel: "nixos-24.11",
			wantFormat:  "qcow",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseNixURI(tc.uri)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if cfg.Channel != tc.wantChannel {
				t.Errorf("got channel %q, want %q", cfg.Channel, tc.wantChannel)
			}

			if cfg.Flake != tc.wantFlake {
				t.Errorf("got flake %q, want %q", cfg.Flake, tc.wantFlake)
			}

			if cfg.Format != tc.wantFormat {
				t.Errorf("got format %q, want %q", cfg.Format, tc.wantFormat)
			}
		})
	}
}

func TestCacheKey(t *testing.T) {
	cfg1 := config.ImageBuildConfig{
		Channel:  "nixos-26.05",
		Format:   "qcow",
		Packages: []string{"vim", "git"},
	}

	cfg2 := config.ImageBuildConfig{
		Channel:  "nixos-26.05",
		Format:   "qcow",
		Packages: []string{"vim", "git"},
	}

	cfg3 := config.ImageBuildConfig{
		Channel:  "nixos-26.05",
		Format:   "openstack",
		Packages: []string{"vim", "git"},
	}

	key1 := CacheKey("custom-node", cfg1)
	key2 := CacheKey("custom-node", cfg2)
	key3 := CacheKey("custom-node", cfg3)

	if key1 != key2 {
		t.Errorf("identical configs should produce identical cache keys: %s vs %s", key1, key2)
	}

	if key1 == key3 {
		t.Errorf("different formats should produce different cache keys: %s vs %s", key1, key3)
	}

	if !strings.HasSuffix(key1, ".qcow2") {
		t.Errorf("cache key should end with .qcow2, got %s", key1)
	}
}

func TestGenerateNixConfig(t *testing.T) {
	tmpDir := t.TempDir()
	targetPath := filepath.Join(tmpDir, "configuration.nix")

	cfg := config.ImageBuildConfig{
		Packages: []string{"vim", "socat"},
		Inline:   "networking.firewall.enable = false;",
	}

	if err := generateNixConfig(targetPath, cfg); err != nil {
		t.Fatalf("generateNixConfig failed: %v", err)
	}

	content, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("reading generated config: %v", err)
	}

	str := string(content)
	if !strings.Contains(str, "errant-base.nix") {
		t.Error("generated config missing base profile import")
	}

	if !strings.Contains(str, "vim") || !strings.Contains(str, "socat") {
		t.Error("generated config missing packages")
	}

	if !strings.Contains(str, "networking.firewall.enable = false;") {
		t.Error("generated config missing inline configuration")
	}
}

func TestParseNixURIErrorsAndCacheKeyDefaults(t *testing.T) {
	if _, err := ParseNixURI("https://example.com/img.qcow2"); err == nil {
		t.Fatal("expected error for non-nix URI")
	}

	if _, err := ParseNixURI("nix://channel:nixos-26.05?%zz"); err == nil {
		t.Fatal("expected error for invalid query string")
	}

	cacheName := CacheKey("", config.ImageBuildConfig{
		Channel: "nixos-26.05",
		Modules: []string{"./extra.nix"},
	})
	if !strings.HasPrefix(cacheName, "nixos-26.05-qcow-") {
		t.Errorf("expected default channel/format prefix, got %s", cacheName)
	}
}

func TestResolveBuiltArtifactAndCopyFile(t *testing.T) {
	tmpDir := t.TempDir()

	if _, err := resolveBuiltArtifact(filepath.Join(tmpDir, "missing")); err == nil {
		t.Fatal("expected error for missing outlink")
	}

	singleFile := filepath.Join(tmpDir, "direct.qcow2")
	if err := os.WriteFile(singleFile, []byte("diskdata"), 0o600); err != nil {
		t.Fatalf("writing single file: %v", err)
	}

	got, err := resolveBuiltArtifact(singleFile)
	if err != nil || got != singleFile {
		t.Fatalf("resolveBuiltArtifact(file) = (%q, %v), want %q", got, err, singleFile)
	}

	outDir := filepath.Join(tmpDir, "out-dir")
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		t.Fatalf("creating out dir: %v", err)
	}

	if _, err := resolveBuiltArtifact(outDir); err == nil {
		t.Fatal("expected error for empty output dir")
	}

	otherFile := filepath.Join(outDir, "raw.bin")
	if err := os.WriteFile(otherFile, []byte("raw"), 0o600); err != nil {
		t.Fatalf("writing raw file: %v", err)
	}

	if got, err := resolveBuiltArtifact(outDir); err != nil || got != otherFile {
		t.Fatalf("resolveBuiltArtifact(fallback) = (%q, %v), want %q", got, err, otherFile)
	}

	qcowFile := filepath.Join(outDir, "nixos.qcow2")
	if err := os.WriteFile(qcowFile, []byte("qcow"), 0o600); err != nil {
		t.Fatalf("writing qcow2 file: %v", err)
	}

	if got, err := resolveBuiltArtifact(outDir); err != nil || got != qcowFile {
		t.Fatalf("resolveBuiltArtifact(qcow2) = (%q, %v), want %q", got, err, qcowFile)
	}

	dst := filepath.Join(tmpDir, "copied.qcow2")
	if err := copyFile(qcowFile, dst); err != nil {
		t.Fatalf("copyFile failed: %v", err)
	}

	if err := copyFile(filepath.Join(tmpDir, "nope"), dst); err == nil {
		t.Fatal("expected error copying missing source")
	}
}

func TestBuildImageMockedNixAndCacheHit(t *testing.T) {
	origPath := os.Getenv("PATH")
	binDir := t.TempDir()
	cacheDir := t.TempDir()

	// Missing nix in PATH
	t.Setenv("PATH", binDir)

	cfg := config.ImageBuildConfig{Channel: "nixos-26.05", Modules: []string{"./mod.nix"}}
	if _, err := BuildImage(t.Context(), "test-img", cfg, cacheDir); err == nil {
		t.Fatal("expected error when nix is not in PATH")
	}

	// Fake nix binary that creates the -o output directory with a qcow2 file
	fakeNix := filepath.Join(binDir, "nix")
	script := "#!/bin/sh\n" +
		"while [ \"$#\" -gt 0 ]; do\n" +
		"  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; continue; fi\n" +
		"  shift\n" +
		"done\n" +
		"mkdir -p \"$out\"\n" +
		"printf 'fake-qcow2' > \"$out/nixos.qcow2\"\n"

	if err := os.WriteFile(fakeNix, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake nix: %v", err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+origPath)

	builtPath, err := BuildImage(t.Context(), "test-img", cfg, cacheDir)
	if err != nil {
		t.Fatalf("BuildImage failed: %v", err)
	}

	// Replace fake nix with a failing executable to prove cache hit skips rebuild.
	if err := os.WriteFile(fakeNix, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("rewriting fake nix: %v", err)
	}

	// Second call should hit cache immediately without invoking nix
	cachedPath, err := BuildImage(t.Context(), "test-img", cfg, cacheDir)
	if err != nil {
		t.Fatalf("BuildImage cache hit failed: %v", err)
	}

	if cachedPath != builtPath {
		t.Errorf("expected cached path %s, got %s", builtPath, cachedPath)
	}
}
