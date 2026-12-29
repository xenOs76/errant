# VM Snapshot Performance Report: Libvirt, `k8s-homelab`, Red Hat, and VMware

This report evaluates the fastest ways to snapshot KVM/Libvirt VMs **without rebooting**, analyzes the active configuration of [`examples/k8s-homelab/Errantfile.yaml`](../examples/k8s-homelab/Errantfile.yaml) and [`internal/snapshot/libvirt.go`](../internal/snapshot/libvirt.go), and compares libvirt snapshot practices with Red Hat and VMware ecosystems.

---

## 1. Current State in `k8s-homelab` and Errant

### Active `k8s-homelab` Configuration

From [`examples/k8s-homelab/Errantfile.yaml`](../examples/k8s-homelab/Errantfile.yaml):

- **Driver & Hypervisor**: `libvirt` (QEMU/KVM, `host-passthrough` CPU, ACPI + APIC enabled).
- **Snapshot Mode**: `snapshot_mode: disk` with `shutdown_timeout: "5m"`.
- **Disks**:
  - Every node has a `25G` `qcow2` root disk (`vda`, `virtio` bus) backed by the base Ubuntu 26.04 cloud image.
  - `control-plane` (and `kube-cp-1` in `ha`) has a secondary `20G` `qcow2` disk (`vdb`).
  - Cloud-init NoCloud ISO (`cdrom`) is automatically excluded from snapshots via `--diskspec <dev>,snapshot=no` in `nonSnapshotDisks`.
- **Filesystems**: No `virtiofs` mounts are configured in `k8s-homelab` (unlike `examples/debian/Errantfile.yaml`, which uses `virtiofs` + `memfd` shared memory backing).
- **Guest Agent**: In the pre-change `k8s-homelab` baseline, `internal/pulumi/program.go` did not attach a `qemu-guest-agent` (`org.qemu.guest_agent.0`) virtio-serial channel (now implemented alongside `snapshot_mode: disk-live` in `internal/snapshot/libvirt.go`).

### Why `snapshot_mode: disk` Is Slow

In [`internal/snapshot/libvirt.go`](../internal/snapshot/libvirt.go), `snapshot_mode: disk` executes:

1. `virsh shutdown <domain>` and polls `domstate` every 1s until `shut off` (up to `5m`).
2. `virsh snapshot-create-as <domain> <snap> --description ... --atomic` (an **internal** QCOW2 snapshot).
3. `virsh start <domain>`.

On a 3–4 node `k8s-homelab` cluster, every lifecycle step triggers **3–4 full OS shutdowns and reboots** plus systemd/kubelet/etcd recovery time.

### What `snapshot_mode: live` Currently Does

Setting `snapshot_mode: live` skips `virsh shutdown` and `virsh start`, and runs:

```bash
virsh -c qemu:///system snapshot-create-as <domain> <snap> --description <desc> --atomic
```

on the **running** VM. Because `--disk-only` is **not** passed, libvirt creates an **internal full-state snapshot** (guest RAM + device state + disk) inside the QCOW2 file:

- **Pros**: No reboot; captures exact running Kubernetes/etcd memory state.
- **Cons**: Dumps 2–4 GiB of RAM per node into the QCOW2 file, pauses the VM while saving memory, and bloats the QCOW2 image. (Note: if `virtiofs` were enabled, QEMU blocks live memory/migration state saves unless `virtiofsd` state handling is supported/detached.)

---

## 2. Fastest Ways to Snapshot Libvirt VMs Without Rebooting

Ranked from fastest to most state-complete:

### A. Host Storage CoW Snapshots (ZFS / Btrfs / LVM-thin) + `fsfreeze` — *Fastest (~10–50 ms)*

If `/var/lib/libvirt/images` resides on ZFS, Btrfs, or LVM-thin:

- Quiesce the guest filesystem via `virsh domfsfreeze <domain>` (requires `qemu-guest-agent`), take a storage snapshot (`zfs snapshot`, `btrfs subvolume snapshot`, or `lvcreate -s`), and run `virsh domfsthaw <domain>`.
- **Zero reboot, zero QCOW2 backing-chain growth, near-zero I/O overhead**.
- Trade-off: Managed outside `virsh snapshot-*` metadata unless backed by libvirt storage pool drivers that support native snapshots.

### B. Libvirt External Disk-Only Snapshot + Guest Quiesce — *Sub-second (~100–500 ms)*

```bash
virsh snapshot-create-as <domain> <snap> \
  --disk-only --atomic --quiesce
```

- **How it works**:
  1. `--quiesce` asks `qemu-guest-agent` inside the VM to flush dirty buffers and freeze filesystems (`fsfreeze`).
  2. QEMU atomically creates a new thin QCOW2 overlay file (`<disk>.<snap>`) backed by the previous image, and immediately thaws the guest.
- **Speed**: Sub-second, **no reboot**, **no RAM dump**, works on standard `qcow2` files on any host filesystem (`ext4`, `xfs`, etc.).
- **Trade-off**:
  - Crash/filesystem-consistent (equivalent to a clean disk state at that instant), not RAM-consistent—reverting a running VM restarts it from that disk state (just like booting after a clean snapshot).
  - Creates a QCOW2 backing chain; deleting old snapshots requires online consolidation (`virsh blockcommit <domain> <disk> --active --pivot` or `blockpull`).

### C. Libvirt External Live Snapshot (Disk + Memory) — *Seconds, Zero Reboot on Capture & Revert*

```bash
virsh snapshot-create-as <domain> <snap> \
  --atomic --live \
  --memspec file=/var/lib/libvirt/images/<domain>-<snap>.mem,snapshot=external \
  --diskspec vda,snapshot=external
```

- **Speed**: Slower than disk-only (must write 2–4 GiB of RAM), but **avoids rebooting both when taking the snapshot and when reverting** (instant restore of running kube-apiserver/etcd/pods).

---

## 3. How Red Hat Manages VM Snapshots

### Red Hat Cluster Suite (Pacemaker / RHCS)

- **Pacemaker (`VirtualDomain` resource agent)** handles **high-availability failover** (live migration or fencing + restart of VMs across cluster nodes) and clustered storage locking (GFS2 / CLVM / LVM-HA)—it is **not** a VM snapshot engine.
- In Red Hat HA clusters, online VM snapshots are handled at the storage/libvirt layer using **`qemu-guest-agent` quiesce** (`fsfreeze`) paired with **thin-LVM / Ceph RBD snapshots** or **external QCOW2 overlays**.

### Red Hat Virtualization (RHV / oVirt) & RHEL Libvirt Best Practices

Red Hat's production KVM guidance explicitly **discourages internal QCOW2 snapshots** (`snapshot-create-as` without `--disk-only`) because they pause the VM for extended periods, inflate a single monolithic QCOW2 file, and cannot span raw/block/Ceph storage. Instead, Red Hat uses:

1. **External disk-only snapshots + `qemu-guest-agent` (`--disk-only --quiesce`)** for fast, online, application/filesystem-consistent checkpoints.
2. **Online snapshot merge (`virsh blockcommit --active --pivot`)** to delete snapshots and collapse QCOW2 backing chains without shutting down the VM.
3. **Storage-backed CoW (thin-LVM / Ceph RBD)** where available.

### OpenShift Virtualization (KubeVirt)

KubeVirt follows the same pattern in Kubernetes: it uses **`qemu-guest-agent` `FilesystemFreeze`** combined with **CSI `VolumeSnapshot`** (Ceph RBD, LVM, etc.) for sub-second, reboot-free online snapshots.

---

## 4. Comparison with VMware (ESXi / vSphere)

Libvirt/QEMU's external snapshot architecture maps almost 1:1 to VMware's snapshot model:

| Capability | VMware ESXi / vSphere | Libvirt / QEMU Equivalent |
| --- | --- | --- |
| **Fast disk-only snapshot (no reboot)** | VMDK delta redo-log (`-000001.vmdk`) | External QCOW2 overlay (`--disk-only`) |
| **Filesystem consistency** | VMware Tools Quiesce (`vss` / `sync`) | `qemu-guest-agent` (`--quiesce` / `fsfreeze`) |
| **Memory + disk snapshot** | `.vmsn` memory state + VMDK delta | `--memspec` + `--diskspec` (or internal live snapshot) |
| **Online snapshot deletion / merge** | Online snapshot consolidation | `virsh blockcommit <dom> <dev> --active --pivot` |
| **Boot-time vs. instant revert** | Disk-only boots from delta; memory snapshot restores RAM instantly | `--disk-only` boots from overlay; memory snapshot restores RAM |

The main historical gap was that older `virsh` versions lacked one-command `snapshot-revert` for external snapshots (requiring manual `blockcommit`/XML updates), whereas modern libvirt (>= 9.x/10.x) supports `snapshot-revert` on external snapshots as well.

---

## 5. Recommendations for `k8s-homelab` and Errant

1. **Short-term (today, no code changes)**:
   - For `k8s-homelab`, `snapshot_mode: live` already avoids the 3–4 full shutdown/reboot cycles per step (since `k8s-homelab` does not use `virtiofs`), at the cost of saving RAM per node.
   - If you only need clean OS/cluster checkpoints and don't need mid-flight RAM state, `snapshot_mode: disk` remains the safest option today until `--disk-only --quiesce` is wired in.
2. **Best-practice upgrade in Errant**:
   - **Attach `qemu-guest-agent` channel** (`org.qemu.guest_agent.0`) in [`internal/pulumi/program.go`](../internal/pulumi/program.go) and ensure `qemu-guest-agent` is installed in guest images/cloud-init.
   - **Add an external quiesced disk mode** (e.g. `snapshot_mode: disk-live` or `external`) in [`internal/snapshot/libvirt.go`](../internal/snapshot/libvirt.go) using `--disk-only --atomic --quiesce`, paired with `virsh blockcommit --active --pivot` on `Delete` for VMware-like sub-second, reboot-free snapshots.
