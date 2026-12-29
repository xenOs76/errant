package builder

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xenos76/errant/internal/config"
)

func TestIsGoldenBuilder(t *testing.T) {
	if !IsGoldenBuilder(config.ImageBuildConfig{Builder: "libvirt"}) {
		t.Error("expected libvirt to be recognized as golden builder")
	}

	if !IsGoldenBuilder(config.ImageBuildConfig{Builder: "qemu"}) {
		t.Error("expected qemu to be recognized as golden builder")
	}

	if IsGoldenBuilder(config.ImageBuildConfig{Builder: "nixos-generators"}) {
		t.Error("did not expect nixos-generators to be recognized as golden builder")
	}
}

func TestCacheKeyIncludesSourceAndEnv(t *testing.T) {
	base := config.ImageBuildConfig{
		Builder: "libvirt",
		Source:  "https://example.com/a.img",
		Env:     map[string]string{"K8S_VERSION": "1.36.0"},
	}
	diffSource := base
	diffSource.Source = "https://example.com/b.img"

	diffEnv := base
	diffEnv.Env = map[string]string{"K8S_VERSION": "1.37.0"}

	if CacheKey("ubuntu", base) == CacheKey("ubuntu", diffSource) {
		t.Error("expected different CacheKey when source changes")
	}

	if CacheKey("ubuntu", base) == CacheKey("ubuntu", diffEnv) {
		t.Error("expected different CacheKey when env changes")
	}
}

func TestRenderGoldenUserData(t *testing.T) {
	cfg := config.ImageBuildConfig{
		Builder:  "libvirt",
		Source:   "/tmp/base.img",
		Packages: []string{"socat", "vim"},
		Env:      map[string]string{"FOO": "bar"},
		Inline:   "apt-get update\napt-get upgrade -y",
	}

	ud := renderGoldenUserData(cfg, "")

	for _, want := range []string{
		"#cloud-config",
		"qemu-guest-agent",
		"socat",
		"export FOO='bar'",
		"apt-get upgrade -y",
		"cloud-init clean --logs",
		"truncate -s 0 /etc/machine-id",
		goldenOKMarker,
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("expected rendered user-data to contain %q, got:\n%s", want, ud)
		}
	}

	udSSH := renderGoldenUserData(
		config.ImageBuildConfig{
			Builder:  "libvirt",
			Playbook: "site.yml",
			Inline:   "echo ok",
			Env:      map[string]string{"MULTI": "line1\nline2"},
		},
		"ssh-ed25519 AAAA test",
	)
	if !strings.Contains(udSSH, "ssh-ed25519 AAAA test") || strings.Contains(udSSH, "poweroff -f") {
		t.Errorf("unexpected Ansible-mode user-data:\n%s", udSSH)
	}

	if !strings.Contains(udSSH, "      line2'\n") {
		t.Errorf("expected indented multiline env line in user-data:\n%s", udSSH)
	}
}

func TestCacheKeyIncludesPlaybookAndExtraVars(t *testing.T) {
	base := config.ImageBuildConfig{
		Builder:   "libvirt",
		Source:    "https://example.com/a.img",
		Playbook:  "playbooks/a.yml",
		ExtraVars: map[string]string{"k8s_version": "1.37.0-1.1"},
	}
	diffPlaybook := base
	diffPlaybook.Playbook = "playbooks/b.yml"

	diffVars := base
	diffVars.ExtraVars = map[string]string{"k8s_version": "1.38.0-1.1"}

	if CacheKey("k8s", base) == CacheKey("k8s", diffPlaybook) {
		t.Error("expected different CacheKey when playbook changes")
	}

	if CacheKey("k8s", base) == CacheKey("k8s", diffVars) {
		t.Error("expected different CacheKey when extra_vars changes")
	}
}

func TestWriteCloudInitISO(t *testing.T) {
	isoPath := filepath.Join(t.TempDir(), "cidata.iso")
	if err := writeCloudInitISO(isoPath, "#cloud-config\n", "instance-id: test\n"); err != nil {
		t.Fatalf("writeCloudInitISO failed: %v", err)
	}

	data, err := os.ReadFile(isoPath)
	if err != nil {
		t.Fatalf("reading generated ISO: %v", err)
	}

	if len(data) < 20*isoSectorSize {
		t.Fatalf("ISO too small: %d bytes", len(data))
	}

	pvd := data[16*isoSectorSize : 17*isoSectorSize]
	if string(pvd[1:6]) != "CD001" {
		t.Errorf("expected CD001 signature, got %q", string(pvd[1:6]))
	}

	if !strings.HasPrefix(string(pvd[40:72]), "cidata") {
		t.Errorf("expected volume id cidata, got %q", string(pvd[40:72]))
	}
}

func TestSetOutputGoldenAndTailLines(t *testing.T) {
	var out, errOut bytes.Buffer

	restore := SetOutput(&out, &errOut)
	_, _ = goldenStdout.Write([]byte("hello"))
	_, _ = goldenStderr.Write([]byte("err"))

	restore()

	require.Equal(t, "hello", out.String())
	require.Equal(t, "err", errOut.String())

	require.Equal(t, "a\nb", tailLines("a\nb", 5))
	require.Equal(t, "b\nc", tailLines("a\nb\nc", 2))
}

func TestFreeLocalPortAndEphemeralSSHKey(t *testing.T) {
	t.Parallel()

	port, err := freeLocalPort()
	require.NoError(t, err)
	require.Positive(t, port)

	dir := t.TempDir()
	privPath, pubKey, err := generateEphemeralSSHKey(dir)
	require.NoError(t, err)
	require.FileExists(t, privPath)
	require.True(t, strings.HasPrefix(pubKey, "ssh-ed25519 "))
}

func TestValidateGoldenPrereqs(t *testing.T) {
	emptyDir := t.TempDir()
	t.Setenv("PATH", emptyDir)

	err := validateGoldenPrereqs("u", config.ImageBuildConfig{Builder: "libvirt"}, "")
	require.ErrorContains(t, err, "requires 'source'")

	err = validateGoldenPrereqs("u", config.ImageBuildConfig{Builder: "libvirt"}, "/tmp/src.img")
	require.ErrorContains(t, err, "qemu-img not found")

	writeFakeExec(t, emptyDir, "qemu-img", "#!/bin/sh\nexit 0\n")

	err = validateGoldenPrereqs("u", config.ImageBuildConfig{Builder: "libvirt"}, "/tmp/src.img")
	require.ErrorContains(t, err, "qemu-system-x86_64 not found")

	writeFakeExec(t, emptyDir, "qemu-system-x86_64", "#!/bin/sh\nexit 0\n")

	err = validateGoldenPrereqs("u", config.ImageBuildConfig{Builder: "libvirt", Playbook: "site.yml"}, "/tmp/src.img")
	require.ErrorContains(t, err, "ansible-playbook not found")

	writeFakeExec(t, emptyDir, "ansible-playbook", "#!/bin/sh\nexit 0\n")
	require.NoError(t, validateGoldenPrereqs(
		"u",
		config.ImageBuildConfig{Builder: "libvirt", Playbook: "site.yml"},
		"/tmp/src.img",
	))
}

func TestBuildGoldenImageCacheHitAndFakeQEMU(t *testing.T) {
	cacheDir := t.TempDir()
	cfg := config.ImageBuildConfig{
		Builder: "libvirt",
		Source:  filepath.Join(t.TempDir(), "base.qcow2"),
	}
	require.NoError(t, os.WriteFile(cfg.Source, []byte("base"), 0o600))

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	writeFakeExec(t, binDir, "qemu-img", `#!/bin/sh
if [ "$1" = "create" ]; then
  echo ok > "$8"
  exit 0
fi
if [ "$1" = "convert" ]; then
  [ -f "$6" ] || exit 1
  echo ok > "$7"
  exit 0
fi
exit 1
`)
	writeFakeExec(t, binDir, "qemu-system-x86_64", "#!/bin/sh\necho "+goldenOKMarker+"\n")

	var out, errOut bytes.Buffer

	restore := SetOutput(&out, &errOut)
	defer restore()

	got, err := BuildGoldenImage(t.Context(), "ubuntu-golden", cfg, cfg.Source, cacheDir)
	require.NoError(t, err)
	require.FileExists(t, got)
	require.Contains(t, out.String(), "Built and cached golden base image")

	srcBytes, err := os.ReadFile(cfg.Source)
	require.NoError(t, err)
	require.Equal(t, []byte("base"), srcBytes)

	// Second call should hit cache without running qemu.
	out.Reset()

	got2, err := BuildGoldenImage(t.Context(), "ubuntu-golden", cfg, cfg.Source, cacheDir)
	require.NoError(t, err)
	require.Equal(t, got, got2)
	require.Empty(t, out.String())
}

func TestBuildGoldenImageMissingMarkerError(t *testing.T) {
	cacheDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "base.qcow2")
	require.NoError(t, os.WriteFile(src, []byte("base"), 0o600))

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	writeFakeExec(t, binDir, "qemu-img", "#!/bin/sh\n: > \"$7\"\n")
	writeFakeExec(t, binDir, "qemu-system-x86_64", "#!/bin/sh\necho booted\n")

	var out, errOut bytes.Buffer

	restore := SetOutput(&out, &errOut)
	defer restore()

	_, err := BuildGoldenImage(
		t.Context(), "u", config.ImageBuildConfig{Builder: "libvirt", Source: src}, src, cacheDir,
	)
	require.ErrorContains(t, err, goldenOKMarker)
}

func TestWaitForGoldenSSHAndAnsible(t *testing.T) {
	waitCh := make(chan error, 1)
	waitCh <- errors.New("exited")

	var buf syncBuffer

	err := waitForGoldenSSH(t.Context(), 2222, "/tmp/key", waitCh, &buf)
	require.ErrorContains(t, err, "exited before SSH became ready")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = waitForGoldenSSH(ctx, 2222, "/tmp/key", make(chan error), &buf)
	require.ErrorIs(t, err, context.Canceled)

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	writeFakeExec(t, binDir, "ssh", "#!/bin/sh\nexit 0\n")
	writeFakeExec(t, binDir, "ansible-playbook", "#!/bin/sh\nexit 0\n")

	var out, errOut bytes.Buffer

	restore := SetOutput(&out, &errOut)
	defer restore()

	require.NoError(t, runGoldenSSH(t.Context(), 2222, "/tmp/key", "true"))
	require.NoError(t, runGoldenAnsible(t.Context(), config.ImageBuildConfig{
		Playbook:  "site.yml",
		ExtraVars: map[string]string{"k8s_version": "1.37.0"},
	}, 2222, "/tmp/key"))
}

func TestBuildGoldenImageWithAnsibleFakeTools(t *testing.T) {
	cacheDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "base.qcow2")
	require.NoError(t, os.WriteFile(src, []byte("base"), 0o600))

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	writeFakeExec(t, binDir, "qemu-img", `#!/bin/sh
if [ "$1" = "create" ]; then
  echo ok > "$8"
  exit 0
fi
if [ "$1" = "convert" ]; then
  [ -f "$6" ] || exit 1
  echo ok > "$7"
  exit 0
fi
exit 1
`)
	doneFile := filepath.Join(t.TempDir(), "qemu-done")

	writeFakeExec(t, binDir, "qemu-system-x86_64",
		"#!/bin/sh\nwhile [ ! -f "+doneFile+" ]; do :; done\n",
	)
	writeFakeExec(t, binDir, "ssh",
		"#!/bin/sh\ncase \"$*\" in *poweroff*) : > "+doneFile+" ;; esac\nexit 0\n",
	)
	writeFakeExec(t, binDir, "ansible-playbook", "#!/bin/sh\nexit 0\n")

	var out, errOut bytes.Buffer

	restore := SetOutput(&out, &errOut)
	defer restore()

	cfg := config.ImageBuildConfig{
		Builder:  "libvirt",
		Source:   src,
		Playbook: "site.yml",
	}

	got, err := BuildGoldenImage(t.Context(), "ansible-golden", cfg, src, cacheDir)
	require.NoError(t, err)
	require.FileExists(t, got)
	require.Contains(t, out.String(), "Running Ansible playbook site.yml")
	require.Contains(t, out.String(), "Built and cached golden base image")
}

func TestCheckGoldenSSHAttemptAndErrors(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)

	var buf syncBuffer

	writeFakeExec(t, binDir, "ssh", "#!/bin/sh\nexit 255\n")

	err := checkGoldenSSHAttempt(t.Context(), t.Context(), 2222, "/tmp/key", &buf)
	require.ErrorIs(t, err, errGoldenSSHRetry)

	writeFakeExec(t, binDir, "ssh", "#!/bin/sh\nexit 2\n")

	err = checkGoldenSSHAttempt(t.Context(), t.Context(), 2222, "/tmp/key", &buf)
	require.ErrorContains(t, err, "cloud-init setup failed")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = checkGoldenSSHAttempt(t.Context(), ctx, 2222, "/tmp/key", &buf)
	require.ErrorContains(t, err, "timed out waiting for SSH")

	writeFakeExec(t, binDir, "ansible-playbook", "#!/bin/sh\nexit 1\n")

	err = runGoldenAnsible(t.Context(), config.ImageBuildConfig{Playbook: "site.yml"}, 2222, "/tmp/key")
	require.ErrorContains(t, err, "ansible-playbook site.yml failed")

	writeFakeExec(t, binDir, "qemu-img", "#!/bin/sh\nexit 1\n")
	require.ErrorContains(t, createGoldenOverlay(t.Context(), "/tmp/src", "/tmp/dst"), "creating golden overlay")
	outQCOW2 := filepath.Join(t.TempDir(), "out.qcow2")
	require.ErrorContains(t, convertGoldenImage(t.Context(), "u", "/tmp/ov", outQCOW2), "converting golden image")
}

func writeFakeExec(t *testing.T, dir, name, body string) {
	t.Helper()

	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte(body), 0o755))
}
