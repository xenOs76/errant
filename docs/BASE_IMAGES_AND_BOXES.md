# Base Images, Specialized Boxes, and Golden-Image Workflows

This document captures architectural considerations for building, caching, and reusing pre-updated base images in **Errant**, and compares Errant's model with HashiCorp Vagrant and standard Linux/KVM tooling.

---

## 1. Why Not a Live "Master VM" Inside `Errantfile.yaml`?

A common question is whether a single `Errantfile.yaml` can declare a "master VM" per image, boot it, run OS updates inside it, and then use that running or shut-down VM's disk as the base image for all other cluster nodes.

In Errant's current architecture, this is **not supported directly in a single topology**:

1. **Pulumi Resource Phase (`internal/pulumi/program.go`)**:
   - `createBaseImageVolumes` declares one base `libvirt.Volume` per unique `(image, storage_pool)` pair from a static URL, local `.qcow2`/`.img` path, or NixOS image build.
   - `createRootVolume` declares every node's root disk as a QCOW2 copy-on-write (COW) overlay (`BackingStore`) pointing directly to that static base volume.
2. **Provisioning Phase**:
   - `global_provision`, per-node `provision`, and `steps` run *after* all Libvirt domains are already created and booted.
   - Because volume backing chains are wired before any VM boots, one node cannot wait for another node to finish provisioning and then use that node's disk as its `BackingStore`.

---

## 2. How Vagrant Handles This

Vagrant **also does not** boot a master VM inside a cluster `Vagrantfile` and clone it on the fly for sibling VMs. Instead, Vagrant separates **box creation** from **box consumption**:

1. **Box Packaging (`vagrant package`)**:
   - A user boots a single VM from a generic base box (e.g., `debian/bookworm64`), runs OS updates and slow setup steps (Docker, `kubeadm`, build toolchains), cleans machine-specific state (SSH host keys, `/etc/machine-id`, `cloud-init` state, package caches), and shuts it down.
   - Running `vagrant package --output my-updated-debian.box` exports the VM's disk and metadata into a `.box` archive (for `vagrant-libvirt`, a QCOW2 disk + `metadata.json` + default `Vagrantfile`).
   - The box is registered locally (`vagrant box add myorg/debian-updated my-updated-debian.box`) or hosted on an HTTP/S3 catalog.
   - Cluster `Vagrantfile`s then reference `config.vm.box = "myorg/debian-updated"`.
2. **Linked Clones**:
   - `vagrant-libvirt` uploads the `.box` QCOW2 into the libvirt storage pool once and creates each VM's root disk as a thin COW clone backed by that box volume—the same mechanism Errant uses in `createRootVolume`.

---

## 3. How Specialized Boxes Are Created and Managed in Practice

Most teams outgrow manual `vagrant package` workflows in favor of reproducible, automated pipelines:

| Approach | How It Works | Best For |
| --- | --- | --- |
| **Packer (`*.pkr.hcl`)** | Boots an ISO or cloud image in QEMU/KVM, runs shell/Ansible provisioners, runs sysprep/`cloud-init clean`, and outputs a versioned `.qcow2` or `.box`. | Full OS customization, multi-distro CI pipelines, scheduled security rebuilds. |
| **Offline Image Patching (`virt-customize`)** | Modifies an existing cloud `.qcow2` *without* booting a VM (`--update`, `--install`, `--run-command 'cloud-init clean --logs'`). | Fast package/update baking on Linux/KVM hosts with minimal overhead. |
| **Declarative OS Builders (NixOS, Butane/CoreOS)** | Generates the exact `.qcow2` image from a declarative configuration rather than mutating a running VM. | Reproducible, immutable infrastructure (already supported in Errant via `images:`). |

### Lifecycle Management Best Practices

- **Sysprep / Cleanup Before Freezing**: Always clear `/etc/machine-id` (`truncate -s 0 /etc/machine-id`), remove `/etc/ssh/ssh_host_*`, and run `cloud-init clean --logs` so cloned nodes regenerate unique identities and run user-data on first boot.
- **Versioning & Checksums**: Tag built images with versions or content hashes (e.g., `debian-13-2026.12.qcow2`) rather than mutating a single unversioned file in place while active VMs have COW overlays pointing to it.
- **Garbage Collection**: Old base images and pool volumes accumulate quickly; `errant image prune` removes interrupted `.part` download files, while `errant image prune --all` removes all completed cached images without checking which are unused.

---

## 4. What Errant Supports Today vs. Future Extensions

### Available Today

- **Local Golden `.qcow2` Consumption**: Point `defaults.image` (or a profile/node `image`) at a local pre-updated `.qcow2` built via Packer, `virt-customize`, or a standalone builder VM. Errant uploads it once per storage pool and backs all nodes off it via COW overlays.
- **Step Checkpoints (`steps:` + snapshots)**: Put slow update/bootstrap tasks in step 1 of `Errantfile.yaml` and use `errant steps revert 1` to reset nodes without destroying and recreating them.
- **Declarative NixOS `images:` (`internal/builder/builder.go`)**: Builds and caches custom NixOS `.qcow2` images automatically before creating cluster nodes.
- **Golden Base Image Builder (`builder: libvirt` / `qemu`)**: Boots a temporary QEMU/KVM VM from a local or remote QCOW2 `source` image (extract the QCOW2 disk first if starting from a Vagrant `.box` archive), runs `inline` or Ansible `playbook` provisioning, executes `cloud-init clean` + sysprep, shuts down cleanly, and caches the resulting compressed `.qcow2` as the base volume for cluster nodes.

### Potential Future Extensions for `images:`

To support offline image patching natively inside `Errantfile.yaml`, the `images:` schema (`imageBuildConfig`) could be extended with:

1. **`builder: virt-customize`**: Takes a `source` image/box, `packages`, and `inline`/`scripts`, patches the cached `.qcow2` offline via `libguestfs`, and keys the cache by input hash.
