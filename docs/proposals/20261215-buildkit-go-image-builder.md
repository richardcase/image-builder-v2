# KEP / CAEP: BuildKit-Backed Go Implementation of `image-builder` (v2)

* **Status:** Provisional / Prototype
* **Authors:** SIG Cluster Lifecycle (`image-builder` contributors)
* **Related Issues:**
  * [`kubernetes-sigs/image-builder#1246`](https://github.com/kubernetes-sigs/image-builder/issues/1246) — Investigate implications of new Packer licensing
  * [`kubernetes-sigs/image-builder#1605`](https://github.com/kubernetes-sigs/image-builder/issues/1605) — E2E / inspect test coverage for machine images
  * [`kubernetes-sigs/image-builder#1633`](https://github.com/kubernetes-sigs/image-builder/issues/1633) — Golang implementation of image-builder with buildkit backend
* **Target Repository:** `kubernetes-sigs/image-builder`
* **Working Prototype Repository:** [`richardcase/image-builder-v2`](https://github.com/richardcase/image-builder-v2)

---

## Table of Contents

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [High-Level Architecture](#high-level-architecture)
  - [Declarative Specification (`v1alpha1`)](#declarative-specification-v1alpha1)
  - [Shared Kubernetes & Runtime Layer (BuildKit LLB)](#shared-kubernetes--runtime-layer-buildkit-llb)
  - [OS Model Strategies (Linux Phase 1)](#os-model-strategies-linux-phase-1)
    - [1. Traditional Rootfs Disks (`ubuntu`, Debian, RPM)](#1-traditional-rootfs-disks-ubuntu-debian-rpm)
    - [2. Bootable Containers (`bootc` — Fedora / CentOS Stream / RHEL)](#2-bootable-containers-bootc--fedora--centos-stream--rhel)
    - [3. Immutable A/B + `systemd-sysext` (`flatcar`)](#3-immutable-ab--systemd-sysext-flatcar)
  - [Future Windows Strategy](#future-windows-strategy)
  - [Rootless Offline Disk Materialization](#rootless-offline-disk-materialization)
  - [Host System Requirements](#host-system-requirements)
  - [Pluggable Cloud Publishers (Zero Builder VMs)](#pluggable-cloud-publishers-zero-builder-vms)
  - [Bounded User Customizations](#bounded-user-customizations)
  - [Supply Chain Security & Provenance](#supply-chain-security--provenance)
  - [Verification: Offline Inspect & QEMU Boot Tests](#verification-offline-inspect--qemu-boot-tests)
- [Modular Maintainer Ownership](#modular-maintainer-ownership)
- [Coexistence & Migration Plan](#coexistence--migration-plan)
- [Alternatives Considered](#alternatives-considered)
- [Implementation History & Roadmap](#implementation-history--roadmap)

---

## Summary

This proposal defines a next-generation, **Go + BuildKit** architecture (`image-builder` v2) to replace the current **Packer + Ansible + Makefile** pipeline in `kubernetes-sigs/image-builder`.

Rather than booting an ephemeral VM per target cloud and running imperative Ansible roles over SSH, `image-builder` v2 assembles OS layers, Kubernetes/CRI layers, and optional user customizations declaratively via **BuildKit LLB**, materializes bootable disk/OCI/`sysext` artifacts **offline and rootless**, validates them via built-in Go inspection and QEMU boot tests, and publishes directly to cloud providers using native cloud snapshot/import SDKs (e.g., AWS EBS Direct APIs, Azure Managed Disk direct upload, GCP GCS import, OCI registries).

Phase 1 scopes execution to three representative Linux OS models — **Ubuntu 24.04 (mutable rootfs)**, **Fedora/CentOS Stream `bootc` (bootable OCI container)**, and **Flatcar Container Linux (`systemd-sysext`)** — while establishing a pluggable `OSBuilder` contract designed to accommodate **Windows Server** in a subsequent phase.

---

## Motivation

`kubernetes-sigs/image-builder` is the de facto Cluster API (CAPI) node image factory, but its current Packer + Ansible architecture faces compounding structural problems:

1. **Packer Licensing Freeze (#1246):** HashiCorp relicensed Packer to BUSL starting in `v1.10.0`. To comply with CNCF/Kubernetes open-source licensing policy, `image-builder` is pinned indefinitely to **Packer `v1.9.5`** (the last MPL-2.0 release), leaving the project exposed to upstream bit-rot, plugin incompatibilities, and unpatched CVEs.
2. **Tight Coupling Between OS and Kubernetes:** OS setup, container runtime configuration, Kubernetes binaries, and cloud-provider scripts are deeply intertwined across Ansible roles and Packer templates. A Kubernetes patch bump (`v1.32.0` → `v1.32.1`) forces a full, multi-minute VM boot and OS provisioning run for every cloud target.
3. **Unbounded Ansible Sprawl:** Years of organic growth produced hundreds of Ansible variables and conditionals. Maintainers have noted that the surface area is difficult to reason about, review, and support.
4. **Slow, Fragile VM-Per-Build Pipelines:** Booting builder VMs on AWS/Azure/GCP/vSphere requires cloud VPC/IAM/security-group setup, SSH/WinRM connectivity, and repeated download/install loops per provider.
5. **Testability Gap (#1605):** Goss provides post-provision checks inside Packer, but the project lacks fast offline inspection assertions and reproducible end-to-end boot verification tests that run in standard Kubernetes CI (Prow).

### Goals

- Eliminate Packer and Ansible as build-time dependencies for Linux CAPI node images.
- Separate **Base OS**, **Kubernetes/CRI**, **User Customizations**, **Disk Materialization**, **Verification**, and **Cloud Publishing** into cleanly decoupled, independently cacheable Go packages and BuildKit LLB stages.
- Support the three dominant modern Linux node paradigms out of the box:
  1. **Traditional Linux rootfs** (Ubuntu 24.04 LTS)
  2. **Bootable Containers** (`bootc` — Fedora / CentOS Stream)
  3. **Immutable OS + System Extensions** (Flatcar + `systemd-sysext`)
- Run Linux builds **offline and rootless** (requiring only a BuildKit daemon or Docker Engine — no host `sudo`, `losetup`, or cloud builder VMs).
- Provide a strict, versioned declarative spec (`imagebuilder.x-k8s.io/v1alpha1`) with bounded extension hooks for user-owned customizations.
- Define a first-class pluggable `OSBuilder` boundary so **Windows Server** support can be added without redesigning the CLI, Spec, Verifier, or Cloud Publishers.
- Deliver fast static inspect tests and automated QEMU/OVMF smoke-boot verification.

### Non-Goals

- Achieving 1:1 flag compatibility with every legacy Ansible variable in `images/capi/ansible`.
- Implementing a full Windows Server builder in Phase 1 (the interface and design are defined here; implementation is Phase 2).
- Replacing Cluster API bootstrap providers (`CABPK`, Ignition, Talos, etc.) or managing day-2 cluster orchestration.
- Immediately removing the legacy Packer/Ansible pipeline before v2 reaches parity for each OS/provider pair.

---

## Proposal

### High-Level Architecture

`image-builder` v2 is a single Go binary (`sigs.k8s.io/image-builder-v2`) implementing a 5-stage pipeline:

```mermaid
flowchart TB
    Spec["ImageBuildSpec (v1alpha1 YAML)"] --> K8S["Stage 1: Shared K8s/CRI Layer (BuildKit LLB)"]
    K8S --> OS["Stage 2: Pluggable OSBuilder (ubuntu | bootc | flatcar | windows)"]
    OS --> MAT["Stage 3: Offline Materializer (GPT/ext4 | bootc-image-builder | sysext/debugfs)"]
    MAT --> VER["Stage 4: Verifier (Static Inspect + QEMU/OVMF Boot Test)"]
    VER --> PUB["Stage 5: Pluggable Publisher (local | oci | aws-ami | azure-sig | gcp | vsphere)"]
```

Key properties:
- **Build once, publish anywhere:** The OS + Kubernetes rootfs is assembled once and cached in BuildKit/OCI; cloud-specific outputs fan out from the same immutable artifact.
- **Zero host distro coupling:** Filesystem creation tools (`mke2fs -d`, `mkfs.vfat`, `mtools`, `mksquashfs`, `debugfs`, `grub-mkimage`) run inside pinned BuildKit helper containers rather than relying on host OS packages.
- **Zero-config BuildKit connectivity:** Connects to `BUILDKIT_HOST` (`unix://`, `tcp://`, `docker-container://`) in Kubernetes/Prow CI, or automatically dials Docker Engine's embedded BuildKit daemon (`/grpc` hijack) for local developer workflows.

---

### Declarative Specification (`v1alpha1`)

All builds are driven by a typed, Kubernetes-style YAML specification (`apiVersion: imagebuilder.x-k8s.io/v1alpha1`, `kind: ImageBuildSpec`):

```yaml
apiVersion: imagebuilder.x-k8s.io/v1alpha1
kind: ImageBuildSpec
metadata:
  name: capi-ubuntu-2404-v1-32-2
spec:
  os:
    family: ubuntu        # ubuntu | bootc | flatcar | windows (future)
    version: "24.04"      # e.g. "24.04", "centos-stream9", "stable"
    arch: amd64           # amd64 | arm64
    bootMode: uefi        # uefi (default) | hybrid (future)
    params:
      kernelFlavor: virtual
  runtime:
    type: containerd
    version: "2.4.3"
    runcVersion: "1.6.0"
    crictlVersion: "1.37.0"
    cniPluginsVersion: "1.10.0"
  kubernetes:
    version: "v1.37.4"
    prepullImages: false
  customizations:
    - type: file
      path: /etc/sysctl.d/99-custom.conf
      content: |
        fs.inotify.max_user_watches = 524288
  outputs:
    - type: qcow2
      target: ./out/ubuntu-2404-v1.37.4.qcow2
    - type: aws-ami
      target: us-east-1
      config:
        imageName: capi-ubuntu-2404-v1.37.4
```

---

### Shared Kubernetes & Runtime Layer (BuildKit LLB)

`pkg/layers/kubernetes` constructs a BuildKit LLB graph that fetches, SHA256-verifies, and arranges all Kubernetes and CRI components from official upstream release endpoints:
- `kubelet`, `kubeadm`, `kubectl` (`https://dl.k8s.io/release/<version>/bin/linux/<arch>/`)
- `containerd`, `runc`, `crictl`, `cni-plugins`
- Canonical CAPI unit files & configs:
  - `/usr/lib/systemd/system/kubelet.service`
  - `/usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf`
  - `/usr/lib/systemd/system/containerd.service`
  - `/etc/containerd/config.toml` (`SystemdCgroup = true`)
  - `/etc/sysctl.d/99-kubernetes-cri.conf`
  - `/etc/modules-load.d/k8s.conf`

Because `llb.HTTP` and `llb.Copy` steps are content-addressed in BuildKit:
- Changing `kubernetes.version` invalidates **only** the Kubernetes binary fetch/copy nodes (~50–100 MB), keeping the entire Base OS (`apt`/`dnf`) layer 100% cached.
- The layer is emitted in two layout projections:
  - **Rootfs overlay** (`/usr/bin`, `/usr/lib/systemd/system`, `/etc/...`) for Ubuntu and `bootc`.
  - **`/usr`-only `sysext` tree** (with `/usr/lib/extension-release.d/extension-release.kubernetes`) for Flatcar.

---

### OS Model Strategies (Linux Phase 1)

Community feedback on [#1633](https://github.com/kubernetes-sigs/image-builder/issues/1633) highlighted that different Linux distributions have fundamentally different root filesystem and boot semantics. Rather than forcing every OS into one lowest-common-denominator chroot, `image-builder` v2 defines a pluggable `OSBuilder` interface with three Linux strategies:

#### 1. Traditional Rootfs Disks (`ubuntu`, Debian, RPM)
- Starts from an official pinned OCI base image (`ubuntu:24.04`).
- Installs the Linux kernel (`linux-image-virtual` or cloud-optimized kernel), `systemd-sysv`, `cloud-init`, `openssh-server`, `grub-efi-<arch>-bin`, `conntrack`, `ebtables`, `socat`, `ethtool`, `chrony`, `dbus`.
- Merges the shared Kubernetes LLB layer and user customizations via `llb.Merge`.
- Enables required systemd services (`containerd`, `kubelet`, `cloud-init`, `ssh`), configures `/etc/fstab` (`PARTLABEL=root` + `PARTLABEL=ESP`), and runs deterministic sysprep (truncating `/etc/machine-id`, removing SSH host keys and package caches).
- Hands the rootfs to Stage 3 (`pkg/disk`) for rootless GPT/ESP/ext4 disk assembly.

#### 2. Bootable Containers (`bootc` — Fedora / CentOS Stream / RHEL)
- Starts from an upstream `bootc` base image (`quay.io/centos-bootc/centos-bootc:stream9` or `quay.io/fedora/fedora-bootc:41`), which already carries a bootable kernel, initramfs, `ostree`/`composefs`, and bootloader metadata.
- Installs minimal CAPI host dependencies (`cloud-init`, `conntrack-tools`, `socat`, `ethtool`, `ebtables-nft`) with BuildKit cache mounts.
- Merges the shared Kubernetes LLB layer into `/usr/bin`, `/usr/lib/systemd/system`, and `/etc` (adding a systemd preset enabling `containerd` and `kubelet`).
- Runs `bootc container lint` inside BuildKit to verify bootable-container compliance at build time.
- Outputs:
  - **`type: oci`:** Directly exports/pushes a bootable OCI image consumable by `bootc upgrade` / `bootc switch`.
  - **`type: raw` / `qcow2` / `aws-ami`:** Materializes an offline disk image from the built OCI image using `quay.io/centos-bootc/bootc-image-builder` (or `bootc install to-disk`).

#### 3. Immutable A/B + `systemd-sysext` (`flatcar`)
- Leverages Flatcar's immutable `/usr` design and `systemd-sysext` mechanism (as recommended by the Flatcar maintainers in [#1633](https://github.com/kubernetes-sigs/image-builder/issues/1633)).
- Packages the shared Kubernetes layer into a SquashFS `.raw` system extension inside BuildKit (`mksquashfs -all-root -no-xattrs -comp zstd`), including `/usr/lib/extension-release.d/extension-release.kubernetes` (`ID=_any`).
- Supports two outputs:
  1. **Standalone `sysext` (`type: sysext` / `oci`):** Emits `kubernetes-<ver>-<arch>.raw` for provisioning-time attachment onto stock Flatcar vendor images via Ignition/Butane (with optional `systemd-sysupdate` in-place upgrades).
  2. **Pre-baked Flatcar Disk (`type: raw` / `qcow2` / `aws-ami`):** Downloads a stock Flatcar vendor image (`qemu_uefi`, `ami`, etc.) and injects `kubernetes-<ver>.raw` into `/opt/extensions/kubernetes/` + `/etc/extensions/kubernetes.raw` symlink inside the root/OEM ext4 partition offline via containerized `debugfs -w` — eliminating `sudo losetup` and VM boots.
- *Future extension:* As Ubuntu (≥ 24.10) and Fedora (≥ 41) ship `systemd` ≥ 256 with `systemd-sysext --mutable=auto`, the same `sysext` builder can also target mutable Linux distros.

---

### Future Windows Strategy

Windows Server cannot be assembled from a Linux rootfs tarball into an ext4 disk. Rather than forcing Windows into a Linux abstraction — or keeping all of Linux stuck on Packer 1.9.5 because of Windows — `image-builder` v2 isolates OS assembly behind the `OSBuilder` interface:

```go
type OSBuilder interface {
    Family() string
    Validate(spec *v1alpha1.ImageBuildSpec) error
    Build(ctx context.Context, deps BuildDeps, spec *v1alpha1.ImageBuildSpec) (*BuildResult, error)
}
```

In Phase 1, `pkg/osbuilder/windows` already implements a **zero-Packer cloud-builder recipe renderer** (`type: recipe`, see `examples/windows-2022-aws.yaml`) consuming the exact same `ImageBuildSpec` (`kubernetes.version`, `runtime.version`, `os.version`, `os.arch`) and rendering ready-to-submit:
- **`ec2-image-builder-component.yaml`** — AWS EC2 Image Builder v1.0 PowerShell component installing `containerd`, `kubeadm`/`kubelet`/`kubectl`, and running `Sysprep`.
- **`ec2-image-builder-recipe.json`** — AWS EC2 Image Builder recipe targeting Windows Server 2019/2022/2025 base AMIs.
- **`azure-image-builder-template.json`** — Azure Image Builder (`Microsoft.VirtualMachineImages/imageTemplates`) ARM template publishing to Azure Compute Gallery (SIG).
- **`sbom.spdx.json`** — Standard SPDX 2.3 SBOM recording Windows Kubernetes/CRI package PURLs.

In Phase 2, `pkg/osbuilder/windows` expands to live execution behind the same `OSBuilder` contract without altering `ImageBuildSpec`, CLI verbs, verification contracts, or cloud publishers:
1. **Cloud-Native Windows Driver (Recommended for Azure & AWS):**
   - **Azure:** Submits the rendered Azure Image Builder (`Microsoft.VirtualMachineImages/imageTemplates`) template directly into Azure Compute Gallery (SIG), covering Windows Server 2019/2022/2025 Gen2 & CVM.
   - **AWS:** Submits the rendered AWS EC2 Image Builder component/recipe/pipeline via AWS SDK v2 to produce Windows AMIs.
   - Eliminates Packer completely while staying 100% Apache-2.0 / native cloud SDK.
2. **Local / vSphere OVA Windows Driver:**
   - Containerized QEMU/KVM + `virtio-win` + automated `autounattend.xml` + WinRM/OpenSSH Go provisioner (replacing Ansible WinRM + Packer `vsphere-iso`/`qemu` with a compact Go step executing the exact CAPI Windows setup scripts & `sysprep`).
3. **Shared Lifecycle:** The Windows backend consumes the same `kubernetes.version`, `runtime.version`, and `outputs[]` fields from `ImageBuildSpec` and emits standardized inspect reports and SBOM metadata.

---

### Rootless Offline Disk Materialization

To solve the key question raised in [#1633](https://github.com/kubernetes-sigs/image-builder/issues/1633) (*"How do we reliably convert an OCI rootfs to a bootable VM disk image without Packer or host root?"*):

1. **Filesystem images created unprivileged inside BuildKit:**
   - **ESP (FAT32, 128 MiB):** Created with `mkfs.vfat` and populated via `mtools` (`mmd`, `mcopy`) with a standalone GRUB EFI binary (`grub-mkimage` → `/EFI/BOOT/BOOTX64.EFI` or `BOOTAA64.EFI`) and `grub.cfg` resolving the root partition by `PARTLABEL=root` (`search --no-floppy --set=root --label root`).
   - **Rootfs (ext4):** Created directly from the assembled rootfs directory using `mke2fs -t ext4 -d /rootfs -L root root.ext4` — **zero `mount`, zero `losetup`, zero `CAP_SYS_ADMIN`**.
2. **GPT Disk Assembly in Pure Go:**
   - `pkg/disk` allocates `disk.raw`, writes aligned GPT partition entries (Partition 1: EFI System Partition `C12A7328-...`, Partition 2: Linux Filesystem `0FC63DAF-...` labeled `root`) using `go-diskfs`, and copies `esp.img` and `root.ext4` directly into their exact sector offsets.
3. **Format Conversion:**
   - Converts `disk.raw` to `qcow2`, fixed `vhd` (1 MiB aligned for Azure), `vmdk`/OVA, or `disk.raw.tar.gz` (GCP) via `qemu-img` (local or containerized).
4. **Boot Mode Support (Nitro UEFI + Non-Nitro Legacy BIOS):**
   - Supports both **`uefi`** (GPT + FAT32 ESP + ext4 `root`) and **`hybrid`** (GPT + 1 MiB BIOS Boot Partition `EF02` + FAT32 ESP + ext4 `root`, with pure-Go GRUB2 `i386-pc` `boot.img`/`core.img` LBA patching — **zero `losetup`, zero `sudo`**).
   - `bootMode: hybrid` registers AWS AMIs with `BootMode: uefi-preferred`, `EnaSupport: true`, and `SriovNetSupport: "simple"`, enabling a single AMI to boot natively via UEFI on AWS Nitro (`t3`/`m5`/`c5`/`m6i`) and via Legacy BIOS on AWS Non-Nitro Xen HVM (`t2`/`m4`/`c4`/`r4`).

---

### Host System Requirements

A core question from [#1633](https://github.com/kubernetes-sigs/image-builder/issues/1633) is what prerequisites a developer laptop or CI runner (Prow / GitHub Actions) needs to run `image-builder` v2:

| Workflow | Required Host Dependencies | Host `root` / `sudo` / `losetup`? | Notes |
| :--- | :--- | :--- | :--- |
| **Linux Builds (`ubuntu`, `flatcar` sysext/baked, `bootc` OCI)** | Docker Engine (with embedded BuildKit) **or** standalone `buildkitd` (`BUILDKIT_HOST`) | **No** (100% rootless) | All filesystem tools (`mke2fs -d`, `mkfs.vfat`, `mtools`, `mksquashfs`, `debugfs`, `grub-mkimage`) run inside BuildKit containers. `qemu-img` is optional on the host (`pkg/disk` automatically falls back to a containerized `qemu-img` if absent). |
| **`bootc` Disk Conversion (`centos-bootc-qemu.yaml`)** | Docker Engine (`--privileged` container with `/dev` mount for `bootc install to-disk --via-loopback`) | Container-scoped only (no host Podman or host `losetup` scripts) | `bootc` OCI output (`centos-bootc-oci.yaml`) stays 100% rootless. |
| **Windows Cloud Recipe Rendering (`windows-2022-aws.yaml`)** | None (single static Go binary) | **No** | Renders AWS EC2 Image Builder YAML/JSON + Azure Image Builder ARM JSON + SPDX SBOM locally without Docker or Packer. |
| **Static Inspection (`image-builder inspect`)** | Docker Engine (for containerized `mtools`/`debugfs`/`unsquashfs`) | **No** | Runs on standard GitHub Actions `ubuntu-latest` and Prow pods without KVM. |
| **Local VM & 2-Node Cluster Tests (`verify-boot`, `verify-cluster`)** | `qemu-system-x86_64` + EDK2/OVMF UEFI firmware (`/dev/kvm` optional, strongly recommended for speed) | **No** (user-mode SLIRP + UDP/stream socket networking) | Runs fully rootless without TAP devices or `virbr0`. |

---

### Pluggable Cloud Publishers (Zero Builder VMs)

Each cloud provider owns an isolated Go package under `pkg/publisher/<provider>` implementing:

```go
type Publisher interface {
    Type() string
    Publish(ctx context.Context, artifact *osbuilder.BuildResult, output v1alpha1.OutputSpec) (*PublishResult, error)
}
```

| Publisher | Status | Zero-VM Upload Mechanism |
| :--- | :--- | :--- |
| `local` (`raw`, `qcow2`, `sysext`) | Phase 1 POC | Writes artifact + SHA256 checksum + manifest JSON locally |
| `oci` (`bootc` / ORAS) | Phase 1 POC | Pushes OCI image or `sysext` artifact + SBOM to OCI registry |
| `aws-ami` | Phase 1 POC | AWS EBS Direct APIs (`StartSnapshot` → concurrent sparse-aware `PutSnapshotBlock` → `CompleteSnapshot`) + `ec2:RegisterImage` |
| `azure-sig` | RFC / Phase 2 | Direct fixed-VHD Page Blob upload via Managed Disk `GrantAccess(Write)` → Azure Compute Gallery Image Version |
| `gcp-image` | RFC / Phase 2 | Upload `disk.raw.tar.gz` to GCS → `compute.Images.Insert` |
| `vsphere-ova` | RFC / Phase 2 | Convert to streamOptimized VMDK, package OVF/OVA manifest, optional upload via `govmomi` |

---

### Bounded User Customizations

To address maintainer concern about unbounded Ansible complexity while preserving extensibility, `spec.customizations[]` exposes three strictly typed, auditable hooks:
1. **`type: oci`** — Merge a user-built OCI image overlay on top of the OS+K8s rootfs (users can build arbitrary enterprise customizations with standard `Dockerfile`/`Containerfile` workflows outside `image-builder`!).
2. **`type: file`** — Inject static config files (e.g., corporate CA certificates, custom `sysctl.d`, containerd registry mirrors).
3. **`type: packages`** — Append a bounded list of distro packages (`apt`/`dnf`) for traditional/bootc OSes.

---

### Supply Chain Security & Provenance

- Every external download (`kubelet`, `kubeadm`, `kubectl`, `containerd`, `runc`, `crictl`, `cni-plugins`) is verified against SHA256 checksums inside BuildKit.
- Base OCI images support digest pinning (`ubuntu:24.04@sha256:...`).
- BuildKit natively generates **SPDX SBOMs** and **SLSA provenance** attestations attached to OCI outputs and emitted alongside disk images as `<artifact>.manifest.json`.

---

### Verification: Offline Inspect & QEMU Boot Tests

Directly addressing [#1605](https://github.com/kubernetes-sigs/image-builder/issues/1605):

1. **Offline Inspect (`image-builder inspect`):** Runs in seconds without booting a VM. Inspects rootfs/OCI/SquashFS/disk artifacts to assert:
   - Required binaries present & executable with expected versions (`kubelet`, `kubeadm`, `kubectl`, `containerd`, `crictl`).
   - CAPI configs (`containerd/config.toml` with `SystemdCgroup = true`, `kubelet.service`, `99-kubernetes-cri.conf`, `k8s.conf`).
   - Sysprep hygiene (`/etc/machine-id` empty or absent, zero `/etc/ssh/ssh_host_*_key` files).
   - OS-specific invariants (`containers.bootc=1` + `bootc container lint` for `bootc`; `extension-release.kubernetes` for Flatcar `sysext`; valid GPT + ESP + GRUB EFI for Ubuntu).
2. **QEMU/OVMF Smoke Boot (`image-builder verify-boot`):** Launches `qemu-system-x86_64` headless with OVMF UEFI firmware and a generated NoCloud `cloud-init` seed ISO (or Flatcar Ignition config), captures serial console output, and verifies clean boot, `containerd` active, and `kubeadm`/`kubelet` execution.

---

## Modular Maintainer Ownership

The repository layout enables fine-grained `OWNERS` files so contributors can own specific OSes or cloud publishers without needing expertise across the entire matrix:

```text
pkg/
  api/v1alpha1/          # Core API schema (core maintainers)
  buildkit/              # BuildKit client & LLB helpers (core maintainers)
  layers/kubernetes/     # Shared K8s/CRI layer (SIG Cluster Lifecycle)
  disk/                  # Offline GPT/ext4/qcow2 materializer
  osbuilder/
    ubuntu/              # Ubuntu/Debian OWNERS
    bootc/               # Fedora/CentOS/RHEL bootc OWNERS
    flatcar/             # Flatcar OWNERS
    windows/             # SIG Windows OWNERS (Phase 2)
  publisher/
    local/
    oci/
    aws/                 # CAPA / AWS OWNERS
    azure/               # CAPZ / Azure OWNERS (Phase 2)
    gcp/                 # CAPG / GCP OWNERS (Phase 2)
    vsphere/             # CAPV / vSphere OWNERS (Phase 2)
  verify/                # Inspect & QEMU boot test harness
```

---

## Coexistence & Migration Plan

1. **Phase 0 (This RFC + Prototype):** Validate BuildKit LLB + rootless disk creation + AWS EBS Direct APIs across Ubuntu 24.04, CentOS/Fedora `bootc`, and Flatcar `sysext`.
2. **Phase 1 (Experimental `v2/` in `kubernetes-sigs/image-builder`):** Merge v2 alongside existing `images/capi` Packer/Ansible pipelines with Prow presubmit unit + inspect + QEMU boot jobs.
3. **Phase 2 (Provider Parity & Windows Backend):** Add Azure SIG, GCP, vSphere OVA, OpenStack publishers and plug in the `windows` `OSBuilder` (Azure Image Builder / EC2 Image Builder / local QEMU-WinRM).
4. **Phase 3 (Default Switch & Packer Deprecation):** Promote v2 to default for Linux CAPI releases; freeze legacy Packer 1.9.5 templates for security-only fixes before eventual retirement.

---

## Alternatives Considered

| Alternative | Strengths | Why Not Chosen as Sole Backend | How It Relates to This Proposal |
| :--- | :--- | :--- | :--- |
| **Stay on Packer 1.9.5 + Ansible** | Mature multi-cloud & Windows matrix; familiar to existing maintainers. | Frozen on MPL-2.0 `1.9.5` due to BUSL ([#1246](https://github.com/kubernetes-sigs/image-builder/issues/1246)); slow VM-per-build loop; tightly coupled OS/K8s; unbounded Ansible sprawl. | Kept in coexistence mode until v2 reaches parity per OS/provider. |
| **`bootc` + `bootc-image-builder` (`osbuild`) only** | Standard `Containerfile` UX; atomic day-2 `bootc upgrade` & rollbacks; `osbuild` handles multi-cloud disk export & SELinux cleanly. | Forces an immutable `ostree`/`composefs` runtime model (not a drop-in traditional mutable Ubuntu/RHEL AMI); `bootc-image-builder` remains primarily RPM/Fedora/RHEL-centric; no Windows. | Supported as a **first-class `OSBuilder`** (`bootc`) for Fedora/CentOS/RHEL! |
| **Stock Vendor OS + `systemd-sysext` (`sysext-bakery`) only** | Decouples OS CVEs from Kubernetes upgrades; tiny ~100 MiB artifacts; avoids maintaining monolithic multi-cloud OS images. | Does not satisfy air-gapped or pre-baked compliance workflows without an offline bake step; mutable `/usr` sysext requires `systemd >= 256` (Ubuntu 24.04 LTS ships `systemd 255`); no Windows. | Supported as a **first-class `OSBuilder`** (`flatcar`, standalone & offline-baked) and extensible to `systemd >= 256` distros! |
| **`mkosi` + `systemd-repart` + Go Publishers** | Purpose-built for OS images (bootloaders, UKIs, `dm-verity`, Secure Boot, `sysext`); multi-distro (`apt`/`dnf`/`zypper`/`pacman`); zero BuildKit daemon required. | Python / LGPL-2.1+ CLI with a fast-moving config format; no OCI registry layer caching across Kubernetes patch bumps; still requires separate cloud publishers; no Windows. | Viable alternative Linux disk-building backend behind the `OSBuilder` interface if desired. |
| **OpenStack `diskimage-builder` (DIB)** | Apache-2.0, zero builder VMs, battle-tested Linux partitioning (`block-device-*`, UEFI/LVM/XFS), composable element hooks, and proven adoption in OpenStack/Metal3/Sylva CAPI pipelines. | Requires host `sudo`/root + `/dev/loop*` (`local_loop` + `chroot`); Python + Bash element scripts & untyped `DIB_*` env vars risk trading Ansible sprawl for Bash sprawl; no OCI registry layer caching across K8s patch bumps; no native `bootc`/`sysext`/Windows or cloud publishers. | Could plug in as an optional `OSBuilder` driver behind `pkg/osbuilder` for OpenStack/Metal3/Sylva teams reusing existing DIB elements. |
| **Dagger (BuildKit-as-Code) / Earthly** | Uses BuildKit underneath with cleaner SDK/DSL ergonomics than raw `moby/buildkit/client/llb`, keeping OCI layer caching and cross-arch support. | Introduces a heavier third-party runtime/CLI dependency that CNCF/Kubernetes SIG projects are cautious about mandating over plain Go + upstream `moby/buildkit`. | Shares the same underlying BuildKit execution model; direct Go + `moby/buildkit` keeps dependencies minimal and Apache-2.0 aligned. |
| **`KIWI NG` (openSUSE) / `osbuild` Blueprints** | Decades of offline Linux appliance edge-case handling (bootloaders, partitioning, SELinux) with native `ami`/`vhd`/`gce`/`ova`/`qcow2`/`iso` output. | XML/Python (`kiwi-ng`) or RPM-heavy (`osbuild`) ergonomics fit less naturally in a Go-centric Kubernetes SIG; weaker incremental caching for Kubernetes patch bumps; no Windows. | Could plug in as an optional `OSBuilder` driver for SUSE/enterprise RPM distributions. |
| **Declarative Builders (`apko`+`melange`, `Nix`, `Kairos AuroraBoot`)** | Strongest bit-for-bit reproducibility (`apko` emits SPDX natively in seconds; `AuroraBoot` converts OCI images into bootable cloud/edge disks). | Ties users to Wolfi/Alpine (`apko`), NixOS (`Nix`), or an opinionated immutable OS (`Kairos`/`Talos`) rather than mainstream enterprise Ubuntu/RHEL/Rocky CAPI node images. | Complementary for users adopting purpose-built immutable Kubernetes OSes rather than general-purpose CAPI distros. |
| **Cloud-Native Managed Builders (AWS EC2 IB / Azure IB / GCP Daisy)** | **Only alternative that natively supports Windows Server without Packer**; native cloud IAM and compliance boundaries. | Slow (still boots cloud VMs), requires live cloud credentials/quotas, and cannot run offline/locally for QEMU, vSphere, or air-gapped builds. | Recommended specifically as the cloud driver inside the **Phase 2 Windows `OSBuilder`**. |

Because the architecture isolates OS assembly behind the pluggable `OSBuilder` interface (`pkg/osbuilder`), these approaches are not mutually exclusive: `bootc` and `systemd-sysext` are already first-class `OSBuilder` backends in the prototype, `mkosi`, `diskimage-builder`, or `kiwi-ng` could be added behind the exact same `ImageBuildSpec` and `Publisher` contracts, and cloud-native builders serve as the planned Windows backend.

---

## Implementation History & Roadmap

- **2024-11:** Issue [#1633](https://github.com/kubernetes-sigs/image-builder/issues/1633) opened proposing Go + BuildKit backend; community feedback captured on `bootc`, `sysext`, `mkosi`, testability, and modular ownership.
- **2026-12:** Initial CAEP-style RFC drafted and validated via standalone prototype (`sigs.k8s.io/image-builder-v2`) targeting Kubernetes **`v1.37.4`**, `containerd 2.4.3` (`version = 3` config), `runc 1.6.0`, `crictl 1.37.0`, and `cni-plugins 1.10.0`.

---

## Empirical Prototype Results & Benchmarks

All results below were measured live on a standard Linux `amd64` workstation (Docker `29.9.3` / BuildKit `v0.34.2`, QEMU/KVM + EDK2 UEFI, **zero Packer, zero Ansible, zero Podman, zero `sudo` on host**):

| Target / Scenario | Build Time | Artifact(s) & Size | Offline `inspect` | Live QEMU / Cluster Verification |
| :--- | :--- | :--- | :--- | :--- |
| **Flatcar `amd64` `sysext`** (`flatcar-sysext-qemu.yaml`) | `5.3s` | `flatcar-kubernetes-v1.37.4.raw` (114 MiB) + SPDX-2.3 | **8/8 PASS** | Verified via baked disk below |
| **Flatcar `arm64` cross-build on `amd64`** (`flatcar-sysext-arm64.yaml`) | `24.1s` (zero binfmt!) | `flatcar-kubernetes-v1.37.4-arm64.raw` + SPDX-2.3 | **11/11 PASS** (`ARCHITECTURE=arm64`, ELF `ARM aarch64`) | Native host-arch helper + `arm64` binaries |
| **Flatcar offline-baked `qcow2`** (`flatcar-baked-qemu.yaml`) | `1m44s` (incl. vendor DL) | `flatcar-v1.37.4.qcow2` + SPDX-2.3 | Verified | **PASS** (`verify-boot --os flatcar`, Ignition + `systemd-sysext` live merge: `containerd=active`, `kubeadm=v1.37.4`, `kubelet=v1.37.4`) |
| **Ubuntu 24.04 UEFI `qcow2`** (`ubuntu-2404-qemu.yaml`) | `26.1s` (`13.4s` cached) | `ubuntu-2404-v1.37.4.qcow2` (828 MiB) + SPDX-2.3 (221 pkgs) | **22/22 PASS** (incl. EC2 Nitro + Non-Nitro drivers) | **PASS** (`verify-boot --os ubuntu`, `4.34s` boot + interactive SSH) |
| **Ubuntu 24.04 Hybrid UEFI+BIOS `qcow2`** (`ubuntu-2404-hybrid-qemu.yaml`) | `33.9s` | `ubuntu-2404-hybrid-v1.37.4.qcow2` (BIOS `EF02` + ESP + `root`, pure-Go GRUB MBR patch) + SPDX-2.3 | **24/24 PASS** (`BIOS` + MBR + `ena`/`nvme`/`xen-blkfront`/`xen-netfront`/`ixgbevf`) | **PASS on BOTH `--firmware uefi` (Nitro) AND `--firmware bios` (Non-Nitro SeaBIOS, `5.85s`)** |
| **Ubuntu 24.04 Multi-Cloud Fan-Out** (`ubuntu-2404-multicloud.yaml`) | Single rootfs build | `qcow2` (828 MiB), Azure `vhd` (4.0 GiB), vSphere `ova` (341 MiB), GCP `tar.gz` (369 MiB) + 4× SPDX-2.3 | **22/22 PASS** | Proves "build rootfs once, emit every cloud format" |
| **Ubuntu 24.04 Air-Gap (`prepullImages: true`)** (`ubuntu-2404-airgap-qemu.yaml`) | `30.2s` | `ubuntu-2404-airgap-v1.37.4.qcow2` + 7 pre-pulled `v1.37.4` OCI images (141.4 MiB) + SPDX-2.3 (228 pkgs) | **24/24 PASS** | **PASS** (7 `registry.k8s.io/*` images verified in `containerd` *before* `kubeadm init`) |
| **Ubuntu 24.04 Customizations** (`ubuntu-2404-oci-custom.yaml`) | `38.2s` | `ubuntu-2404-custom-v1.37.4.qcow2` (`type: oci` + `packages` + `file`) + SPDX-2.3 (224 pkgs) | **22/22 PASS** | Proves bounded user extensibility |
| **CentOS Stream 9 `bootc` OCI** (`centos-bootc-oci.yaml`) | `47.4s` | `centos-bootc-v1.37.4.oci.tar` (1.5 GiB) + SPDX-2.3 (493 pkgs) | **18/18 PASS** + `bootc container lint` | Verified via `bootc` disk below |
| **CentOS Stream 9 `bootc` `qcow2`** (`centos-bootc-qemu.yaml`) | `1m52s` | `centos-bootc-v1.37.4.qcow2` (via `bootc install to-disk --source-imgref oci:...`) + SPDX-2.3 | `bootc container lint` PASS | **PASS** (`verify-boot --os bootc`, live CentOS Stream 9 UEFI boot: `containerd=active`, `kubeadm=v1.37.4`, `kubelet=v1.37.4`) |
| **Windows Server 2022 Cloud Recipes** (`windows-2022-aws.yaml`) | `10ms` (Docker-less) | `ec2-image-builder-component.yaml`, `ec2-image-builder-recipe.json`, `azure-image-builder-template.json` + SPDX-2.3 | Unit-tested | Zero-Packer cloud-native recipe rendering from shared `v1alpha1` spec |
| **2-Node `v1.37.4` Cluster Acceptance Test** (`make test-acceptance`) | **`67.2s`** end-to-end | Rootless dual-NIC QEMU (`cp-1` + `worker-1`), generated ed25519 SSH keypair + host `kubeconfig` | `k8s.io/client-go v0.37.4` | **PASS** (`cp-1` + `worker-1` Ready `v1.37.4`, Flannel `host-gw`, CoreDNS Ready, `worker-1` smoke Pod DNS → `10.96.0.1`) |
