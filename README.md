# `image-builder-v2` — Upstream RFC & Go/BuildKit Prototype

[![CI](https://github.com/richardcase/image-builder-v2/actions/workflows/ci.yml/badge.svg)](https://github.com/richardcase/image-builder-v2/actions/workflows/ci.yml)

A next-generation Go + BuildKit prototype and upstream design proposal ([RFC](docs/proposals/20261215-buildkit-go-image-builder.md)) for [`kubernetes-sigs/image-builder`](https://github.com/kubernetes-sigs/image-builder), advancing [issue #1633](https://github.com/kubernetes-sigs/image-builder/issues/1633) and moving beyond Packer `v1.9.5` + Ansible.

## Key Capabilities

- **Zero Packer, zero Ansible, zero builder VMs (Linux):** Uses BuildKit LLB for OCI-cached OS and Kubernetes (`v1.37.4` + `containerd 2.4.3` `version = 3` config) assembly plus rootless offline disk materialization (only Docker/BuildKit is required on the host; `qemu-img` automatically falls back to a container if not installed locally).
- **Three Linux OS models + zero-Packer Windows cloud-builder recipes in one declarative spec (`v1alpha1`):**
  - `ubuntu` — Ubuntu 24.04 mutable rootfs → rootless UEFI GPT + FAT32 ESP + ext4 disks (`raw`, `qcow2`, Azure `vhd`, vSphere `ova`, GCP `gcp-tar`).
  - `bootc` — Fedora / CentOS Stream bootable container (`bootc container lint` + OCI export + Docker-native `bootc install to-disk --via-loopback` disk export).
  - `flatcar` — Flatcar Container Linux `systemd-sysext` `.raw` SquashFS (standalone `amd64`/`arm64` cross-built without binfmt, or rootless offline `debugfs` injection into stock Flatcar vendor images).
  - `windows` — Concrete zero-Packer `OSBuilder` that renders native AWS EC2 Image Builder (`ec2-image-builder-component.yaml`, `ec2-image-builder-recipe.json`) and Azure Image Builder (`azure-image-builder-template.json`) templates + SPDX SBOM from the same `ImageBuildSpec` (`type: recipe`), with live cloud execution planned for Phase 2.
- **Air-Gap / Fast-Boot Pre-Pulled Images (`prepullImages: true`):** Pure-Go `go-containerregistry` pre-pull of all 7 Kubernetes control-plane OCI images into a cached archive imported into `containerd` on first boot.
- **Single-Build Multi-Cloud Fan-Out & Zero-VM AWS Publishing:** Emit `qcow2`, Azure `vhd`, vSphere `ova`, GCP `gcp-tar`, OCI images, and AWS AMIs (via EBS Direct APIs) from one cached BuildKit rootfs.
- **Supply Chain Security:** Emits real **SPDX 2.3 JSON SBOMs** (`<artifact>.spdx.json`) with captured OS package inventory (`dpkg`/`rpm`), Kubernetes/CRI PURLs, and pre-pulled image records.
- **Built-in Verification:** Offline static inspection (`image-builder inspect`), headless QEMU/EDK2 single-node smoke boot + interactive SSH (`image-builder verify-boot`), and rootless 2-node Kubernetes cluster acceptance testing (`image-builder verify-cluster` / `make test-acceptance`).

## Quick Start

```bash
# Build CLI and validate all example specs
make build
for f in examples/*.yaml; do ./bin/image-builder validate -f "$f"; done

# Build Ubuntu 24.04 UEFI qcow2 + SPDX 2.3 SBOM
./bin/image-builder build -f examples/ubuntu-2404-qemu.yaml
./bin/image-builder inspect --artifact ./out/ubuntu-2404-v1.37.4.qcow2 -f examples/ubuntu-2404-qemu.yaml

# Single build -> Multi-cloud fan-out (qcow2 + Azure vhd + vSphere ova + GCP tar.gz + 4x SPDX SBOMs)
./bin/image-builder build -f examples/ubuntu-2404-multicloud.yaml

# Air-gap build with pre-pulled Kubernetes v1.37.4 control-plane images
./bin/image-builder build -f examples/ubuntu-2404-airgap-qemu.yaml

# Cross-build arm64 Flatcar sysext on an amd64 host (zero binfmt emulation!)
./bin/image-builder build -f examples/flatcar-sysext-arm64.yaml
./bin/image-builder inspect --artifact ./out/flatcar-kubernetes-v1.37.4-arm64.raw -f examples/flatcar-sysext-arm64.yaml

# Offline-bake Flatcar qcow2 + live QEMU/Ignition boot verification
./bin/image-builder build -f examples/flatcar-baked-qemu.yaml
./bin/image-builder verify-boot --disk ./out/flatcar-v1.37.4.qcow2 --os flatcar

# Build CentOS Stream 9 bootc OCI + qcow2 disk + live QEMU boot verification
./bin/image-builder build -f examples/centos-bootc-oci.yaml
./bin/image-builder build -f examples/centos-bootc-qemu.yaml
./bin/image-builder verify-boot --disk ./out/centos-bootc-v1.37.4.qcow2 --os bootc

# Bounded user customizations (type: oci + packages + file)
./bin/image-builder build -f examples/ubuntu-2404-oci-custom.yaml

# Render zero-Packer Windows Server 2022 AWS EC2 Image Builder + Azure Image Builder recipes + SPDX SBOM
./bin/image-builder build -f examples/windows-2022-aws.yaml

# Build a hybrid UEFI + Legacy BIOS Ubuntu 24.04 image (AWS Nitro + Non-Nitro Xen HVM) and boot-test both firmwares!
./bin/image-builder build -f examples/ubuntu-2404-hybrid-qemu.yaml
./bin/image-builder inspect --artifact ./out/ubuntu-2404-hybrid-v1.37.4.qcow2 -f examples/ubuntu-2404-hybrid-qemu.yaml
./bin/image-builder verify-boot --disk ./out/ubuntu-2404-hybrid-v1.37.4.qcow2 --os ubuntu --firmware uefi
./bin/image-builder verify-boot --disk ./out/ubuntu-2404-hybrid-v1.37.4.qcow2 --os ubuntu --firmware bios

# Live AWS submission (requires AWS credentials in environment / AWS_PROFILE):
# Custom labels/tags can be set in metadata.labels, spec.outputs[].labels, or via repeatable --label key=value flags!
# 1) Linux Ubuntu 24.04 hybrid AMI (Nitro UEFI + Non-Nitro Xen BIOS) via zero-VM EBS Direct APIs (~1-2 min)
./bin/image-builder build -f examples/ubuntu-2404-aws.yaml --label owner=platform --label env=dev
# 2) Windows Server 2022 AMI via AWS EC2 Image Builder (zero Packer, ~20-35 min)
./bin/image-builder build -f examples/windows-2022-aws-live.yaml --label owner=platform --label env=dev

# Interactive single-VM boot with SSH access
./bin/image-builder verify-boot \
  --disk ./out/ubuntu-2404-v1.37.4.qcow2 \
  --os ubuntu \
  --keep-running \
  --ssh-key ~/.ssh/id_ed25519.pub \
  --ssh-port 2222

# Boot a 2-node Kubernetes v1.37.4 cluster (1 control plane + 1 worker) with generated SSH keypair & host kubeconfig
./bin/image-builder verify-cluster \
  --disk ./out/ubuntu-2404-v1.37.4.qcow2 \
  --os ubuntu \
  --keep-running \
  --kubeconfig-out ./out/kubeconfig \
  --ssh-key-out ./out/id_ed25519
```

## Running Tests

```bash
# Fast unit tests (with race detector)
make test

# Full 2-node (1 control plane + 1 worker) rootless QEMU Kubernetes v1.37.4 acceptance test
make test-acceptance

# Live AWS AMI submission tests (requires AWS credentials; optional AWS_BOOT_TEST=1 AWS_INSTANCE_TYPE=t2.small or t3.small)
make test-aws-linux
make test-aws-windows
```
