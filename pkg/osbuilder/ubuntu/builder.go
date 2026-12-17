package ubuntu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/buildkit/client/llb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/disk"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

const fstabContent = `LABEL=root / ext4 defaults,discard 0 1
LABEL=ESP /boot/efi vfat umask=0077 0 1
`

const cloudInitConfig = `datasource_list: [ NoCloud, Ec2, Azure, GCE, OpenStack, ConfigDrive, None ]
preserve_hostname: false
manage_etc_hosts: true
`

// Builder builds traditional mutable Ubuntu rootfs images via BuildKit LLB and materializes
// rootless UEFI GPT raw disks.
type Builder struct{}

func New() *Builder { return &Builder{} }

func (b *Builder) Family() string { return v1alpha1.OSFamilyUbuntu }

func (b *Builder) Validate(spec *v1alpha1.ImageBuildSpec) error {
	switch spec.Spec.OS.Version {
	case "24.04", "22.04":
	default:
		return fmt.Errorf("unsupported ubuntu version %q (supported: 24.04, 22.04)", spec.Spec.OS.Version)
	}
	return nil
}

// BuildRootfsState constructs the BuildKit LLB graph for the complete Ubuntu + Kubernetes rootfs.
// Exported for unit testing and inspection of LLB caching boundaries.
func (b *Builder) BuildRootfsState(spec *v1alpha1.ImageBuildSpec, k8sLayers kubernetes.LayerBundle) (llb.State, error) {
	arch := spec.Spec.OS.Arch
	plat := ocispecs.Platform{OS: "linux", Architecture: arch}

	baseRef := spec.Spec.OS.BaseRef
	if baseRef == "" {
		baseRef = fmt.Sprintf("docker.io/library/ubuntu:%s", spec.Spec.OS.Version)
	}
	kernelFlavor := spec.Spec.OS.Params["kernelFlavor"]
	if kernelFlavor == "" {
		kernelFlavor = "virtual"
	}

	pkgs := []string{
		"systemd-sysv",
		"systemd-resolved",
		"udev",
		"dbus",
		"sudo",
		"cloud-init",
		"cloud-guest-utils",
		"openssh-server",
		"ca-certificates",
		"conntrack",
		"ebtables",
		"iptables",
		"socat",
		"ethtool",
		"chrony",
		"kmod",
		"iproute2",
		"iputils-ping",
		"netplan.io",
		"initramfs-tools",
		"linux-image-" + kernelFlavor,
	}
	for _, c := range spec.Spec.Customizations {
		if c.Type == v1alpha1.CustomizationPackages {
			pkgs = append(pkgs, c.Packages...)
		}
	}

	// Stage A: Base OS packages + kernel (cached independently of Kubernetes version!).
	installScript := fmt.Sprintf(`set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends %s
rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*.deb

# Ensure /boot/vmlinuz and /boot/initrd.img symlinks exist for UEFI GRUB boot
KVER=$(ls /lib/modules | sort -V | tail -n 1)
if [ ! -e "/boot/initrd.img-${KVER}" ]; then
  update-initramfs -c -k "${KVER}"
fi
ln -sf "vmlinuz-${KVER}" /boot/vmlinuz
ln -sf "initrd.img-${KVER}" /boot/initrd.img

# Allow services to start normally on real VM boot (remove container policy-rc.d)
rm -f /usr/sbin/policy-rc.d
mkdir -p /boot/efi /var/lib/image-builder
dpkg-query -W -f='${Package}\t${Version}\n' > /var/lib/image-builder/os-packages.txt
`, strings.Join(pkgs, " "))

	osState := llb.Image(baseRef, llb.Platform(plat), llb.WithCustomName("ubuntu-base: "+baseRef)).
		Run(
			llb.Args([]string{"/bin/bash", "-c", installScript}),
			llb.WithCustomName(fmt.Sprintf("ubuntu-os: install kernel (%s), systemd, cloud-init, prerequisites", kernelFlavor)),
		).Root()

	// Stage B: Merge independent Runtime + Kubernetes + CAPI config layers.
	combined := llb.Merge(
		[]llb.State{osState, k8sLayers.MergedRootfsOverlay()},
		llb.WithCustomName(fmt.Sprintf("ubuntu-merge: overlay kubernetes %s + containerd %s", spec.Spec.Kubernetes.Version, spec.Spec.Runtime.Version)),
	)

	// Stage C: Apply bounded user customizations (file & OCI overlays).
	combined, err := kubernetes.ApplyCustomizations(combined, spec)
	if err != nil {
		return llb.State{}, err
	}

	// Stage D: Enable systemd services, write fstab & cloud-init config, and sysprep.
	sysprepScript := `set -euo pipefail
mkdir -p /etc/systemd/system/multi-user.target.wants /etc/cloud/cloud.cfg.d /etc/ssh

ln -sf /usr/lib/systemd/system/containerd.service /etc/systemd/system/multi-user.target.wants/containerd.service
ln -sf /usr/lib/systemd/system/kubelet.service /etc/systemd/system/multi-user.target.wants/kubelet.service
if [ -e /usr/lib/systemd/system/ssh.service ]; then
  ln -sf /usr/lib/systemd/system/ssh.service /etc/systemd/system/multi-user.target.wants/ssh.service
fi
if [ -e /usr/lib/systemd/system/systemd-resolved.service ]; then
  ln -sf /usr/lib/systemd/system/systemd-resolved.service /etc/systemd/system/multi-user.target.wants/systemd-resolved.service
fi
if [ -e /usr/lib/systemd/system/systemd-networkd.service ]; then
  ln -sf /usr/lib/systemd/system/systemd-networkd.service /etc/systemd/system/multi-user.target.wants/systemd-networkd.service
fi
if [ -e /usr/lib/systemd/system/serial-getty@.service ]; then
  mkdir -p /etc/systemd/system/getty.target.wants
  ln -sf /usr/lib/systemd/system/serial-getty@.service /etc/systemd/system/getty.target.wants/serial-getty@ttyS0.service
fi

# Deterministic sysprep hygiene (verified by image-builder inspect)
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub
rm -rf /tmp/* /var/tmp/*
`

	finalState := combined.
		File(
			llb.Mkfile("/etc/fstab", 0o644, []byte(fstabContent)).
				Mkdir("/etc/cloud/cloud.cfg.d", 0o755, llb.WithParents(true)).
				Mkfile("/etc/cloud/cloud.cfg.d/99-image-builder.cfg", 0o644, []byte(cloudInitConfig)),
			llb.WithCustomName("ubuntu-config: write fstab and cloud-init datasource config"),
		).
		Run(
			llb.Args([]string{"/bin/bash", "-c", sysprepScript}),
			llb.WithCustomName("ubuntu-sysprep: enable systemd units and clean machine-id/SSH keys"),
		).Root().
		File(
			llb.Rm("/etc/resolv.conf", llb.WithAllowNotFound(true)).
				Symlink("/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"),
			llb.WithCustomName("ubuntu-resolv: symlink /etc/resolv.conf -> /run/systemd/resolve/resolv.conf"),
		)

	return finalState, nil
}

func (b *Builder) Build(ctx context.Context, deps osbuilder.BuildDeps, spec *v1alpha1.ImageBuildSpec) (*osbuilder.BuildResult, error) {
	if err := b.Validate(spec); err != nil {
		return nil, err
	}

	rootfsState, err := b.BuildRootfsState(spec, deps.K8sLayers)
	if err != nil {
		return nil, err
	}

	localDirs := map[string]string{}
	var prepulledImgs []string
	if spec.Spec.Kubernetes.PrepullImages {
		tarPath, imgs, err := kubernetes.PrepullControlPlaneImages(ctx, spec, deps.LogWriter)
		if err != nil {
			return nil, fmt.Errorf("prepull kubernetes control-plane images: %w", err)
		}
		prepulledImgs = imgs
		localDirs["prepull"] = filepath.Dir(tarPath)
		prepullLayer := kubernetes.PrepullOverlay("prepull", filepath.Base(tarPath))
		rootfsState = llb.Merge(
			[]llb.State{rootfsState, prepullLayer},
			llb.WithCustomName("ubuntu-prepull: overlay pre-pulled control-plane OCI images"),
		)
	}

	plat := ocispecs.Platform{OS: "linux", Architecture: spec.Spec.OS.Arch}

	// Export captured dpkg inventory for SPDX SBOM generation (fast single-file copy from cached layer).
	var osPkgs []sbom.OSPackage
	pkgInventoryState := llb.Scratch().File(
		llb.Copy(rootfsState, "/var/lib/image-builder/os-packages.txt", "/os-packages.txt"),
		llb.WithCustomName("ubuntu-sbom: extract dpkg package inventory"),
	)
	pkgDir := filepath.Join(deps.WorkDir, "sbom-pkgs")
	if err := deps.BuildKit.SolveToLocalDir(ctx, pkgInventoryState, pkgDir, buildkit.SolveOptions{
		Platform:  plat,
		LocalDirs: localDirs,
	}); err == nil {
		if raw, err := os.ReadFile(filepath.Join(pkgDir, "os-packages.txt")); err == nil {
			osPkgs = sbom.ParseOSPackageList(string(raw))
		}
	}

	res := &osbuilder.BuildResult{
		Family:          b.Family(),
		PrimaryKind:     osbuilder.ArtifactDiskRaw,
		PrepulledImages: prepulledImgs,
		OSPackages:      osPkgs,
		Metadata: map[string]string{
			"os.family":          spec.Spec.OS.Family,
			"os.version":         spec.Spec.OS.Version,
			"os.arch":            spec.Spec.OS.Arch,
			"kubernetes.version": spec.Spec.Kubernetes.Version,
			"runtime.version":    spec.Spec.Runtime.Version,
			"prepull.images":     fmt.Sprintf("%d", len(prepulledImgs)),
			"sbom.osPackages":    fmt.Sprintf("%d", len(osPkgs)),
		},
	}

	needsDisk := false
	needsOCI := false
	for _, o := range spec.Spec.Outputs {
		if v1alpha1.IsDiskOutput(o.Type) {
			needsDisk = true
		}
		if o.Type == v1alpha1.OutputTypeOCI {
			needsOCI = true
		}
	}

	if needsOCI {
		ociPath := filepath.Join(deps.WorkDir, "ubuntu-rootfs.oci.tar")
		ociLabels := map[string]string{
			"org.opencontainers.image.title":    spec.Metadata.Name,
			"image-builder.x-k8s.io/os":         "ubuntu-" + spec.Spec.OS.Version,
			"image-builder.x-k8s.io/kubernetes": spec.Spec.Kubernetes.Version,
			"image-builder.x-k8s.io/runtime":    spec.Spec.Runtime.Type + "-" + spec.Spec.Runtime.Version,
		}
		for k, v := range spec.Metadata.Labels {
			ociLabels[k] = v
		}
		for _, o := range spec.Spec.Outputs {
			if o.Type == v1alpha1.OutputTypeOCI {
				for k, v := range o.Labels {
					ociLabels[k] = v
				}
			}
		}
		cfg := buildkit.OCIImageConfig{
			Arch:   spec.Spec.OS.Arch,
			OS:     "linux",
			Labels: ociLabels,
		}
		if err := deps.BuildKit.SolveToOCI(ctx, rootfsState, ociPath, cfg, false, buildkit.SolveOptions{
			Platform:  plat,
			CacheFrom: deps.CacheFrom,
			CacheTo:   deps.CacheTo,
			LocalDirs: localDirs,
		}); err != nil {
			return nil, fmt.Errorf("export ubuntu OCI: %w", err)
		}
		res.OCITarPath = ociPath
		if !needsDisk {
			res.PrimaryKind = osbuilder.ArtifactBootcOCI
		}
	}

	if needsDisk {
		rawPath := filepath.Join(deps.WorkDir, "ubuntu.raw")
		layout, err := disk.BuildUEFIRawFromRootfs(ctx, deps.BuildKit, rootfsState, spec, deps.WorkDir, rawPath, localDirs)
		if err != nil {
			return nil, fmt.Errorf("materialize ubuntu UEFI raw disk: %w", err)
		}
		res.RawDiskPath = rawPath
		res.Metadata["disk.bytes"] = fmt.Sprintf("%d", layout.TotalBytes)
		res.Metadata["disk.bootMode"] = spec.Spec.OS.BootMode
	}

	return res, nil
}
