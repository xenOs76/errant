package pulumi

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/xenos76/errant/internal/config"
)

func TestMain(m *testing.M) {
	origResolve := ResolveImageFunc
	ResolveImageFunc = func(_ context.Context, img string, _ map[string]config.ImageBuildConfig) (string, error) {
		return img, nil
	}

	defer func() { ResolveImageFunc = origResolve }()

	m.Run()
}

type clusterMocks struct {
	mu        sync.Mutex
	resources []string
	pools     map[string]string
}

func (*clusterMocks) Call(_ pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return resource.PropertyMap{}, nil
}

func (m *clusterMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.resources = append(m.resources, args.TypeToken+":"+args.Name)

	if m.pools == nil {
		m.pools = make(map[string]string)
	}

	if poolVal, ok := args.Inputs["pool"]; ok && poolVal.IsString() {
		m.pools[args.Name] = poolVal.StringValue()
	}

	outputs := args.Inputs.Copy()

	return args.Name + "-id", outputs, nil
}

func newTestCluster() *config.ResolvedCluster {
	return &config.ResolvedCluster{
		Project:  "test-proj",
		Topology: "standard",
		Network: config.ResolvedNetwork{
			Mode:   "nat",
			Subnet: "192.168.56.0/24",
			DHCP:   true,
		},
		Nodes: []config.ResolvedNode{
			{
				Name:         "cp-1",
				Role:         "control-plane",
				MemoryMB:     4096,
				CPUs:         2,
				RootDiskSize: "25G",
				Image:        "https://example.com/test.qcow2",
				IP:           "192.168.56.10",
				Disks: []config.DiskConfig{
					{
						Device: "vdb",
						Size:   "10G",
						Format: "qcow2",
						Pool:   "default",
					},
				},
				SSH: config.SSHConfig{
					User: "vagrant",
				},
			},
			{
				Name:         "worker-1",
				Role:         "worker",
				MemoryMB:     2048,
				CPUs:         2,
				RootDiskSize: "20G",
				Image:        "https://example.com/test.qcow2",
				IP:           "192.168.56.21",
				SSH: config.SSHConfig{
					User: "vagrant",
				},
			},
		},
	}
}

func TestNewClusterProgram(t *testing.T) {
	cluster := newTestCluster()
	mocks := &clusterMocks{}

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		program := NewClusterProgram(cluster)

		return program(ctx)
	}, pulumi.WithMocks("test-project", "test-stack", mocks))
	if err != nil {
		t.Fatalf("program execution failed: %v", err)
	}

	mocks.mu.Lock()
	defer mocks.mu.Unlock()

	expectedTypes := []string{
		"libvirt:index/network:Network",
		"libvirt:index/volume:Volume",
		"libvirt:index/cloudinitDisk:CloudinitDisk",
		"libvirt:index/domain:Domain",
	}

	for _, expected := range expectedTypes {
		found := false

		for _, r := range mocks.resources {
			if len(r) >= len(expected) && r[:len(expected)] == expected {
				found = true

				break
			}
		}

		if !found {
			t.Errorf("expected resource of type %s in mock resources, got: %v", expected, mocks.resources)
		}
	}
}

func TestClusterProgramCustomStoragePool(t *testing.T) {
	cluster := newTestCluster()
	cluster.Nodes[0].StoragePool = "vmstore"
	cluster.Nodes[0].Disks[0].Pool = "vmstore"
	cluster.Nodes[1].StoragePool = "vmstore"

	mocks := &clusterMocks{}

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		return NewClusterProgram(cluster)(ctx)
	}, pulumi.WithMocks("test-project", "test-stack", mocks))
	if err != nil {
		t.Fatalf("program execution failed: %v", err)
	}

	mocks.mu.Lock()
	defer mocks.mu.Unlock()

	for _, resName := range []string{"base_image_1", "root_cp_1", "ci_vol_cp_1", "root_worker_1", "ci_vol_worker_1"} {
		if got := mocks.pools[resName]; got != "vmstore" {
			t.Errorf("expected resource %s in pool 'vmstore', got %q", resName, got)
		}
	}
}

func TestRunnerInitialization(t *testing.T) {
	tmpDir := t.TempDir()
	runner := NewRunner(tmpDir, "test-proj")

	if runner.ProjectName != "test-proj" {
		t.Errorf("expected ProjectName 'test-proj', got: %s", runner.ProjectName)
	}

	if runner.BackendURL != "file://"+tmpDir+"/.errant/state" {
		t.Errorf("expected BackendURL 'file://%s/.errant/state', got: %s", tmpDir, runner.BackendURL)
	}
}

func TestMultiNetworkProgramAndCloudInit(t *testing.T) {
	cluster := newTestCluster()
	cluster.Networks = []config.ResolvedNetwork{
		{Name: "main", Mode: "private", Subnet: "192.168.56.0/24", Bridge: "errbr-56", DHCP: true},
		{Name: "service", Mode: "private", Subnet: "192.168.58.0/24", Bridge: "errbr-58", DHCP: true},
	}
	cluster.Nodes[0].Interfaces = []config.ResolvedNodeInterface{
		{Network: "main", IP: "192.168.56.10"},
		{Network: "service", IP: "192.168.58.10"},
	}

	netCfg := renderCloudInitNetworkConfig(cluster.Networks, cluster.Nodes[0], 0)
	if !strings.Contains(netCfg, "use-routes: false") {
		t.Errorf("expected secondary interface use-routes: false in netplan config, got:\n%s", netCfg)
	}

	if networkResourceKey("a-b") == networkResourceKey("a_b") {
		t.Fatal("expected distinct network resource keys for a-b and a_b")
	}

	staticNets := []config.ResolvedNetwork{
		{Name: "main", Mode: "private", Subnet: "10.20.0.0/24", Gateway: "10.20.0.1", DHCP: false},
	}
	staticNode := config.ResolvedNode{
		Name:       "static-1",
		Interfaces: []config.ResolvedNodeInterface{{Network: "main", IP: "10.20.0.10"}},
	}

	staticCfg := renderCloudInitNetworkConfig(staticNets, staticNode, 0)
	if !strings.Contains(staticCfg, "10.20.0.10/24") || !strings.Contains(staticCfg, "via: 10.20.0.1") {
		t.Errorf("expected static address and default gateway in netplan config, got:\n%s", staticCfg)
	}

	mocks := &clusterMocks{}

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		return NewClusterProgram(cluster)(ctx)
	}, pulumi.WithMocks("test-project", "test-stack", mocks))
	if err != nil {
		t.Fatalf("program execution failed: %v", err)
	}

	mocks.mu.Lock()
	defer mocks.mu.Unlock()

	netCount := 0

	for _, r := range mocks.resources {
		if strings.HasPrefix(r, "libvirt:index/network:Network:") {
			netCount++
		}
	}

	if netCount != 2 {
		t.Errorf("expected 2 libvirt Network resources, got %d (%v)", netCount, mocks.resources)
	}
}

func TestDefaultGatewayForNetworkAndBuildFilesystems(t *testing.T) {
	if got := defaultGatewayForNetwork(config.ResolvedNetwork{Gateway: "10.0.0.254"}); got != "10.0.0.254" {
		t.Errorf("expected explicit gateway, got %q", got)
	}

	if got := defaultGatewayForNetwork(config.ResolvedNetwork{Subnet: "192.168.50.0/24"}); got != "192.168.50.1" {
		t.Errorf("expected 192.168.50.1, got %q", got)
	}

	if got := defaultGatewayForNetwork(config.ResolvedNetwork{Subnet: "not-a-cidr"}); got != "" {
		t.Errorf("expected empty gateway for invalid CIDR, got %q", got)
	}

	if got := defaultGatewayForNetwork(config.ResolvedNetwork{Subnet: "fd00::/64"}); got != "" {
		t.Errorf("expected empty gateway for IPv6 CIDR, got %q", got)
	}

	cluster := &config.ResolvedCluster{ProjectDir: "/tmp/proj"}
	node := config.ResolvedNode{
		SyncedFolders: []config.SyncedFolderConfig{
			{Source: "data", Target: "/mnt/data", Type: "virtiofs", ReadOnly: true},
			{Source: "/abs", Target: "/mnt/abs", Type: "9p"},
			{Source: "ignored", Target: "/mnt/ign", Type: "nfs"},
		},
	}

	fsList, hasVirtioFS := buildFilesystems(cluster, node)
	if !hasVirtioFS {
		t.Error("expected hasVirtioFS to be true")
	}

	if len(fsList) != 2 {
		t.Fatalf("expected 2 filesystems, got %d", len(fsList))
	}
}
