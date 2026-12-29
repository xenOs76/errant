// Package pulumi defines and runs the Pulumi Libvirt/KVM infrastructure program for Errant topologies.
package pulumi

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/xenos76/errant/internal/cache"
	"github.com/xenos76/errant/internal/config"
	"github.com/xenos76/errant/internal/pulumi/sdks/libvirt/libvirt"
)

// ResolveImageFunc delegates to cache.ResolveClusterImage, exposed for mocking in tests.
var ResolveImageFunc = cache.ResolveClusterImage

// NewClusterProgram creates an inline Pulumi program from a resolved cluster topology.
func NewClusterProgram(cluster *config.ResolvedCluster) pulumi.RunFunc {
	return func(ctx *pulumi.Context) error {
		networks, err := createNetworks(ctx, cluster)
		if err != nil {
			return fmt.Errorf("creating networks: %w", err)
		}

		baseImageVolumes, err := createBaseImageVolumes(ctx, cluster)
		if err != nil {
			return fmt.Errorf("creating base image volumes: %w", err)
		}

		for idx, node := range cluster.Nodes {
			if err := createNodeResources(ctx, cluster, node, idx, networks, baseImageVolumes); err != nil {
				return fmt.Errorf("creating node %s resources: %w", node.Name, err)
			}
		}

		return nil
	}
}

func clusterNetworks(cluster *config.ResolvedCluster) []config.ResolvedNetwork {
	if len(cluster.Networks) > 0 {
		return cluster.Networks
	}

	netCfg := cluster.Network
	if netCfg.Name == "" {
		netCfg.Name = "main"
	}

	return []config.ResolvedNetwork{netCfg}
}

func createNetworks(ctx *pulumi.Context, cluster *config.ResolvedCluster) (map[string]*libvirt.Network, error) {
	nets := clusterNetworks(cluster)
	result := make(map[string]*libvirt.Network, len(nets))

	for _, netCfg := range nets {
		resKey := "cluster_net"
		netName := cluster.Project + "-net"

		if len(nets) > 1 {
			resKey = "cluster_net_" + networkResourceKey(netCfg.Name)
			netName = fmt.Sprintf("%s-%s", cluster.Project, netCfg.Name)
		}

		netArgs := &libvirt.NetworkArgs{
			Name:      pulumi.String(netName),
			Autostart: pulumi.Bool(true),
			Forward: &libvirt.NetworkForwardArgs{
				Mode: pulumi.String("nat"),
			},
		}

		if netCfg.Bridge != "" {
			netArgs.Bridge = &libvirt.NetworkBridgeArgs{
				Name: pulumi.String(netCfg.Bridge),
			}
		}

		if ipCfg := buildNetworkIPConfig(netCfg, cluster.Nodes); ipCfg != nil {
			netArgs.Ips = libvirt.NetworkIpArray{ipCfg}
		}

		network, err := libvirt.NewNetwork(ctx, resKey, netArgs)
		if err != nil {
			return nil, fmt.Errorf("declaring libvirt network %s: %w", netName, err)
		}

		result[netCfg.Name] = network
	}

	return result, nil
}

func buildNetworkIPConfig(netCfg config.ResolvedNetwork, nodes []config.ResolvedNode) *libvirt.NetworkIpArgs {
	if netCfg.Subnet == "" {
		return nil
	}

	gwIP, prefixLen, err := resolveGatewayAndPrefix(netCfg.Subnet, netCfg.Gateway)
	if err != nil {
		return nil
	}

	ipCfg := &libvirt.NetworkIpArgs{
		Address: pulumi.String(gwIP),
		Prefix:  pulumi.Float64(float64(prefixLen)),
	}

	if netCfg.DHCP {
		hosts := buildDHCPHosts(netCfg.Name, nodes)
		ipCfg.Dhcp = &libvirt.NetworkIpDhcpArgs{
			Hosts: hosts,
		}
	}

	return ipCfg
}

func buildDHCPHosts(networkName string, nodes []config.ResolvedNode) libvirt.NetworkIpDhcpHostArray {
	var hosts libvirt.NetworkIpDhcpHostArray

	for nodeIdx, node := range nodes {
		if len(node.Interfaces) == 0 {
			if node.IP == "" {
				continue
			}

			hosts = append(hosts, &libvirt.NetworkIpDhcpHostArgs{
				Mac:  pulumi.String(generateInterfaceMAC(nodeIdx+1, 0)),
				Ip:   pulumi.String(node.IP),
				Name: pulumi.String(node.Name),
			})

			continue
		}

		for ifaceIdx, iface := range node.Interfaces {
			if iface.Network != networkName || iface.IP == "" {
				continue
			}

			hosts = append(hosts, &libvirt.NetworkIpDhcpHostArgs{
				Mac:  pulumi.String(generateInterfaceMAC(nodeIdx+1, ifaceIdx)),
				Ip:   pulumi.String(iface.IP),
				Name: pulumi.String(node.Name),
			})
		}
	}

	return hosts
}

func resolveGatewayAndPrefix(subnet, gateway string) (string, int, error) {
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", 0, err
	}

	ones, _ := ipNet.Mask.Size()
	if gateway != "" {
		return gateway, ones, nil
	}

	gw := make(net.IP, len(ipNet.IP))
	copy(gw, ipNet.IP)

	if ipv4 := gw.To4(); ipv4 != nil {
		ipv4[3]++

		return ipv4.String(), ones, nil
	}

	return gw.String(), ones, nil
}

func nodePool(node config.ResolvedNode) string {
	if node.StoragePool != "" {
		return node.StoragePool
	}

	return "default"
}

func createBaseImageVolumes(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
) (map[string]*libvirt.Volume, error) {
	imageVolumes := make(map[string]*libvirt.Volume)
	imgIdx := 1

	for _, node := range cluster.Nodes {
		if node.Image == "" {
			continue
		}

		pool := nodePool(node)
		mapKey := node.Image + "@" + pool

		if _, exists := imageVolumes[mapKey]; exists {
			continue
		}

		key := fmt.Sprintf("base_image_%d", imgIdx)
		imgIdx++

		localSource, err := ResolveImageFunc(ctx.Context(), node.Image, cluster.Images)
		if err != nil {
			return nil, fmt.Errorf("caching base image %s: %w", node.Image, err)
		}

		volArgs := &libvirt.VolumeArgs{
			Name: pulumi.String(fmt.Sprintf("%s-%s.qcow2", cluster.Project, key)),
			Pool: pulumi.String(pool),
			Target: &libvirt.VolumeTargetArgs{
				Format: &libvirt.VolumeTargetFormatArgs{
					Type: pulumi.String("qcow2"),
				},
			},
			Create: &libvirt.VolumeCreateArgs{
				Content: &libvirt.VolumeCreateContentArgs{
					Url: pulumi.String(localSource),
				},
			},
		}

		vol, err := libvirt.NewVolume(ctx, key, volArgs)
		if err != nil {
			return nil, fmt.Errorf("declaring base image volume %s: %w", key, err)
		}

		imageVolumes[mapKey] = vol
	}

	return imageVolumes, nil
}

func createNodeResources(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	nodeIdx int,
	networks map[string]*libvirt.Network,
	baseImageVolumes map[string]*libvirt.Volume,
) error {
	safeName := sanitizeResourceName(node.Name)

	rootVol, err := createRootVolume(ctx, cluster, node, safeName, baseImageVolumes)
	if err != nil {
		return err
	}

	secDisks, err := createSecondaryVolumes(ctx, cluster, node, safeName)
	if err != nil {
		return err
	}

	ciVol, err := createCloudInitDisk(ctx, cluster, node, nodeIdx, safeName)
	if err != nil {
		return err
	}

	res := domainResourceSet{
		safeName: safeName,
		nodeIdx:  nodeIdx,
		networks: networks,
		rootVol:  rootVol,
		ciVol:    ciVol,
		secDisks: secDisks,
	}

	if err := createDomain(ctx, cluster, node, res); err != nil {
		return err
	}

	if node.IP != "" {
		ctx.Export("ip_"+safeName, pulumi.String(node.IP))
	}

	return nil
}

func createRootVolume(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	safeName string,
	baseImageVolumes map[string]*libvirt.Volume,
) (*libvirt.Volume, error) {
	pool := nodePool(node)

	baseVol, ok := baseImageVolumes[node.Image+"@"+pool]
	if !ok {
		return nil, fmt.Errorf("missing base image volume for node %s (image %s, pool %s)", node.Name, node.Image, pool)
	}

	rootArgs := &libvirt.VolumeArgs{
		Name: pulumi.String(fmt.Sprintf("%s-%s-root.qcow2", cluster.Project, node.Name)),
		Pool: pulumi.String(pool),
		Target: &libvirt.VolumeTargetArgs{
			Format: &libvirt.VolumeTargetFormatArgs{
				Type: pulumi.String("qcow2"),
			},
		},
		BackingStore: &libvirt.VolumeBackingStoreArgs{
			Path: baseVol.Path,
			Format: &libvirt.VolumeBackingStoreFormatArgs{
				Type: pulumi.String("qcow2"),
			},
		},
	}

	if node.RootDiskSize != "" {
		if sizeBytes, err := parseSizeToBytes(node.RootDiskSize); err == nil && sizeBytes > 0 {
			rootArgs.Capacity = pulumi.Float64(float64(sizeBytes))
		}
	}

	vol, err := libvirt.NewVolume(ctx, "root_"+safeName, rootArgs)
	if err != nil {
		return nil, fmt.Errorf("declaring root volume for node %s: %w", node.Name, err)
	}

	return vol, nil
}

func createSecondaryVolumes(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	safeName string,
) ([]*libvirt.Volume, error) {
	var disks []*libvirt.Volume

	for dIdx, d := range node.Disks {
		dKey := fmt.Sprintf("disk_%s_%s_%d", safeName, d.Device, dIdx)
		dArgs := &libvirt.VolumeArgs{
			Name: pulumi.String(fmt.Sprintf("%s-%s-%s.qcow2", cluster.Project, node.Name, d.Device)),
			Pool: pulumi.String(d.Pool),
			Target: &libvirt.VolumeTargetArgs{
				Format: &libvirt.VolumeTargetFormatArgs{
					Type: pulumi.String(d.Format),
				},
			},
		}

		if sizeBytes, err := parseSizeToBytes(d.Size); err == nil && sizeBytes > 0 {
			dArgs.Capacity = pulumi.Float64(float64(sizeBytes))
		}

		vol, err := libvirt.NewVolume(ctx, dKey, dArgs)
		if err != nil {
			return nil, fmt.Errorf("declaring secondary disk %s: %w", dKey, err)
		}

		disks = append(disks, vol)
	}

	return disks, nil
}

func createCloudInitDisk(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	nodeIdx int,
	safeName string,
) (*libvirt.Volume, error) {
	userData := renderCloudInitUserData(node)
	metaData := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", node.Name, node.Name)
	isoName := fmt.Sprintf("%s-%s-ci.iso", cluster.Project, node.Name)

	ciArgs := &libvirt.CloudinitDiskArgs{
		Name:     pulumi.String(isoName),
		UserData: pulumi.String(userData),
		MetaData: pulumi.String(metaData),
	}

	if netCfg := renderCloudInitNetworkConfig(cluster.Networks, node, nodeIdx); netCfg != "" {
		ciArgs.NetworkConfig = pulumi.String(netCfg)
	}

	ci, err := libvirt.NewCloudinitDisk(ctx, "ci_"+safeName, ciArgs)
	if err != nil {
		return nil, fmt.Errorf("declaring cloudinit disk for node %s: %w", node.Name, err)
	}

	volArgs := &libvirt.VolumeArgs{
		Name: pulumi.String(isoName),
		Pool: pulumi.String(nodePool(node)),
		Target: &libvirt.VolumeTargetArgs{
			Format: &libvirt.VolumeTargetFormatArgs{
				Type: pulumi.String("raw"),
			},
		},
		Create: &libvirt.VolumeCreateArgs{
			Content: &libvirt.VolumeCreateContentArgs{
				Url: ci.Path,
			},
		},
	}

	vol, err := libvirt.NewVolume(ctx, "ci_vol_"+safeName, volArgs)
	if err != nil {
		return nil, fmt.Errorf("uploading cloudinit volume for node %s: %w", node.Name, err)
	}

	return vol, nil
}

type domainResourceSet struct {
	safeName string
	nodeIdx  int
	networks map[string]*libvirt.Network
	rootVol  *libvirt.Volume
	ciVol    *libvirt.Volume
	secDisks []*libvirt.Volume
}

func createDomain(
	ctx *pulumi.Context,
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	res domainResourceSet,
) error {
	devices, hasVirtioFS := buildDomainDevices(cluster, node, res)

	domArgs := &libvirt.DomainArgs{
		Name:       pulumi.String(fmt.Sprintf("%s-%s", cluster.Project, node.Name)),
		Type:       pulumi.String("kvm"),
		Memory:     pulumi.Float64(float64(node.MemoryMB)),
		MemoryUnit: pulumi.String("MiB"),
		Vcpu:       pulumi.Float64(float64(node.CPUs)),
		Cpu: &libvirt.DomainCpuArgs{
			Mode: pulumi.String("host-passthrough"),
		},
		Os: &libvirt.DomainOsArgs{
			Type: pulumi.String("hvm"),
		},
		Features: &libvirt.DomainFeaturesArgs{
			Acpi: pulumi.Bool(true),
			Apic: &libvirt.DomainFeaturesApicArgs{},
		},
		Running: pulumi.Bool(true),
		Devices: devices,
	}

	if hasVirtioFS {
		domArgs.MemoryBacking = &libvirt.DomainMemoryBackingArgs{
			MemorySource: &libvirt.DomainMemoryBackingMemorySourceArgs{
				Type: pulumi.String("memfd"),
			},
			MemoryAccess: &libvirt.DomainMemoryBackingMemoryAccessArgs{
				Mode: pulumi.String("shared"),
			},
		}
	}

	domain, err := libvirt.NewDomain(ctx, "vm_"+res.safeName, domArgs)
	if err != nil {
		return fmt.Errorf("declaring libvirt domain for %s: %w", node.Name, err)
	}

	ctx.Export("id_"+res.safeName, domain.ID())

	return nil
}

func buildDomainDevices(
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	res domainResourceSet,
) (*libvirt.DomainDevicesArgs, bool) {
	diskList := buildDomainDisks(node, res)
	netIfs := buildDomainInterfaces(cluster, node, res)
	filesystems, hasVirtioFS := buildFilesystems(cluster, node)

	devices := &libvirt.DomainDevicesArgs{
		Disks:      diskList,
		Interfaces: netIfs,
		Channels: libvirt.DomainDevicesChannelArray{
			&libvirt.DomainDevicesChannelArgs{
				Source: &libvirt.DomainDevicesChannelSourceArgs{
					Unix: &libvirt.DomainDevicesChannelSourceUnixArgs{
						Mode: pulumi.String("bind"),
					},
				},
				Target: &libvirt.DomainDevicesChannelTargetArgs{
					VirtIo: &libvirt.DomainDevicesChannelTargetVirtIoArgs{
						Name: pulumi.String("org.qemu.guest_agent.0"),
					},
				},
			},
		},
		Consoles: libvirt.DomainDevicesConsoleArray{
			&libvirt.DomainDevicesConsoleArgs{
				Target: &libvirt.DomainDevicesConsoleTargetArgs{
					Port: pulumi.Float64(0),
					Type: pulumi.String("serial"),
				},
			},
		},
		Graphics: libvirt.DomainDevicesGraphicArray{
			&libvirt.DomainDevicesGraphicArgs{
				Spice: &libvirt.DomainDevicesGraphicSpiceArgs{
					AutoPort: pulumi.Bool(true),
				},
			},
		},
	}

	if len(filesystems) > 0 {
		devices.Filesystems = filesystems
	}

	return devices, hasVirtioFS
}

func buildDomainDisks(node config.ResolvedNode, res domainResourceSet) libvirt.DomainDevicesDiskArray {
	diskList := libvirt.DomainDevicesDiskArray{
		&libvirt.DomainDevicesDiskArgs{
			Device: pulumi.String("disk"),
			Driver: &libvirt.DomainDevicesDiskDriverArgs{
				Name: pulumi.String("qemu"),
				Type: pulumi.String("qcow2"),
			},
			Source: &libvirt.DomainDevicesDiskSourceArgs{
				File: &libvirt.DomainDevicesDiskSourceFileArgs{
					File: res.rootVol.Path,
				},
			},
			Target: &libvirt.DomainDevicesDiskTargetArgs{
				Dev: pulumi.String("vda"),
				Bus: pulumi.String("virtio"),
			},
		},
	}

	for idx, sec := range res.secDisks {
		devName := fmt.Sprintf("vd%c", 'b'+idx)
		format := "qcow2"

		if idx < len(node.Disks) {
			if node.Disks[idx].Device != "" {
				devName = node.Disks[idx].Device
			}

			if node.Disks[idx].Format != "" {
				format = node.Disks[idx].Format
			}
		}

		diskList = append(diskList, &libvirt.DomainDevicesDiskArgs{
			Device: pulumi.String("disk"),
			Driver: &libvirt.DomainDevicesDiskDriverArgs{
				Name: pulumi.String("qemu"),
				Type: pulumi.String(format),
			},
			Source: &libvirt.DomainDevicesDiskSourceArgs{
				File: &libvirt.DomainDevicesDiskSourceFileArgs{
					File: sec.Path,
				},
			},
			Target: &libvirt.DomainDevicesDiskTargetArgs{
				Dev: pulumi.String(devName),
				Bus: pulumi.String("virtio"),
			},
		})
	}

	if res.ciVol != nil {
		diskList = append(diskList, &libvirt.DomainDevicesDiskArgs{
			Device: pulumi.String("cdrom"),
			Driver: &libvirt.DomainDevicesDiskDriverArgs{
				Name: pulumi.String("qemu"),
				Type: pulumi.String("raw"),
			},
			Source: &libvirt.DomainDevicesDiskSourceArgs{
				File: &libvirt.DomainDevicesDiskSourceFileArgs{
					File: res.ciVol.Path,
				},
			},
			Target: &libvirt.DomainDevicesDiskTargetArgs{
				Dev: pulumi.String("sda"),
				Bus: pulumi.String("sata"),
			},
		})
	}

	return diskList
}

func buildDomainInterfaces(
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
	res domainResourceSet,
) libvirt.DomainDevicesInterfaceArray {
	nets := clusterNetworks(cluster)
	netByName := make(map[string]config.ResolvedNetwork, len(nets))

	for _, n := range nets {
		netByName[n.Name] = n
	}

	ifaces := node.Interfaces
	if len(ifaces) == 0 && len(nets) > 0 {
		ifaces = []config.ResolvedNodeInterface{{Network: nets[0].Name, IP: node.IP}}
	}

	var result libvirt.DomainDevicesInterfaceArray

	for ifaceIdx, iface := range ifaces {
		lvNet, ok := res.networks[iface.Network]
		if !ok {
			continue
		}

		netCfg := netByName[iface.Network]
		ifArgs := &libvirt.DomainDevicesInterfaceArgs{
			Mac: &libvirt.DomainDevicesInterfaceMacArgs{
				Address: pulumi.String(generateInterfaceMAC(res.nodeIdx+1, ifaceIdx)),
			},
			Model: &libvirt.DomainDevicesInterfaceModelArgs{
				Type: pulumi.String("virtio"),
			},
			Source: &libvirt.DomainDevicesInterfaceSourceArgs{
				Network: &libvirt.DomainDevicesInterfaceSourceNetworkArgs{
					Network: lvNet.Name,
				},
			},
		}

		if ifaceIdx == 0 && netCfg.DHCP {
			waitForIP := &libvirt.DomainDevicesInterfaceWaitForIpArgs{
				Source:  pulumi.String("lease"),
				Timeout: pulumi.Float64(300),
			}

			if netCfg.Subnet != "" {
				waitForIP.Network = pulumi.String(netCfg.Subnet)
			}

			ifArgs.WaitForIp = waitForIP
		}

		result = append(result, ifArgs)
	}

	return result
}

func buildFilesystems(
	cluster *config.ResolvedCluster,
	node config.ResolvedNode,
) (libvirt.DomainDevicesFilesystemArray, bool) {
	var (
		fsList      libvirt.DomainDevicesFilesystemArray
		hasVirtioFS bool
	)

	for _, sf := range node.SyncedFolders {
		if sf.Type != "" && sf.Type != "virtiofs" && sf.Type != "9p" {
			continue
		}

		src := sf.Source
		if !filepath.IsAbs(src) && cluster.ProjectDir != "" {
			src = filepath.Join(cluster.ProjectDir, src)
		}

		if abs, err := filepath.Abs(src); err == nil {
			src = abs
		}

		driverType := "path"
		if sf.Type == "virtiofs" {
			driverType = "virtiofs"
			hasVirtioFS = true
		}

		fsList = append(fsList, &libvirt.DomainDevicesFilesystemArgs{
			AccessMode: pulumi.String("passthrough"),
			Driver: &libvirt.DomainDevicesFilesystemDriverArgs{
				Type: pulumi.String(driverType),
			},
			Source: &libvirt.DomainDevicesFilesystemSourceArgs{
				Mount: &libvirt.DomainDevicesFilesystemSourceMountArgs{
					Dir: pulumi.String(src),
				},
			},
			Target: &libvirt.DomainDevicesFilesystemTargetArgs{
				Dir: pulumi.String(sf.Target),
			},
			ReadOnly: pulumi.Bool(sf.ReadOnly),
		})
	}

	return fsList, hasVirtioFS
}

func sanitizeResourceName(name string) string {
	r := strings.ReplaceAll(name, "-", "_")

	return strings.ReplaceAll(r, ".", "_")
}

func networkResourceKey(name string) string {
	r := sanitizeResourceName(name)
	if r != name {
		sum := sha256.Sum256([]byte(name))
		return fmt.Sprintf("%s_%x", r, sum[:3])
	}

	return r
}

func generateInterfaceMAC(nodeID, ifaceIdx int) string {
	if ifaceIdx == 0 {
		return fmt.Sprintf("52:54:00:56:%02x:%02x", (nodeID>>8)&0xff, nodeID&0xff)
	}

	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", 0x57+ifaceIdx, (nodeID>>8)&0xff, nodeID&0xff)
}

func renderCloudInitNetworkConfig(
	nets []config.ResolvedNetwork,
	node config.ResolvedNode,
	nodeIdx int,
) string {
	if len(node.Interfaces) == 0 {
		return ""
	}

	netMap := make(map[string]config.ResolvedNetwork, len(nets))
	for _, n := range nets {
		netMap[n.Name] = n
	}

	if len(node.Interfaces) == 1 {
		iface := node.Interfaces[0]

		nCfg, hasNet := netMap[iface.Network]
		if !hasNet || nCfg.DHCP || iface.IP == "" {
			return ""
		}
	}

	var sb strings.Builder
	sb.WriteString("version: 2\nethernets:\n")

	for ifaceIdx, iface := range node.Interfaces {
		mac := generateInterfaceMAC(nodeIdx+1, ifaceIdx)
		fmt.Fprintf(&sb, "  nic%d:\n", ifaceIdx)
		fmt.Fprintf(&sb, "    match:\n      macaddress: %q\n", mac)

		nCfg, hasNet := netMap[iface.Network]
		if hasNet && !nCfg.DHCP && iface.IP != "" {
			writeStaticNetplan(&sb, nCfg, iface.IP)

			if ifaceIdx == 0 {
				writeStaticDefaultRoute(&sb, nCfg)
			}

			continue
		}

		sb.WriteString("    dhcp4: true\n")

		if ifaceIdx > 0 {
			sb.WriteString("    dhcp4-overrides:\n      use-routes: false\n")
		}
	}

	return sb.String()
}

func writeStaticNetplan(sb *strings.Builder, nCfg config.ResolvedNetwork, ip string) {
	prefix := "24"

	if _, ipNet, err := net.ParseCIDR(nCfg.Subnet); err == nil {
		ones, _ := ipNet.Mask.Size()
		prefix = strconv.Itoa(ones)
	}

	fmt.Fprintf(sb, "    addresses:\n      - %s/%s\n", ip, prefix)
}

func writeStaticDefaultRoute(sb *strings.Builder, nCfg config.ResolvedNetwork) {
	gw := defaultGatewayForNetwork(nCfg)
	if gw != "" {
		fmt.Fprintf(sb, "    routes:\n      - to: default\n        via: %s\n", gw)
	}
}

func defaultGatewayForNetwork(nCfg config.ResolvedNetwork) string {
	if nCfg.Gateway != "" {
		return nCfg.Gateway
	}

	_, ipNet, err := net.ParseCIDR(nCfg.Subnet)
	if err != nil {
		return ""
	}

	ip4 := ipNet.IP.To4()
	if ip4 == nil {
		return ""
	}

	gw := make(net.IP, len(ip4))
	copy(gw, ip4)
	gw[3]++

	return gw.String()
}

func parseSizeToBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	if s == "" {
		return 0, nil
	}

	multiplier := int64(1)
	unit := s[len(s)-1]
	valStr := s

	if unit >= 'A' && unit <= 'Z' {
		valStr = s[:len(s)-1]

		switch unit {
		case 'K':
			multiplier = 1024
		case 'M':
			multiplier = 1024 * 1024
		case 'G':
			multiplier = 1024 * 1024 * 1024
		case 'T':
			multiplier = 1024 * 1024 * 1024 * 1024
		default:
			multiplier = 1
		}
	}

	val, err := strconv.ParseInt(valStr, 10, 64)
	if err != nil {
		return 0, err
	}

	return val * multiplier, nil
}

func renderCloudInitUserData(node config.ResolvedNode) string {
	var pubKeys []string

	if node.SSH.PublicKey != "" {
		if content, err := os.ReadFile(node.SSH.PublicKey); err == nil {
			pubKeys = append(pubKeys, strings.TrimSpace(string(content)))
		} else {
			pubKeys = append(pubKeys, node.SSH.PublicKey)
		}
	}

	user := node.SSH.User
	if user == "" {
		user = "errant"
	}

	var sb strings.Builder

	_, _ = sb.WriteString("#cloud-config\n")
	fmt.Fprintf(&sb, "hostname: %s\n", node.Name)
	fmt.Fprintf(&sb, "fqdn: %s.local\n", node.Name)
	_, _ = sb.WriteString("manage_etc_hosts: true\n\n")
	_, _ = sb.WriteString("packages:\n")
	_, _ = sb.WriteString("  - qemu-guest-agent\n\n")

	if len(pubKeys) > 0 {
		_, _ = sb.WriteString("ssh_authorized_keys:\n")

		for _, k := range pubKeys {
			fmt.Fprintf(&sb, "  - %s\n", k)
		}

		_, _ = sb.WriteString("\n")
	}

	_, _ = sb.WriteString("users:\n")
	fmt.Fprintf(&sb, "  - name: %s\n", user)
	_, _ = sb.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
	_, _ = sb.WriteString("    shell: /bin/bash\n")

	if len(pubKeys) > 0 {
		_, _ = sb.WriteString("    ssh_authorized_keys:\n")

		for _, k := range pubKeys {
			fmt.Fprintf(&sb, "      - %s\n", k)
		}
	}

	writeCloudInitMounts(&sb, node.SyncedFolders)
	writeCloudInitRuncmd(&sb, user, node.SyncedFolders)

	return sb.String()
}

func writeCloudInitMounts(sb *strings.Builder, folders []config.SyncedFolderConfig) {
	if len(folders) == 0 {
		return
	}

	_, _ = sb.WriteString("\nmounts:\n")

	for _, sf := range folders {
		if sf.Type == "virtiofs" {
			fmt.Fprintf(
				sb,
				"  - [ %q, %q, \"virtiofs\", \"defaults,nofail\", \"0\", \"0\" ]\n",
				sf.Target, sf.Target,
			)
		} else {
			fmt.Fprintf(
				sb,
				"  - [ %q, %q, \"9p\", \"trans=virtio,version=9p2000.L,_netdev,nofail\", \"0\", \"0\" ]\n",
				sf.Target, sf.Target,
			)
		}
	}
}

func writeCloudInitRuncmd(sb *strings.Builder, user string, folders []config.SyncedFolderConfig) {
	_, _ = sb.WriteString("\nruncmd:\n")
	_, _ = sb.WriteString("  - systemctl enable --now qemu-guest-agent || true\n")
	_, _ = sb.WriteString("  - swapoff -a\n")
	fmt.Fprintf(sb, "  - chsh -s /bin/bash %s || usermod -s /bin/bash %s\n", user, user)

	for _, sf := range folders {
		fmt.Fprintf(sb, "  - mkdir -p %s\n", sf.Target)

		if sf.Type == "virtiofs" {
			fmt.Fprintf(sb, "  - mount -t virtiofs %s %s || true\n", sf.Target, sf.Target)
		} else {
			fmt.Fprintf(sb, "  - mount -t 9p -o trans=virtio,version=9p2000.L %s %s || true\n", sf.Target, sf.Target)
		}
	}
}
