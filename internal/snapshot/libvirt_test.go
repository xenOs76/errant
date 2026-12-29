package snapshot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xenos76/errant/internal/config"
)

func TestStatePersistence(t *testing.T) {
	dir := t.TempDir()

	if StateExists(dir) {
		t.Fatal("expected StateExists to be false initially")
	}

	st, err := LoadState(dir)
	if err != nil {
		t.Fatalf("LoadState on missing file failed: %v", err)
	}

	if len(st.Steps) != 0 {
		t.Fatalf("expected empty steps map, got %d", len(st.Steps))
	}

	st.Topology = "dev"
	st.CurrentKind = StepKindDeclarative
	st.CurrentStep = 1
	st.CurrentStepName = "webserver"
	st.Steps[1] = StepRecord{
		Index:    1,
		Name:     "webserver",
		Snapshot: StepSnapshotName(1),
		Hash:     StepHash(config.ResolvedStep{Name: "webserver"}),
		Nodes:    []string{"debian-vm"},
	}
	st.CustomSteps["exp-1"] = CustomStepRecord{
		Name:        "exp-1",
		Description: "manual experiment",
		Snapshot:    UserSnapshotName("exp-1"),
		ParentStep:  1,
		ParentName:  "webserver",
		Nodes:       []string{"debian-vm"},
	}

	if err := SaveState(dir, st); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}

	if !StateExists(dir) {
		t.Fatal("expected StateExists to be true after SaveState")
	}

	loaded, err := LoadState(dir)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}

	if loaded.CurrentStep != 1 || loaded.CurrentStepName != "webserver" {
		t.Errorf("unexpected loaded state: %+v", loaded)
	}

	if rec, ok := loaded.CustomSteps["exp-1"]; !ok || rec.Snapshot != "errant-user-exp-1" {
		t.Errorf("unexpected custom steps loaded: %+v", loaded.CustomSteps)
	}

	if err := RemoveState(dir); err != nil {
		t.Fatalf("RemoveState failed: %v", err)
	}

	if StateExists(dir) {
		t.Fatal("expected StateExists to be false after RemoveState")
	}
}

func withMockedVirsh(t *testing.T, recorded *[][]string) func() {
	t.Helper()

	origExec := execCommand

	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		*recorded = append(*recorded, append([]string{name}, args...))
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "domstate"):
			return exec.CommandContext(ctx, "printf", "shut off\n")
		case strings.Contains(joined, "domblklist"):
			out := "Type Device Target Source\n----\nfile disk vda /tmp/root.qcow2\nfile cdrom hda /tmp/ci.iso\n"

			return exec.CommandContext(ctx, "printf", "%s", out)
		case strings.Contains(joined, "snapshot-list"):
			return exec.CommandContext(ctx, "printf", "errant-step-0\nerrant-step-1\nmanual-snap\n")
		default:
			return exec.CommandContext(ctx, "true")
		}
	}

	return func() { execCommand = origExec }
}

func TestLibvirtManagerCreateAndRevert(t *testing.T) {
	var recorded [][]string

	cleanup := withMockedVirsh(t, &recorded)
	defer cleanup()

	mgr := NewLibvirtManager()
	ctx := t.Context()

	if err := mgr.Create(ctx, "proj-vm", "errant-step-0", "base", "disk"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if !hasCommandArg(recorded, "snapshot-create-as", "--diskspec hda,snapshot=no") {
		t.Errorf("expected --diskspec hda,snapshot=no for cdrom in snapshot-create-as, got: %v", recorded)
	}

	if err := mgr.Revert(ctx, "proj-vm", "errant-step-0"); err != nil {
		t.Fatalf("Revert failed: %v", err)
	}
}

func TestLibvirtManagerListAndCleanup(t *testing.T) {
	var recorded [][]string

	cleanup := withMockedVirsh(t, &recorded)
	defer cleanup()

	mgr := NewLibvirtManager()
	ctx := t.Context()

	snaps, err := mgr.List(ctx, "proj-vm")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}

	if len(snaps) != 3 {
		t.Fatalf("expected 3 snapshots, got %v", snaps)
	}

	recorded = nil

	if err := mgr.CleanupAll(ctx, "proj-vm", SnapshotPrefix); err != nil {
		t.Fatalf("CleanupAll failed: %v", err)
	}

	if got := countCommands(recorded, "snapshot-delete"); got != 2 {
		t.Errorf("expected 2 prefixed snapshots deleted, got %d", got)
	}
}

func TestLibvirtManagerLiveModeAndDelete(t *testing.T) {
	var recorded [][]string

	cleanup := withMockedVirsh(t, &recorded)
	defer cleanup()

	mgr := NewLibvirtManager()
	ctx := t.Context()

	// Live-mode on a running domain must not shut down the VM.
	origLiveExec := execCommand
	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		if strings.Contains(strings.Join(args, " "), "domstate") {
			recorded = append(recorded, append([]string{name}, args...))

			return exec.CommandContext(ctx, "printf", "running\n")
		}

		return origLiveExec(ctx, name, args...)
	}

	if err := mgr.Create(ctx, "proj-vm", "errant-user-live", "live snap", "live"); err != nil {
		t.Fatalf("Create live failed: %v", err)
	}

	if countCommands(recorded, "shutdown") != 0 {
		t.Errorf("expected no shutdown in live mode, got: %v", recorded)
	}

	execCommand = origLiveExec

	if err := mgr.Delete(ctx, "proj-vm", "errant-user-live"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	if !hasCommandArg(recorded, "snapshot-delete", "errant-user-live") {
		t.Errorf("expected snapshot-delete command, got: %v", recorded)
	}

	// Test running domain disk-mode shutdown + restart cycle
	var runningRecorded [][]string

	origExec := execCommand
	defer func() { execCommand = origExec }()

	domstateCalls := 0
	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		runningRecorded = append(runningRecorded, append([]string{name}, args...))

		joined := strings.Join(args, " ")
		if strings.Contains(joined, "domstate") {
			domstateCalls++
			if domstateCalls == 1 {
				return exec.CommandContext(ctx, "printf", "running\n")
			}

			return exec.CommandContext(ctx, "printf", "shut off\n")
		}

		return exec.CommandContext(ctx, "true")
	}

	if err := mgr.Create(ctx, "proj-vm", "errant-step-1", "running disk snap", ""); err != nil {
		t.Fatalf("Create on running domain failed: %v", err)
	}

	if !hasCommandSequence(runningRecorded, "shutdown", "snapshot-create-as", "start") {
		t.Errorf("expected shutdown -> snapshot-create-as -> start order, got: %v", runningRecorded)
	}
}

func hasCommandSequence(recorded [][]string, seq ...string) bool {
	idx := 0

	for _, cmd := range recorded {
		if idx < len(seq) && strings.Contains(strings.Join(cmd, " "), seq[idx]) {
			idx++
		}
	}

	return idx == len(seq)
}

func hasCommandArg(recorded [][]string, substrA, substrB string) bool {
	for _, cmd := range recorded {
		joined := strings.Join(cmd, " ")
		if strings.Contains(joined, substrA) && strings.Contains(joined, substrB) {
			return true
		}
	}

	return false
}

func withMockedExternalVirsh(t *testing.T, recorded *[][]string) func() {
	t.Helper()

	origExec := execCommand

	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		*recorded = append(*recorded, append([]string{name}, args...))
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "domstate"):
			return exec.CommandContext(ctx, "printf", "running\n")
		case strings.Contains(joined, "domblklist"):
			out := "Type Device Target Source\n----\nfile disk vda /tmp/root.qcow2\nfile cdrom hda /tmp/ci.iso\n"

			return exec.CommandContext(ctx, "printf", "%s", out)
		case strings.Contains(joined, "snapshot-dumpxml"):
			snapXML := `<domainsnapshot><disks>` +
				`<disk name="vda" snapshot="external">` +
				`<source file="/var/lib/libvirt/images/proj-vm-vda-errant-step-1.qcow2"/>` +
				`</disk></disks></domainsnapshot>`

			return exec.CommandContext(ctx, "printf", "%s", snapXML)
		case strings.Contains(joined, "dumpxml"):
			xmlOut := `<domain><devices>` +
				`<disk device="disk"><source file="/var/lib/libvirt/images/proj-vm-vda-errant-step-1.qcow2" ` +
				`pool="default" volume="proj-vm-root.qcow2"/>` +
				`<target dev="vda"/></disk><disk device="cdrom"><target dev="sda"/></disk>` +
				`</devices></domain>`

			return exec.CommandContext(ctx, "printf", "%s", xmlOut)
		case strings.Contains(joined, "vol-path"):
			return exec.CommandContext(ctx, "printf", "/var/lib/libvirt/images/proj-vm-root.qcow2\n")
		case strings.Contains(joined, "snapshot-info"):
			return exec.CommandContext(ctx, "printf", "Name:           errant-step-1\nLocation:       external\n")
		default:
			return exec.CommandContext(ctx, "true")
		}
	}

	return func() { execCommand = origExec }
}

func TestLibvirtManagerDiskLiveAndExternalDelete(t *testing.T) {
	var recorded [][]string

	cleanup := withMockedExternalVirsh(t, &recorded)
	defer cleanup()

	mgr := NewLibvirtManager()
	ctx := t.Context()

	if err := mgr.Create(ctx, "proj-vm", "errant-step-1", "fast snap", "disk-live"); err != nil {
		t.Fatalf("Create disk-live failed: %v", err)
	}

	if countCommands(recorded, "shutdown") != 0 {
		t.Errorf("expected no shutdown in disk-live mode, got: %v", recorded)
	}

	wantSpec := "--diskspec vda,snapshot=external,file=/var/lib/libvirt/images/proj-vm-vda-errant-step-1.qcow2"
	if !hasCommandArg(recorded, "snapshot-create-as", "--disk-only") ||
		!hasCommandArg(recorded, "snapshot-create-as", "--quiesce") ||
		!hasCommandArg(recorded, "snapshot-create-as", wantSpec) {
		t.Errorf("expected --disk-only, --quiesce, and external --diskspec in snapshot-create-as, got: %v", recorded)
	}

	recorded = nil

	if err := mgr.Delete(ctx, "proj-vm", "errant-step-1"); err != nil {
		t.Fatalf("Delete external snapshot failed: %v", err)
	}

	if !hasCommandArg(recorded, "blockcommit", "--shallow --active --pivot") {
		t.Errorf("expected blockcommit --shallow --active --pivot for external delete, got: %v", recorded)
	}

	if !hasCommandArg(recorded, "snapshot-delete", "--metadata") {
		t.Errorf("expected snapshot-delete --metadata for external delete, got: %v", recorded)
	}

	if !hasCommandArg(recorded, "vol-delete", "proj-vm-vda-errant-step-1.qcow2") {
		t.Errorf("expected vol-delete for overlay cleanup on external delete, got: %v", recorded)
	}
}

func countCommands(recorded [][]string, substr string) int {
	count := 0

	for _, cmd := range recorded {
		if strings.Contains(strings.Join(cmd, " "), substr) {
			count++
		}
	}

	return count
}

func TestLibvirtManagerCleanupAllFileBackedNonDefaultPool(t *testing.T) {
	var recorded [][]string

	origExec := execCommand

	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		recorded = append(recorded, append([]string{name}, args...))
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "snapshot-list"):
			return exec.CommandContext(ctx, "printf", "errant-step-0\n")
		case strings.Contains(joined, "snapshot-info"):
			return exec.CommandContext(ctx, "printf", "Name:           errant-step-0\nLocation:       external\n")
		case strings.Contains(joined, "snapshot-dumpxml"):
			snapXML := `<domainsnapshot><disks>` +
				`<disk name="vda" snapshot="external">` +
				`<source file="/var/lib/libvirt/vmstore/proj-vm-vda-errant-step-0.qcow2"/>` +
				`</disk></disks></domainsnapshot>`

			return exec.CommandContext(ctx, "printf", "%s", snapXML)
		case strings.Contains(joined, "dumpxml"):
			xmlOut := `<domain><devices>` +
				`<disk device="disk"><source file="/var/lib/libvirt/vmstore/proj-vm-root.qcow2"/>` +
				`<target dev="vda"/></disk></devices></domain>`

			return exec.CommandContext(ctx, "printf", "%s", xmlOut)
		case strings.Contains(joined, "pool-list"):
			return exec.CommandContext(ctx, "printf", "default\nvmstore\n")
		default:
			return exec.CommandContext(ctx, "true")
		}
	}
	defer func() { execCommand = origExec }()

	mgr := NewLibvirtManager()
	if err := mgr.CleanupAll(t.Context(), "proj-vm", SnapshotPrefix); err != nil {
		t.Fatalf("CleanupAll failed: %v", err)
	}

	if !hasCommandArg(recorded, "pool-refresh", "vmstore") {
		t.Errorf("expected pool-refresh vmstore, got: %v", recorded)
	}

	if !hasCommandArg(recorded, "vol-delete", "/var/lib/libvirt/vmstore/proj-vm-vda-errant-step-0.qcow2") {
		t.Errorf("expected vol-delete with full path, got: %v", recorded)
	}

	if hasCommandArg(recorded, "vol-delete", "--pool default") {
		t.Errorf("did not expect --pool default for file-backed non-default pool volume, got: %v", recorded)
	}
}

func TestLibvirtManagerDeleteExternalSnapshotErrors(t *testing.T) {
	origExec := execCommand
	defer func() { execCommand = origExec }()

	// 1. Stopped domain with active overlay must fail before deleting metadata.
	var recorded [][]string

	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		recorded = append(recorded, append([]string{name}, args...))
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "snapshot-info"):
			return exec.CommandContext(ctx, "printf", "Name:           errant-step-1\nLocation:       external\n")
		case strings.Contains(joined, "snapshot-dumpxml"):
			snapXML := `<domainsnapshot><disks>` +
				`<disk name="vda" snapshot="external">` +
				`<source file="/var/lib/libvirt/images/proj-vm-vda-errant-step-1.qcow2"/>` +
				`</disk></disks></domainsnapshot>`

			return exec.CommandContext(ctx, "printf", "%s", snapXML)
		case strings.Contains(joined, "domstate"):
			return exec.CommandContext(ctx, "printf", "shut off\n")
		case strings.Contains(joined, "dumpxml"):
			xmlOut := `<domain><devices>` +
				`<disk device="disk"><source file="/var/lib/libvirt/images/proj-vm-vda-errant-step-1.qcow2"/>` +
				`<target dev="vda"/></disk></devices></domain>`

			return exec.CommandContext(ctx, "printf", "%s", xmlOut)
		default:
			return exec.CommandContext(ctx, "true")
		}
	}

	mgr := NewLibvirtManager()
	if err := mgr.Delete(t.Context(), "proj-vm", "errant-step-1"); err == nil {
		t.Fatal("expected error deleting active external snapshot while domain is stopped")
	}

	if hasCommandArg(recorded, "snapshot-delete", "--metadata") ||
		hasCommandArg(recorded, "vol-delete", "errant-step-1") {
		t.Errorf("did not expect snapshot-delete or vol-delete on error, got: %v", recorded)
	}

	// 2. snapshot-dumpxml failure must abort before snapshot-delete --metadata.
	recorded = nil

	execCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		recorded = append(recorded, append([]string{name}, args...))
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "snapshot-info"):
			return exec.CommandContext(ctx, "printf", "Name:           errant-step-1\nLocation:       external\n")
		case strings.Contains(joined, "snapshot-dumpxml"):
			return exec.CommandContext(ctx, "false")
		default:
			return exec.CommandContext(ctx, "true")
		}
	}

	if err := mgr.Delete(t.Context(), "proj-vm", "errant-step-1"); err == nil {
		t.Fatal("expected error when snapshot-dumpxml fails")
	}

	if hasCommandArg(recorded, "snapshot-delete", "--metadata") {
		t.Errorf("did not expect snapshot-delete when snapshot-dumpxml fails, got: %v", recorded)
	}
}

func TestLibvirtManagerDiskTargetsSourceAndDeleteOverlay(t *testing.T) {
	origExec := execCommand
	defer func() { execCommand = origExec }()

	execCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		joined := strings.Join(args, " ")

		switch {
		case strings.Contains(joined, "domblklist"):
			return exec.CommandContext(ctx, "printf",
				" Type   Device   Target   Source\n"+
					"-------------------------------------------------\n"+
					" file   disk     vda      /var/lib/libvirt/images/a.qcow2\n"+
					" file   cdrom    sda      /tmp/seed.iso\n",
			)
		case strings.Contains(joined, "vol-path"):
			return exec.CommandContext(ctx, "printf", "/var/lib/libvirt/vmstore/vol1.qcow2\n")
		case strings.Contains(joined, "vol-delete"):
			return exec.CommandContext(ctx, "false")
		default:
			return exec.CommandContext(ctx, "true")
		}
	}

	mgr := NewLibvirtManager()

	targets, err := mgr.snapshotDiskTargets(t.Context(), "vm1")
	if err != nil {
		t.Fatalf("snapshotDiskTargets failed: %v", err)
	}

	if len(targets) != 1 || targets[0] != "vda" {
		t.Errorf("expected [vda], got %v", targets)
	}

	fileDisk := domainDiskXML{}
	fileDisk.Source.File = "/tmp/disk.qcow2"

	if got := mgr.resolveDiskSourcePath(t.Context(), fileDisk); got != "/tmp/disk.qcow2" {
		t.Errorf("expected /tmp/disk.qcow2, got %q", got)
	}

	poolDisk := domainDiskXML{}
	poolDisk.Source.Pool = "vmstore"
	poolDisk.Source.Volume = "vol1.qcow2"

	if got := mgr.resolveDiskSourcePath(t.Context(), poolDisk); got != "/var/lib/libvirt/vmstore/vol1.qcow2" {
		t.Errorf("expected resolved pool vol path, got %q", got)
	}

	if got := mgr.resolveDiskSourcePath(t.Context(), domainDiskXML{}); got != "" {
		t.Errorf("expected empty path, got %q", got)
	}

	tmpOverlay := filepath.Join(t.TempDir(), "overlay.qcow2")
	if err := os.WriteFile(tmpOverlay, []byte("x"), 0o600); err != nil {
		t.Fatalf("writing temp overlay: %v", err)
	}

	mgr.deleteOverlayVolumes(t.Context(), "", nil)
	mgr.deleteOverlayVolumes(t.Context(), "default", []string{"rel-vol", tmpOverlay})

	if _, err := os.Stat(tmpOverlay); !os.IsNotExist(err) {
		t.Errorf("expected fallback os.Remove to delete %s", tmpOverlay)
	}
}
