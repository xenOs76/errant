<p align="center">
  <img src="docs/errant_logo.jpg" alt="Errant Logo" width="240" />
</p>

# Errant

**A wandering, Linux-native successor to Vagrant for shapeshifting virtualized architectures.**

Errant pairs declarative, profile-driven YAML (`Errantfile.yaml`) with **Pulumi Automation API**, **Libvirt/KVM**, and **Cloud-Init**—compiling into a single Go binary to spin up, snapshot, and reshape multi-node topologies.

## Table of Contents

* [Key Features](#key-features)
* [Installation](#installation)
  * [APT (Debian / Ubuntu)](#apt-debian--ubuntu)
  * [YUM / DNF (RHEL / Rocky / Fedora)](#yum--dnf-rhel--rocky--fedora)
  * [Nix / NUR](#nix--nur)
  * [Go (`go install`)](#go-go-install)
* [Quickstart](#quickstart)
  * [1. Build & Install](#1-build--install)
  * [2. Configuration (`Errantfile.yaml`)](#2-configuration-errantfileyaml)
  * [3. Usage Commands](#3-usage-commands)
* [Verifying Releases](#verifying-releases)
* [Documentation](#documentation)
* [License](#license)

---

<details>
<summary><strong>Key Features</strong></summary>

## Key Features

* **Zero Ruby Dependencies**: Single compiled Go binary driving Libvirt via in-process Pulumi Automation API.
* **Ergonomic Vagrant UX**: Familiar workflow commands (`errant up`, `errant ssh <node>`, `errant status`, `errant halt`, `errant destroy`).
* **Cloud-Native Base Images**: Point nodes directly at upstream Cloud-Init image URLs, local QCOW2 files, or `nix://` targets—no external box registry required.
* **Declarative Profiles & Topologies**: Reusable machine classes (`profiles:`) eliminating repetitive sizing, disk, and script definitions across topologies.
* **JSON Schema Validated**: Schema-backed (`schema/errantfile.schema.json`) with IDE autocompletion (`# yaml-language-server: $schema=...`) and strict validation.
* **Thin Storage**: Fast Copy-on-Write (COW) overlay disks backed by cached vendor cloud images (Ubuntu, Debian, NixOS, Fedora).
* **Native Cloud-Init**: Declarative guest user initialization, SSH key injection, and hostname configuration via NoCloud ISOs.
* **Modern File Sharing**: Native Linux `virtiofs` replacing brittle 9p mounts and root-requiring host NFS exports.
* **Ansible & SSH Integration**: Automatically emits dynamic OpenSSH config (`.errant/ssh_config`) and Ansible inventories (`.errant/inventory.ini`).
* **Lifecycle Steps & Snapshots**: Optional declarative `steps:` and ad-hoc `errant steps save` checkpoints backed by Libvirt/QCOW2 snapshots for instant rollback and iteration.

</details>

---

<details>
<summary><strong>Installation</strong></summary>

## Installation

### APT (Debian / Ubuntu)

Configure the signed repository (see [repo.os76.xyz](https://repo.os76.xyz)):

```shell
sudo rm -f /etc/apt/sources.list.d/os76.list
sudo install -d -m 0755 /etc/apt/keyrings
curl -fsSL https://repo.os76.xyz/keys/os76-repo.gpg | sudo tee /etc/apt/keyrings/os76-repo.gpg >/dev/null
cat <<'EOF' | sudo tee /etc/apt/sources.list.d/os76.sources >/dev/null
Types: deb
URIs: https://repo.os76.xyz/apt
Suites: stable
Components: main
Signed-By: /etc/apt/keyrings/os76-repo.gpg
EOF
sudo apt-get update && sudo apt-get install -y errant
```

### YUM / DNF (RHEL / Rocky / Fedora)

Configure the signed repository (see [repo.os76.xyz](https://repo.os76.xyz)):

```shell
cat <<'EOF' | sudo tee /etc/yum.repos.d/os76.repo >/dev/null
[os76]
name=OS76 Yum Repo
baseurl=https://repo.os76.xyz/yum/$basearch/
enabled=1
gpgcheck=1
repo_gpgcheck=1
gpgkey=https://repo.os76.xyz/keys/os76-repo.asc
EOF
sudo dnf makecache && sudo dnf install -y errant
```

### Nix / NUR

Nix users can install `errant` from [xenOs76/nur-packages](https://github.com/xenOs76/nur-packages):

Add the channel and launch a shell:

```shell
nix-channel --add https://github.com/xenOs76/nur-packages/archive/main.tar.gz nur-os76
nix-channel --update
nix-shell -p '(import <nur-os76> { pkgs = import <nixpkgs> {}; }).errant'
```

Or reference it in a `flake.nix`:

```nix
{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    nur-os76.url = "github:xenOs76/nur-packages";
  };

  outputs = { nixpkgs, nur-os76, ... }: let
    system = "x86_64-linux";
    pkgs = import nixpkgs { inherit system; };
    errant = pkgs.callPackage (nur-os76 + "/pkgs/errant") {};
  in {
    packages.${system}.default = errant;
  };
}
```

### Go (`go install`)

Requires Go `1.26+`:

```shell
go install github.com/xenos76/errant@latest
```

</details>

---

<details>
<summary><strong>Quickstart</strong></summary>

## Quickstart

### 1. Build & Install

```bash
# Using Nix shell (direnv will automatically load it via .envrc):
nix-shell --run ./build.sh

# Or directly using the build script:
./build.sh

# The compiled binary is output to dist/errant:
./dist/errant --help
```

### 2. Configuration (`Errantfile.yaml`)

```yaml
# yaml-language-server: $schema=./schema/errantfile.schema.json
version: "1"
project: k8s-homelab

defaults:
  image: "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"
  memory_mb: 2048
  cpus: 2
  root_disk_size: "25G"
  ssh:
    user: errant

network:
  subnet: "192.168.56.0/24"
  bridge: "errbr-56"
  dhcp: true

profiles:
  control-plane:
    role: control-plane
    memory_mb: 4096
    cpus: 2
    disks:
      - device: vdb
        size: "20G"
        format: qcow2
    provision:
      - type: shell
        script: scripts/common.sh

  worker:
    role: worker
    memory_mb: 2048
    cpus: 2
    provision:
      - type: shell
        script: scripts/common.sh

topologies:
  standard:
    description: "Standard: 1 Control Plane + 2 Workers"
    nodes:
      - name: kube-control-plane
        profile: control-plane
        ip: 192.168.56.10

      - name: "kube-worker-${index}"
        profile: worker
        count: 2
        ip_start: 192.168.56.21

  ha:
    description: "HA: 3 Control Planes + 1 Worker"
    nodes:
      - name: "kube-cp-${index}"
        profile: control-plane
        count: 3
        ip_start: 192.168.56.10
        memory_mb: 2560
        disks:
          - condition: "${index} == 1"
            device: vdb
            size: "20G"

      - name: kube-worker-1
        profile: worker
        ip: 192.168.56.21
```

### 3. Usage Commands

```bash
# Launch interactive Bubble Tea wizard to scaffold a new Errantfile.yaml
errant init

# Validate configuration against JSON schema
errant validate

# Boot cluster topology
errant up
errant up --topology=ha
errant up --step 1         # Boot and advance only through step 1
errant up --no-steps       # Boot without running lifecycle steps or snapshots

# Manage lifecycle steps and VM snapshots
errant steps list
errant steps apply          # Advance remaining steps
errant steps save debug1 -m "Before testing config change"
errant steps revert 1       # Revert VMs to step 1 snapshot
errant steps revert user:debug1

# Check cluster state
errant status

# Run provisioners on running nodes
errant provision
errant provision kube-control-plane

# Manage cached base images
errant image list
errant image build
errant image prune

# Connect to a node interactively
errant ssh kube-control-plane

# Inspect generated OpenSSH config or Ansible inventory
errant ssh-config
errant inventory

# Gracefully halt running machines
errant halt

# Teardown infrastructure
errant destroy

# Print build version
errant version
```

</details>

---

<details>
<summary><strong>Verifying Releases</strong></summary>

## Verifying Releases

Release artifacts (`.tar.gz`, `.deb`, `.rpm`, and `*_checksums.txt`) are signed with Sigstore Cosign (`.sigstore.json` bundles) and include GitHub SLSA Build Provenance attestations:

```bash
VERSION=0.2.1
CHECKSUMS="errant_${VERSION}_checksums.txt"
ARTIFACT="errant_${VERSION}_Linux_x86_64.tar.gz"

# 1. Verify the checksums file with Cosign
cosign verify-blob \
  --bundle "${CHECKSUMS}.sigstore.json" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity "https://github.com/xenOs76/errant/.github/workflows/release.yml@refs/tags/${VERSION}" \
  "${CHECKSUMS}"

# 2. Verify GitHub Build Provenance attestation for the archive
gh attestation verify "${ARTIFACT}" \
  --repo xenOs76/errant \
  --signer-workflow xenOs76/errant/.github/workflows/release.yml \
  --source-ref "refs/tags/${VERSION}"

# 3. Verify the downloaded archive matches the signed checksums
sha256sum --ignore-missing -c "${CHECKSUMS}"
```

</details>

---

<details>
<summary><strong>Documentation</strong></summary>

## Documentation

* [Architecture & Implementation Plan](docs/PLAN.md) — architectural rationale, Pulumi/Libvirt design, and design decisions.
* [Provisioning Plan](docs/PROVISIONING_PLAN.md) — in-guest script, file, and `virtiofs` mount provisioning design.
* [NixOS Image Generation Plan](docs/NIXOS_IMAGE_GENERATION_PLAN.md) — native NixOS QCOW2 image caching and NoCloud boot flow.
* [Release Pipeline Plan](docs/RELEASE_PIPELINE_PLAN.md) — GoReleaser, SBOM, and signing workflow.

</details>

---

<details>
<summary><strong>License</strong></summary>

## License

[MIT](LICENSE)

</details>

