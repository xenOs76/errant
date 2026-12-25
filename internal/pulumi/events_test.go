package pulumi

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/auto/events"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
	"github.com/xenos76/errant/internal/config"
)

func makePreEvent(urn, resType string, op apitype.OpType) events.EngineEvent {
	return events.EngineEvent{
		EngineEvent: apitype.EngineEvent{
			ResourcePreEvent: &apitype.ResourcePreEvent{
				Metadata: apitype.StepEventMetadata{URN: urn, Type: resType, Op: op},
			},
		},
	}
}

func makeDiagEvent(severity, msg string) events.EngineEvent {
	return events.EngineEvent{
		EngineEvent: apitype.EngineEvent{
			DiagnosticEvent: &apitype.DiagnosticEvent{Severity: severity, Message: msg},
		},
	}
}

func TestProcessEngineEvents(t *testing.T) {
	evts := []events.EngineEvent{
		makePreEvent("urn:pulumi:dev::errant::libvirt:Domain::node-1", "libvirt:Domain", apitype.OpCreate),
		makePreEvent("urn:pulumi:dev::errant::libvirt:Volume::disk-1", "libvirt:Volume", apitype.OpUpdate),
		makePreEvent("urn:pulumi:dev::errant::libvirt:Net::net-1", "libvirt:Net", apitype.OpDelete),
		makePreEvent("short-urn", "libvirt:Domain", apitype.OpSame),
		makeDiagEvent("error", "libvirt connection failed\n"),
		makeDiagEvent("info", "ignored info message"),
	}

	ch := make(chan events.EngineEvent, len(evts))
	for _, ev := range evts {
		ch <- ev
	}

	close(ch)

	var buf bytes.Buffer
	ProcessEngineEvents(ch, &buf)

	out := buf.String()

	for _, want := range []string{"node-1", "disk-1", "net-1", "libvirt connection failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, out)
		}
	}

	if strings.Contains(out, "short-urn") {
		t.Errorf("expected OpSame event to be skipped, got:\n%s", out)
	}

	if strings.Contains(out, "ignored info message") {
		t.Errorf("expected non-error diagnostic to be skipped, got:\n%s", out)
	}
}

func TestParseDiskSizeBytesAndCloudInit(t *testing.T) {
	sizes := map[string]int64{
		"":    0,
		"1K":  1024,
		"2M":  2 * 1024 * 1024,
		"3G":  3 * 1024 * 1024 * 1024,
		"1T":  1024 * 1024 * 1024 * 1024,
		"5B":  5,
		"512": 512,
	}

	for in, want := range sizes {
		got, err := parseSizeToBytes(in)
		if err != nil || got != want {
			t.Errorf("parseSizeToBytes(%q) = (%d, %v), want %d", in, got, err, want)
		}
	}

	if _, err := parseSizeToBytes("notanumberG"); err == nil {
		t.Error("expected error for invalid disk size")
	}

	pubPath := filepath.Join(t.TempDir(), "id.pub")
	if err := os.WriteFile(pubPath, []byte("ssh-ed25519 AAAA test@host\n"), 0o600); err != nil {
		t.Fatalf("writing pubkey: %v", err)
	}

	node := config.ResolvedNode{
		Name: "node-1",
		SSH:  config.SSHConfig{PublicKey: pubPath},
		SyncedFolders: []config.SyncedFolderConfig{
			{Source: ".", Target: "/errant", Type: "9p"},
		},
	}

	userData := renderCloudInitUserData(node)
	for _, want := range []string{"name: errant", "ssh-ed25519 AAAA test@host", "mounts:", "/errant"} {
		if !strings.Contains(userData, want) {
			t.Errorf("expected cloud-init user-data to contain %q, got:\n%s", want, userData)
		}
	}
}
