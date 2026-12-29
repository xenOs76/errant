package snapshot

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	virshURI               = "qemu:///system"
	defaultShutdownTimeout = 180 * time.Second
	guestAgentWaitTimeout  = 45 * time.Second
)

var execCommand = exec.CommandContext

// LibvirtManager manages VM snapshots via virsh without coupling to Pulumi.
type LibvirtManager struct {
	Stdout          io.Writer
	Stderr          io.Writer
	ShutdownTimeout time.Duration
}

// NewLibvirtManager creates a Libvirt snapshot manager writing command output to stdout/stderr.
func NewLibvirtManager() *LibvirtManager {
	return &LibvirtManager{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
}

// Create freezes the domain into a named snapshot.
// In "disk" mode, a running domain is gracefully shut down before snapshotting and restarted afterward.
// In "disk-live" mode, an online external disk-only snapshot is created with guest agent quiesce.
func (m *LibvirtManager) Create(
	ctx context.Context,
	domainName, snapName, description, mode string,
) error {
	if mode == "" {
		mode = "disk"
	}

	wasRunning, err := m.prepareDomainForSnapshot(ctx, domainName, snapName, mode)
	if err != nil {
		return err
	}

	args := m.buildCreateArgs(ctx, domainName, snapName, description, mode)

	cmd := execCommand(ctx, "virsh", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"creating snapshot %s on %s: %s: %w",
			snapName, domainName, strings.TrimSpace(string(out)), err,
		)
	}

	if wasRunning {
		if err := m.startDomain(ctx, domainName); err != nil {
			return fmt.Errorf("restarting %s after snapshot %s: %w", domainName, snapName, err)
		}
	}

	return nil
}

func (m *LibvirtManager) prepareDomainForSnapshot(
	ctx context.Context,
	domainName, snapName, mode string,
) (bool, error) {
	if mode != "disk" {
		return false, nil
	}

	state, err := m.domainState(ctx, domainName)
	if err != nil || state != "running" {
		return false, nil
	}

	if err := m.shutdownAndWait(ctx, domainName); err != nil {
		return false, fmt.Errorf("shutting down %s before snapshot %s: %w", domainName, snapName, err)
	}

	return true, nil
}

func (m *LibvirtManager) buildCreateArgs(
	ctx context.Context,
	domainName, snapName, description, mode string,
) []string {
	args := []string{
		"-c", virshURI,
		"snapshot-create-as", domainName, snapName,
		"--description", description,
		"--atomic",
	}

	if mode == "disk-live" {
		args = append(args, "--disk-only")

		if state, err := m.domainState(ctx, domainName); err == nil && state == "running" {
			if m.waitForGuestAgent(ctx, domainName) {
				args = append(args, "--quiesce")
			} else if m.Stderr != nil {
				_, _ = fmt.Fprintf(
					m.Stderr,
					"warning: qemu-guest-agent not responding on %s; taking unquiesced external snapshot\n",
					domainName,
				)
			}
		}

		for _, d := range m.externalDiskSpecs(ctx, domainName, snapName) {
			args = append(args, "--diskspec", d)
		}
	}

	excludedDisks, err := m.nonSnapshotDisks(ctx, domainName)
	if err == nil {
		for _, dev := range excludedDisks {
			args = append(args, "--diskspec", dev+",snapshot=no")
		}
	}

	return args
}

// Revert restores a domain to the specified snapshot and ensures it is running.
func (m *LibvirtManager) Revert(ctx context.Context, domainName, snapName string) error {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-revert", domainName, snapName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"reverting %s to snapshot %s: %s: %w",
			domainName, snapName, strings.TrimSpace(string(out)), err,
		)
	}

	state, err := m.domainState(ctx, domainName)
	if err == nil && state != "running" {
		if err := m.startDomain(ctx, domainName); err != nil {
			return fmt.Errorf("starting %s after revert to %s: %w", domainName, snapName, err)
		}
	}

	return nil
}

// Delete removes a named snapshot from a domain.
// External snapshots are committed online (when running) and removed via --metadata.
func (m *LibvirtManager) Delete(ctx context.Context, domainName, snapName string) error {
	if m.isExternalSnapshot(ctx, domainName, snapName) {
		return m.deleteExternalSnapshot(ctx, domainName, snapName)
	}

	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-delete", domainName, snapName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"deleting snapshot %s on %s: %s: %w",
			snapName, domainName, strings.TrimSpace(string(out)), err,
		)
	}

	return nil
}

func (m *LibvirtManager) deleteExternalSnapshot(ctx context.Context, domainName, snapName string) error {
	overlayFiles, err := m.externalSnapshotFiles(ctx, domainName, snapName)
	if err != nil {
		return err
	}

	pool := m.domainDiskPool(ctx, domainName)

	state, err := m.domainState(ctx, domainName)
	if err != nil {
		return fmt.Errorf(
			"checking domain state before deleting external snapshot %s on %s: %w",
			snapName, domainName, err,
		)
	}

	activeFiles, err := m.activeDiskFiles(ctx, domainName)
	if err != nil {
		return fmt.Errorf(
			"inspecting active disks before deleting external snapshot %s on %s: %w",
			snapName, domainName, err,
		)
	}

	err = m.consolidateExternalSnapshot(
		ctx, domainName, snapName, state, overlayFiles, activeFiles,
	)
	if err != nil {
		return err
	}

	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-delete", domainName, snapName, "--metadata")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"deleting external snapshot metadata %s on %s: %s: %w",
			snapName, domainName, strings.TrimSpace(string(out)), err,
		)
	}

	m.deleteOverlayVolumes(ctx, pool, overlayFiles)

	return nil
}

func (*LibvirtManager) consolidateExternalSnapshot(
	ctx context.Context,
	domainName, snapName, state string,
	overlayFiles []string,
	activeFiles []activeDiskFile,
) error {
	if state != "running" {
		for _, dev := range activeFiles {
			if containsBaseFile(overlayFiles, dev.file) {
				return fmt.Errorf(
					"cannot delete active external snapshot %s on %s while domain is %s "+
						"(start domain first to consolidate)",
					snapName, domainName, state,
				)
			}
		}

		return nil
	}

	for _, dev := range activeFiles {
		if !containsBaseFile(overlayFiles, dev.file) {
			continue
		}

		cmd := execCommand(
			ctx, "virsh", "-c", virshURI, "blockcommit", domainName, dev.target, "--shallow", "--active", "--pivot",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf(
				"committing external snapshot %s disk %s on %s: %s: %w",
				snapName, dev.target, domainName, strings.TrimSpace(string(out)), err,
			)
		}
	}

	return nil
}

type activeDiskFile struct {
	target string
	file   string
}

func (*LibvirtManager) activeDiskFiles(ctx context.Context, domainName string) ([]activeDiskFile, error) {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "dumpxml", domainName)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("virsh dumpxml %s: %w", domainName, err)
	}

	var doc domainDevicesXML
	if err := xml.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("parsing dumpxml for %s: %w", domainName, err)
	}

	var active []activeDiskFile

	for _, d := range doc.Disks {
		if d.Device == "disk" && d.Target.Dev != "" && d.Source.File != "" {
			active = append(active, activeDiskFile{
				target: d.Target.Dev,
				file:   filepath.Base(d.Source.File),
			})
		}
	}

	return active, nil
}

func containsBaseFile(files []string, base string) bool {
	for _, f := range files {
		if filepath.Base(f) == base {
			return true
		}
	}

	return false
}

func (*LibvirtManager) isExternalSnapshot(ctx context.Context, domainName, snapName string) bool {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-info", domainName, snapName)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.Contains(line, "Location:") && strings.Contains(line, "external") {
			return true
		}
	}

	return false
}

// List returns all snapshot names currently present on a domain.
func (*LibvirtManager) List(ctx context.Context, domainName string) ([]string, error) {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-list", domainName, "--name")

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("listing snapshots on %s: %s: %w", domainName, strings.TrimSpace(string(out)), err)
	}

	var snaps []string

	for line := range strings.SplitSeq(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			snaps = append(snaps, trimmed)
		}
	}

	return snaps, nil
}

// CleanupAll deletes all snapshots on domainName whose names start with prefix.
// If the domain does not exist or has no snapshots, it returns nil.
func (m *LibvirtManager) CleanupAll(ctx context.Context, domainName, prefix string) error {
	snaps, err := m.List(ctx, domainName)
	if err != nil {
		return nil
	}

	return m.CleanupAllSnapshots(ctx, domainName, prefix, snaps)
}

// CleanupAllSnapshots deletes snapshots in reverse order (newest first) without blockcommitting,
// since the domain itself is being destroyed.
func (m *LibvirtManager) CleanupAllSnapshots(
	ctx context.Context,
	domainName, prefix string,
	snaps []string,
) error {
	for _, snap := range slices.Backward(snaps) {
		if prefix != "" && !strings.HasPrefix(snap, prefix) {
			continue
		}

		if m.isExternalSnapshot(ctx, domainName, snap) {
			if err := m.cleanupExternalSnapshotMetadata(ctx, domainName, snap); err != nil {
				return err
			}

			continue
		}

		if err := m.Delete(ctx, domainName, snap); err != nil {
			return err
		}
	}

	return nil
}

func (m *LibvirtManager) cleanupExternalSnapshotMetadata(
	ctx context.Context,
	domainName, snap string,
) error {
	overlayFiles, err := m.externalSnapshotFiles(ctx, domainName, snap)
	if err != nil {
		return err
	}

	activeFiles, _ := m.activeDiskFiles(ctx, domainName)
	pool := m.domainDiskPool(ctx, domainName)

	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-delete", domainName, snap, "--metadata")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf(
			"deleting external snapshot metadata %s on %s: %s: %w",
			snap, domainName, strings.TrimSpace(string(out)), err,
		)
	}

	m.deleteOverlayVolumes(ctx, pool, filterInactiveOverlays(overlayFiles, activeFiles))

	return nil
}

func filterInactiveOverlays(overlayFiles []string, activeFiles []activeDiskFile) []string {
	var safe []string

	for _, f := range overlayFiles {
		inUse := false

		for _, dev := range activeFiles {
			if filepath.Base(f) == dev.file {
				inUse = true

				break
			}
		}

		if !inUse {
			safe = append(safe, f)
		}
	}

	return safe
}

func (*LibvirtManager) waitForGuestAgent(ctx context.Context, domainName string) bool {
	waitCtx, cancel := context.WithTimeout(ctx, guestAgentWaitTimeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		cmd := execCommand(
			waitCtx, "virsh", "-c", virshURI, "qemu-agent-command", domainName, `{"execute":"guest-ping"}`,
		)
		if cmd.Run() == nil {
			return true
		}

		select {
		case <-waitCtx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func (*LibvirtManager) domainState(ctx context.Context, domainName string) (string, error) {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "domstate", domainName)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(out)), nil
}

func (*LibvirtManager) startDomain(ctx context.Context, domainName string) error {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "start", domainName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("virsh start %s: %s: %w", domainName, strings.TrimSpace(string(out)), err)
	}

	return nil
}

func (m *LibvirtManager) shutdownAndWait(ctx context.Context, domainName string) error {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "shutdown", domainName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("virsh shutdown %s: %s: %w", domainName, strings.TrimSpace(string(out)), err)
	}

	timeout := m.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		state, err := m.domainState(waitCtx, domainName)
		if err == nil && state == "shut off" {
			return nil
		}

		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timeout waiting for %s to shut off: %w", domainName, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func (m *LibvirtManager) nonSnapshotDisks(ctx context.Context, domainName string) ([]string, error) {
	return m.listBlockTargets(ctx, domainName, func(device string) bool {
		return device == "cdrom" || device == "floppy"
	})
}

func (m *LibvirtManager) snapshotDiskTargets(ctx context.Context, domainName string) ([]string, error) {
	return m.listBlockTargets(ctx, domainName, func(device string) bool {
		return device == "disk"
	})
}

func (*LibvirtManager) listBlockTargets(
	ctx context.Context,
	domainName string,
	match func(device string) bool,
) ([]string, error) {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "domblklist", domainName, "--details")

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, err
	}

	var targets []string

	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}

		// Columns: Type | Device | Target | Source
		if fields[0] == "Type" || strings.HasPrefix(fields[0], "-") {
			continue
		}

		if match(fields[1]) {
			targets = append(targets, fields[2])
		}
	}

	return targets, nil
}

type domainDiskTargetXML struct {
	Dev string `xml:"dev,attr"`
}

type domainDiskSourceXML struct {
	File   string `xml:"file,attr"`
	Pool   string `xml:"pool,attr"`
	Volume string `xml:"volume,attr"`
}

type domainDiskXML struct {
	Device string              `xml:"device,attr"`
	Target domainDiskTargetXML `xml:"target"`
	Source domainDiskSourceXML `xml:"source"`
}

type domainDevicesXML struct {
	Disks []domainDiskXML `xml:"devices>disk"`
}

func (m *LibvirtManager) externalDiskSpecs(ctx context.Context, domainName, snapName string) []string {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "dumpxml", domainName)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil
	}

	var doc domainDevicesXML

	if err := xml.Unmarshal(out, &doc); err != nil {
		return nil
	}

	var specs []string

	for _, d := range doc.Disks {
		if d.Device != "disk" || d.Target.Dev == "" {
			continue
		}

		srcPath := m.resolveDiskSourcePath(ctx, d)
		if srcPath == "" {
			continue
		}

		overlayName := fmt.Sprintf("%s-%s-%s.qcow2", domainName, d.Target.Dev, snapName)
		overlayPath := filepath.Join(filepath.Dir(srcPath), overlayName)

		specs = append(specs, fmt.Sprintf("%s,snapshot=external,file=%s", d.Target.Dev, overlayPath))
	}

	return specs
}

func (*LibvirtManager) domainDiskPool(ctx context.Context, domainName string) string {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "dumpxml", domainName)

	out, err := cmd.CombinedOutput()
	if err == nil {
		var doc domainDevicesXML
		if xml.Unmarshal(out, &doc) == nil {
			for _, d := range doc.Disks {
				if d.Device == "disk" && d.Source.Pool != "" {
					return d.Source.Pool
				}
			}
		}
	}

	return ""
}

type snapshotDiskXML struct {
	Snapshot string              `xml:"snapshot,attr"`
	Source   domainDiskSourceXML `xml:"source"`
}

type domainSnapshotXML struct {
	Disks []snapshotDiskXML `xml:"disks>disk"`
}

func (*LibvirtManager) externalSnapshotFiles(ctx context.Context, domainName, snapName string) ([]string, error) {
	cmd := execCommand(ctx, "virsh", "-c", virshURI, "snapshot-dumpxml", domainName, snapName)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("inspecting external snapshot %s on %s: %s: %w",
			snapName, domainName, strings.TrimSpace(string(out)), err)
	}

	var doc domainSnapshotXML
	if err := xml.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("parsing external snapshot XML for %s on %s: %w", snapName, domainName, err)
	}

	var files []string

	for _, d := range doc.Disks {
		if d.Snapshot == "external" && d.Source.File != "" {
			files = append(files, d.Source.File)
		}
	}

	return files, nil
}

func (m *LibvirtManager) deleteOverlayVolumes(ctx context.Context, pool string, overlayPaths []string) {
	if len(overlayPaths) == 0 {
		return
	}

	m.refreshStoragePools(ctx, pool)

	for _, overlayPath := range overlayPaths {
		var delCmd *exec.Cmd
		if filepath.IsAbs(overlayPath) || pool == "" {
			delCmd = execCommand(ctx, "virsh", "-c", virshURI, "vol-delete", overlayPath)
		} else {
			delCmd = execCommand(ctx, "virsh", "-c", virshURI, "vol-delete", "--pool", pool, overlayPath)
		}

		if _, err := delCmd.CombinedOutput(); err != nil && filepath.IsAbs(overlayPath) {
			_ = os.Remove(overlayPath)
		}
	}
}

func (*LibvirtManager) refreshStoragePools(ctx context.Context, pool string) {
	if pool != "" {
		refreshCmd := execCommand(ctx, "virsh", "-c", virshURI, "pool-refresh", pool)
		_, _ = refreshCmd.CombinedOutput()

		return
	}

	listCmd := execCommand(ctx, "virsh", "-c", virshURI, "pool-list", "--name")

	out, err := listCmd.CombinedOutput()
	if err != nil {
		return
	}

	for line := range strings.SplitSeq(string(out), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}

		refreshCmd := execCommand(ctx, "virsh", "-c", virshURI, "pool-refresh", name)
		_, _ = refreshCmd.CombinedOutput()
	}
}

func (*LibvirtManager) resolveDiskSourcePath(ctx context.Context, d domainDiskXML) string {
	if d.Source.File != "" {
		return d.Source.File
	}

	if d.Source.Pool != "" && d.Source.Volume != "" {
		cmd := execCommand(ctx, "virsh", "-c", virshURI, "vol-path", "--pool", d.Source.Pool, d.Source.Volume)

		out, err := cmd.CombinedOutput()
		if err == nil {
			return strings.TrimSpace(string(out))
		}
	}

	return ""
}
