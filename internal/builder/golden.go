package builder

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xenos76/errant/internal/config"
	"golang.org/x/crypto/ssh"
)

const (
	goldenOKMarker = "ERRANT_GOLDEN_OK"
	isoSectorSize  = 2048
)

var (
	goldenStdout io.Writer = os.Stdout
	goldenStderr io.Writer = os.Stderr
)

// SetOutput redirects golden image builder output and returns a restore function.
func SetOutput(out, errOut io.Writer) func() {
	origOut, origErr := goldenStdout, goldenStderr
	if out != nil {
		goldenStdout = out
	}

	if errOut != nil {
		goldenStderr = errOut
	}

	return func() {
		goldenStdout = origOut
		goldenStderr = origErr
	}
}

// IsGoldenBuilder reports whether cfg uses a QEMU/libvirt golden-VM image builder.
func IsGoldenBuilder(cfg config.ImageBuildConfig) bool {
	return cfg.Builder == "libvirt" || cfg.Builder == "qemu"
}

// BuildGoldenImage boots a temporary QEMU/KVM VM from sourcePath, runs packages/inline
// or Ansible playbook provisioning, syspreps the guest, and caches a compressed QCOW2 in cacheDir.
func BuildGoldenImage(
	ctx context.Context,
	name string,
	cfg config.ImageBuildConfig,
	sourcePath string,
	cacheDir string,
) (string, error) {
	if err := validateGoldenPrereqs(name, cfg, sourcePath); err != nil {
		return "", err
	}

	targetPath := filepath.Join(cacheDir, CacheKey(name, cfg))
	if fi, err := os.Stat(targetPath); err == nil && fi.Size() > 0 {
		return targetPath, nil
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("creating image cache directory %s: %w", cacheDir, err)
	}

	tmpDir, err := os.MkdirTemp("", "errant-golden-*")
	if err != nil {
		return "", fmt.Errorf("creating golden build temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	overlayPath := filepath.Join(tmpDir, "golden-overlay.qcow2")
	if err := createGoldenOverlay(ctx, sourcePath, overlayPath); err != nil {
		return "", err
	}

	_, _ = fmt.Fprintf(
		goldenStdout, "==> [Errant] Building golden base image: %s (from %s)\n", name, filepath.Base(sourcePath),
	)
	_, _ = fmt.Fprintf(goldenStdout, "    Destination: %s\n", targetPath)

	if err := provisionGoldenOverlay(ctx, name, cfg, overlayPath, tmpDir); err != nil {
		return "", err
	}

	if err := convertGoldenImage(ctx, name, overlayPath, targetPath); err != nil {
		return "", err
	}

	_, _ = fmt.Fprintf(goldenStdout, "✔ Built and cached golden base image: %s\n", targetPath)

	return targetPath, nil
}

func validateGoldenPrereqs(name string, cfg config.ImageBuildConfig, sourcePath string) error {
	if sourcePath == "" {
		return fmt.Errorf("image %q with builder %q requires 'source' to be set", name, cfg.Builder)
	}

	if _, err := exec.LookPath("qemu-img"); err != nil {
		return fmt.Errorf("qemu-img not found in PATH (required for golden image %q): %w", name, err)
	}

	if _, err := exec.LookPath("qemu-system-x86_64"); err != nil {
		return fmt.Errorf("qemu-system-x86_64 not found in PATH (required for golden image %q): %w", name, err)
	}

	if cfg.Playbook != "" {
		if _, err := exec.LookPath("ansible-playbook"); err != nil {
			return fmt.Errorf("ansible-playbook not found in PATH (required for golden image %q): %w", name, err)
		}
	}

	return nil
}

func provisionGoldenOverlay(
	ctx context.Context,
	name string,
	cfg config.ImageBuildConfig,
	overlayPath, tmpDir string,
) error {
	isoPath := filepath.Join(tmpDir, "cidata.iso")
	metaData := "instance-id: errant-golden\nlocal-hostname: errant-golden\n"

	if cfg.Playbook != "" {
		if err := buildGoldenWithAnsible(ctx, cfg, overlayPath, isoPath, metaData, tmpDir); err != nil {
			return fmt.Errorf("golden image build failed for %q: %w", name, err)
		}

		return nil
	}

	userData := renderGoldenUserData(cfg, "")
	if err := writeCloudInitISO(isoPath, userData, metaData); err != nil {
		return fmt.Errorf("generating cloud-init ISO for golden image %q: %w", name, err)
	}

	if err := runGoldenQEMU(ctx, overlayPath, isoPath); err != nil {
		return fmt.Errorf("golden image build failed for %q: %w", name, err)
	}

	return nil
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func convertGoldenImage(ctx context.Context, name, overlayPath, targetPath string) error {
	_, _ = fmt.Fprintf(goldenStdout, "==> [Errant] Compressing and caching golden image %s...\n", name)

	tmpFile, err := os.CreateTemp(filepath.Dir(targetPath), filepath.Base(targetPath)+".*.part")
	if err != nil {
		return fmt.Errorf("creating temp file for golden image %q: %w", name, err)
	}

	tmpTarget := tmpFile.Name()
	_ = tmpFile.Close()

	convertCmd := exec.CommandContext(ctx, "qemu-img", "convert", "-p", "-O", "qcow2", "-c", overlayPath, tmpTarget)
	convertCmd.Stdout = goldenStdout
	convertCmd.Stderr = goldenStderr

	if err := convertCmd.Run(); err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("converting golden image %q: %w", name, err)
	}

	if err := os.Rename(tmpTarget, targetPath); err != nil {
		_ = os.Remove(tmpTarget)
		return fmt.Errorf("saving golden image %q: %w", name, err)
	}

	return nil
}

func createGoldenOverlay(ctx context.Context, sourcePath, overlayPath string) error {
	absSource, err := filepath.Abs(sourcePath)
	if err != nil {
		absSource = sourcePath
	}

	sizeArg := goldenOverlaySize(ctx, absSource)

	cmd := exec.CommandContext(
		ctx,
		"qemu-img", "create",
		"-f", "qcow2",
		"-F", "qcow2",
		"-b", absSource,
		overlayPath,
		sizeArg,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("creating golden overlay from %s: %w\n%s", absSource, err, string(out))
	}

	return nil
}

func goldenOverlaySize(ctx context.Context, absSource string) string {
	const minBytes int64 = 25 * 1024 * 1024 * 1024

	out, err := exec.CommandContext(ctx, "qemu-img", "info", "--output=json", absSource).Output()
	if err != nil {
		return "25G"
	}

	var info struct {
		VirtualSize int64 `json:"virtual-size"`
	}

	if json.Unmarshal(out, &info) == nil && info.VirtualSize > minBytes {
		return strconv.FormatInt(info.VirtualSize, 10)
	}

	return "25G"
}

func runGoldenQEMU(ctx context.Context, overlayPath, isoPath string) error {
	args := []string{
		"-m", "2048",
		"-smp", "2",
		"-nographic",
		"-no-reboot",
		"-drive", fmt.Sprintf("file=%s,if=virtio,format=qcow2", overlayPath),
		"-drive", fmt.Sprintf("file=%s,if=virtio,media=cdrom,readonly=on", isoPath),
		"-netdev", "user,id=n0",
		"-device", "virtio-net-pci,netdev=n0",
	}

	if _, err := os.Stat("/dev/kvm"); err == nil {
		args = append([]string{"-enable-kvm", "-cpu", "host"}, args...)
	}

	cmd := exec.CommandContext(ctx, "qemu-system-x86_64", args...)

	var buf syncBuffer

	cmd.Stdout = io.MultiWriter(goldenStdout, &buf)
	cmd.Stderr = io.MultiWriter(goldenStderr, &buf)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("qemu execution failed: %w\n%s", err, tailLines(buf.String(), 40))
	}

	if !strings.Contains(buf.String(), goldenOKMarker) {
		return fmt.Errorf("golden provisioning did not complete (%s not observed)\n%s",
			goldenOKMarker, tailLines(buf.String(), 40))
	}

	return nil
}

func tailLines(s string, maxLines int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) <= maxLines {
		return s
	}

	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

func renderGoldenUserData(cfg config.ImageBuildConfig, sshPubKey string) string {
	var sb strings.Builder

	sb.WriteString("#cloud-config\n")
	sb.WriteString("package_update: true\n")
	sb.WriteString("packages:\n")
	sb.WriteString("  - qemu-guest-agent\n")

	for _, pkg := range cfg.Packages {
		fmt.Fprintf(&sb, "  - %s\n", pkg)
	}

	if sshPubKey != "" {
		sb.WriteString("\nusers:\n")
		sb.WriteString("  - name: errant\n")
		sb.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
		sb.WriteString("    shell: /bin/bash\n")
		sb.WriteString("    ssh_authorized_keys:\n")
		fmt.Fprintf(&sb, "      - %s\n", strings.TrimSpace(sshPubKey))
	}

	if cfg.Inline != "" {
		var scriptBuf strings.Builder
		scriptBuf.WriteString("#!/usr/bin/env bash\n")
		scriptBuf.WriteString("set -euo pipefail\n")

		if len(cfg.Env) > 0 {
			keys := make([]string, 0, len(cfg.Env))
			for k := range cfg.Env {
				keys = append(keys, k)
			}

			slices.Sort(keys)

			for _, k := range keys {
				fmt.Fprintf(&scriptBuf, "export %s=%s\n", k, shellQuote(cfg.Env[k]))
			}
		}

		scriptBuf.WriteString(cfg.Inline)

		sb.WriteString("\nwrite_files:\n")
		sb.WriteString("  - path: /tmp/errant-golden-build.sh\n")
		sb.WriteString("    permissions: '0755'\n")
		sb.WriteString("    content: |\n")

		for line := range strings.SplitSeq(strings.TrimSuffix(scriptBuf.String(), "\n"), "\n") {
			fmt.Fprintf(&sb, "      %s\n", line)
		}
	}

	writeGoldenRuncmd(&sb, cfg, sshPubKey)

	return sb.String()
}

func writeGoldenRuncmd(sb *strings.Builder, cfg config.ImageBuildConfig, sshPubKey string) {
	sb.WriteString("\nruncmd:\n")

	if sshPubKey != "" {
		if cfg.Inline != "" {
			sb.WriteString("  - /tmp/errant-golden-build.sh && rm -f /tmp/errant-golden-build.sh\n")
		}

		sb.WriteString("  - systemctl enable qemu-guest-agent || true\n")

		return
	}

	var cmds []string
	if cfg.Inline != "" {
		cmds = append(cmds, "/tmp/errant-golden-build.sh", "rm -f /tmp/errant-golden-build.sh")
	}

	cmds = append(cmds,
		"(systemctl enable qemu-guest-agent || true)",
		"cloud-init clean --logs",
		"rm -f /etc/ssh/ssh_host_*",
		"truncate -s 0 /etc/machine-id",
		"sync",
		fmt.Sprintf("(echo %s > /dev/ttyS0 || echo %s)", goldenOKMarker, goldenOKMarker),
	)
	fmt.Fprintf(sb, "  - %s\n", strings.Join(cmds, " && "))
	sb.WriteString("  - systemctl poweroff || poweroff -f\n")
}

func buildGoldenWithAnsible(
	ctx context.Context,
	cfg config.ImageBuildConfig,
	overlayPath, isoPath, metaData, tmpDir string,
) error {
	privPath, pubKey, err := generateEphemeralSSHKey(tmpDir)
	if err != nil {
		return err
	}

	port, err := freeLocalPort()
	if err != nil {
		return err
	}

	userData := renderGoldenUserData(cfg, pubKey)
	if err := writeCloudInitISO(isoPath, userData, metaData); err != nil {
		return fmt.Errorf("generating cloud-init ISO: %w", err)
	}

	qemuArgs := []string{
		"-m", "2048",
		"-smp", "2",
		"-nographic",
		"-no-reboot",
		"-drive", fmt.Sprintf("file=%s,if=virtio,format=qcow2", overlayPath),
		"-drive", fmt.Sprintf("file=%s,if=virtio,media=cdrom,readonly=on", isoPath),
		"-netdev", fmt.Sprintf("user,id=n0,hostfwd=tcp:127.0.0.1:%d-:22", port),
		"-device", "virtio-net-pci,netdev=n0",
	}
	if _, err := os.Stat("/dev/kvm"); err == nil {
		qemuArgs = append([]string{"-enable-kvm", "-cpu", "host"}, qemuArgs...)
	}

	qemuCmd := exec.CommandContext(ctx, "qemu-system-x86_64", qemuArgs...)

	var serialBuf syncBuffer

	qemuCmd.Stdout = &serialBuf
	qemuCmd.Stderr = &serialBuf

	if err := qemuCmd.Start(); err != nil {
		return fmt.Errorf("starting qemu: %w", err)
	}

	waitCh := make(chan error, 1)
	go func() { waitCh <- qemuCmd.Wait() }()

	if err := waitForGoldenSSH(ctx, port, privPath, waitCh, &serialBuf); err != nil {
		_ = qemuCmd.Process.Kill()
		return err
	}

	if err := runGoldenAnsible(ctx, cfg, port, privPath); err != nil {
		_ = qemuCmd.Process.Kill()
		return err
	}

	sysprepCmd := "sudo bash -c 'systemctl enable qemu-guest-agent || true; " +
		"cloud-init clean --logs; rm -f /etc/ssh/ssh_host_*; truncate -s 0 /etc/machine-id; " +
		"sync; nohup sh -c \"sleep 1 && poweroff -f\" >/dev/null 2>&1 &'"
	if err := runGoldenSSH(ctx, port, privPath, sysprepCmd); err != nil {
		_ = qemuCmd.Process.Kill()
		return fmt.Errorf("running golden sysprep: %w", err)
	}

	select {
	case err := <-waitCh:
		if err != nil {
			return fmt.Errorf("qemu exited with error after poweroff: %w\n%s", err, tailLines(serialBuf.String(), 30))
		}
	case <-time.After(60 * time.Second):
		_ = qemuCmd.Process.Kill()
		return errors.New("timed out waiting for golden VM poweroff")
	}

	return nil
}

func generateEphemeralSSHKey(dir string) (privPath, pubKey string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generating ephemeral ssh key: %w", err)
	}

	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return "", "", fmt.Errorf("marshaling ephemeral private key: %w", err)
	}

	privPath = filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(privPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		return "", "", fmt.Errorf("writing ephemeral private key: %w", err)
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", fmt.Errorf("encoding ephemeral public key: %w", err)
	}

	return privPath, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), nil
}

func freeLocalPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("allocating ephemeral port: %w", err)
	}
	defer l.Close()

	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address type %T", l.Addr())
	}

	return addr.Port, nil
}

func waitForGoldenSSH(
	ctx context.Context,
	port int,
	privPath string,
	waitCh <-chan error,
	serialBuf *syncBuffer,
) error {
	deadline := time.Now().Add(5 * time.Minute)

	deadlineCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	for time.Now().Before(deadline) {
		select {
		case err := <-waitCh:
			return fmt.Errorf(
				"golden VM exited before SSH became ready (%w):\n%s",
				err, tailLines(serialBuf.String(), 30),
			)
		case <-deadlineCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf(
				"timed out waiting for SSH on golden VM (port %d):\n%s",
				port, tailLines(serialBuf.String(), 30),
			)
		default:
		}

		err := checkGoldenSSHAttempt(ctx, deadlineCtx, port, privPath, serialBuf)
		if err == nil {
			return nil
		}

		if !errors.Is(err, errGoldenSSHRetry) {
			return err
		}

		time.Sleep(3 * time.Second)
	}

	return fmt.Errorf("timed out waiting for SSH on golden VM (port %d):\n%s", port, tailLines(serialBuf.String(), 30))
}

var errGoldenSSHRetry = errors.New("ssh not ready yet")

func checkGoldenSSHAttempt(
	ctx, deadlineCtx context.Context,
	port int,
	privPath string,
	serialBuf *syncBuffer,
) error {
	err := runGoldenSSH(deadlineCtx, port, privPath, "cloud-init status --wait >/dev/null 2>&1")
	if err == nil {
		return nil
	}

	if deadlineCtx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf(
			"timed out waiting for SSH on golden VM (port %d):\n%s",
			port, tailLines(serialBuf.String(), 30),
		)
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() != 255 {
		return fmt.Errorf("cloud-init setup failed in golden VM (exit %d):\n%s",
			exitErr.ExitCode(), tailLines(serialBuf.String(), 30))
	}

	return errGoldenSSHRetry
}

func runGoldenSSH(ctx context.Context, port int, privPath, remoteCmd string) error {
	cmd := exec.CommandContext(
		ctx,
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "ConnectTimeout=5",
		"-i", privPath,
		"-p", strconv.Itoa(port),
		"errant@127.0.0.1",
		remoteCmd,
	)

	return cmd.Run()
}

func runGoldenAnsible(ctx context.Context, cfg config.ImageBuildConfig, port int, privPath string) error {
	args := []string{
		"-i", "127.0.0.1,",
		"-e", fmt.Sprintf("ansible_port=%d", port),
		"-e", "ansible_user=errant",
		"-e", "ansible_ssh_private_key_file=" + privPath,
		"-e", `{"ansible_ssh_common_args": "-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null"}`,
	}

	if len(cfg.ExtraVars) > 0 {
		extraVarsJSON, err := json.Marshal(cfg.ExtraVars)
		if err != nil {
			return fmt.Errorf("encoding extra_vars for playbook %s: %w", cfg.Playbook, err)
		}

		args = append(args, "-e", string(extraVarsJSON))
	}

	args = append(args, cfg.Playbook)

	_, _ = fmt.Fprintf(goldenStdout, "==> [Errant] Running Ansible playbook %s on golden VM...\n", cfg.Playbook)

	cmd := exec.CommandContext(ctx, "ansible-playbook", args...)
	cmd.Stdout = goldenStdout
	cmd.Stderr = goldenStderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ansible-playbook %s failed: %w", cfg.Playbook, err)
	}

	return nil
}

// writeCloudInitISO writes a minimal ISO9660 Level 2 image labeled "cidata"
// containing USER-DATA;1 and META-DATA;1 (read by Linux isofs as user-data and meta-data).
func writeCloudInitISO(path, userData, metaData string) error {
	userBytes := []byte(userData)
	metaBytes := []byte(metaData)

	userSectors := max(1, (len(userBytes)+isoSectorSize-1)/isoSectorSize)
	metaSectors := max(1, (len(metaBytes)+isoSectorSize-1)/isoSectorSize)

	const (
		pvdSector  = 16
		termSector = 17
		rootSector = 18
		userSector = 19
	)

	metaSector := userSector + userSectors
	totalSectors := metaSector + metaSectors

	img := make([]byte, totalSectors*isoSectorSize)

	// Primary Volume Descriptor (sector 16)
	pvd := img[pvdSector*isoSectorSize : (pvdSector+1)*isoSectorSize]
	pvd[0] = 0x01
	copy(pvd[1:6], "CD001")
	pvd[6] = 0x01
	copySpacePadded(pvd[8:40], "LINUX")
	copySpacePadded(pvd[40:72], "cidata")
	putBoth32(pvd[80:88], uint32(totalSectors))
	putBoth16(pvd[120:124], 1)
	putBoth16(pvd[124:128], 1)
	putBoth16(pvd[128:132], isoSectorSize)

	// Root directory record inside PVD (offset 156, length 34)
	writeDirRecord(pvd[156:190], rootSector, isoSectorSize, 0x02, "\x00")
	pvd[881] = 0x01

	// Volume Descriptor Set Terminator (sector 17)
	term := img[termSector*isoSectorSize : (termSector+1)*isoSectorSize]
	term[0] = 0xff
	copy(term[1:6], "CD001")
	term[6] = 0x01

	// Root Directory (sector 18)
	root := img[rootSector*isoSectorSize : (rootSector+1)*isoSectorSize]
	off := 0
	off += writeDirRecord(root[off:], rootSector, isoSectorSize, 0x02, "\x00")
	off += writeDirRecord(root[off:], rootSector, isoSectorSize, 0x02, "\x01")
	off += writeDirRecord(root[off:], userSector, uint32(len(userBytes)), 0x00, "USER-DATA;1")
	writeDirRecord(root[off:], uint32(metaSector), uint32(len(metaBytes)), 0x00, "META-DATA;1")

	// File contents
	copy(img[userSector*isoSectorSize:], userBytes)
	copy(img[metaSector*isoSectorSize:], metaBytes)

	return os.WriteFile(path, img, 0o644)
}

func copySpacePadded(dst []byte, s string) {
	for i := range dst {
		dst[i] = ' '
	}

	copy(dst, s)
}

func putBoth16(dst []byte, v uint16) {
	binary.LittleEndian.PutUint16(dst[0:2], v)
	binary.BigEndian.PutUint16(dst[2:4], v)
}

func putBoth32(dst []byte, v uint32) {
	binary.LittleEndian.PutUint32(dst[0:4], v)
	binary.BigEndian.PutUint32(dst[4:8], v)
}

func writeDirRecord(dst []byte, lba, dataLen uint32, flags byte, id string) int {
	recLen := 33 + len(id)
	if recLen%2 != 0 {
		recLen++
	}

	dst[0] = byte(recLen)
	putBoth32(dst[2:10], lba)
	putBoth32(dst[10:18], dataLen)
	dst[25] = flags
	putBoth16(dst[28:32], 1)
	dst[32] = byte(len(id))
	copy(dst[33:], id)

	return recLen
}
