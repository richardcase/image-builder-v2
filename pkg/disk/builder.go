package disk

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/moby/buildkit/client/llb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
)

const diskToolsBaseImage = "docker.io/library/ubuntu:24.04"

const grubConfigTemplate = `insmod part_gpt
insmod ext2
insmod fat
insmod search_label
insmod linux
insmod normal
serial --speed=115200 --unit=0 --word=8 --parity=no --stop=1
terminal_input console serial
terminal_output console serial
set timeout=1
set default=0

menuentry "Kubernetes Node (image-builder v2)" {
    search --no-floppy --label --set=root root
    linux /boot/vmlinuz root=LABEL=root rw console=tty0 console=ttyS0,115200n8 net.ifnames=0
    initrd /boot/initrd.img
}
`

// BuildUEFIRawFromRootfs takes an assembled Linux rootfs LLB state, uses a rootless BuildKit helper
// stage to create esp.img (FAT32 + standalone GRUB EFI) and root.ext4 (mke2fs -d), and stitches
// them into a GPT raw disk image at outRawPath.
func BuildUEFIRawFromRootfs(
	ctx context.Context,
	bk *buildkit.Client,
	rootfs llb.State,
	spec *v1alpha1.ImageBuildSpec,
	workDir string,
	outRawPath string,
	localDirs map[string]string,
) (PartitionLayout, error) {
	arch := spec.Spec.OS.Arch
	plat := ocispecs.Platform{OS: "linux", Architecture: arch}

	rootMB, err := parseDiskSizeMB(spec.Spec.OS.DiskSize)
	if err != nil {
		return PartitionLayout{}, err
	}
	// Reserve 140 MiB for ESP + GPT alignment overhead.
	if rootMB > 256 {
		rootMB -= 140
	}

	grubPkg := "grub-efi-amd64-bin"
	grubTarget := "x86_64-efi"
	efiBootName := "BOOTX64.EFI"
	if arch == v1alpha1.ArchARM64 {
		grubPkg = "grub-efi-arm64-bin"
		grubTarget = "arm64-efi"
		efiBootName = "BOOTAA64.EFI"
	}

	tools := llb.Image(diskToolsBaseImage, llb.Platform(plat)).
		Run(
			llb.Args([]string{
				"/bin/sh", "-c",
				fmt.Sprintf("set -eu; export DEBIAN_FRONTEND=noninteractive; apt-get update && apt-get install -y --no-install-recommends e2fsprogs dosfstools mtools grub-common %s && rm -rf /var/lib/apt/lists/*", grubPkg),
			}),
			llb.WithCustomName("disk-tools: install e2fsprogs, mtools, grub-efi"),
		).Root()

	mkScript := fmt.Sprintf(`set -euo pipefail
mkdir -p /tmp/grub /out

cat <<'EOF' > /tmp/grub/grub.cfg
%s
EOF

# Build a self-contained UEFI GRUB executable with embedded grub.cfg
grub-mkstandalone \
  --format=%s \
  --output=/tmp/%s \
  --locales="" \
  --fonts="" \
  "boot/grub/grub.cfg=/tmp/grub/grub.cfg"

# Create 128 MiB FAT32 EFI System Partition completely unprivileged
truncate -s 128M /out/esp.img
mkfs.vfat -F 32 -n ESP /out/esp.img
mmd -i /out/esp.img ::/EFI ::/EFI/BOOT
mcopy -i /out/esp.img /tmp/%s ::/EFI/BOOT/%s
mcopy -i /out/esp.img /tmp/grub/grub.cfg ::/EFI/BOOT/grub.cfg

# Create ext4 root filesystem directly from /rootfs (no mount / no losetup!)
mke2fs -t ext4 -d /rootfs -L root -O ^metadata_csum_seed -m 1 /out/root.ext4 %dM
`, grubConfigTemplate, grubTarget, efiBootName, efiBootName, efiBootName, rootMB)

	partState := tools.Run(
		llb.Args([]string{"/bin/bash", "-c", mkScript}),
		llb.AddMount("/rootfs", rootfs, llb.Readonly),
		llb.WithCustomName(fmt.Sprintf("disk-materialize: build ESP + %dMiB ext4 rootfs (rootless)", rootMB)),
	).AddMount("/out", llb.Scratch())

	partDir := filepath.Join(workDir, "partitions")
	if err := bk.SolveToLocalDir(ctx, partState, partDir, buildkit.SolveOptions{
		Platform:  plat,
		LocalDirs: localDirs,
	}); err != nil {
		return PartitionLayout{}, fmt.Errorf("materialize partition images: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(outRawPath), 0o755); err != nil {
		return PartitionLayout{}, err
	}

	return AssembleUEFIDisk(
		filepath.Join(partDir, "esp.img"),
		filepath.Join(partDir, "root.ext4"),
		outRawPath,
	)
}

// ConvertRaw converts a raw disk image into raw, qcow2, Azure-aligned fixed vhd, vSphere ova,
// GCP disk.raw.tar.gz, or streamOptimized vmdk.
func ConvertRaw(ctx context.Context, rawPath, outPath, format, vmName string) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	var args []string
	switch format {
	case v1alpha1.OutputTypeRaw:
		if rawPath == outPath {
			return nil
		}
		return copyFile(rawPath, outPath)
	case v1alpha1.OutputTypeQCOW2:
		args = []string{"convert", "-f", "raw", "-O", "qcow2", rawPath, outPath}
	case v1alpha1.OutputTypeVHD:
		// Azure requires fixed VHD aligned to whole MiB boundaries.
		args = []string{"convert", "-f", "raw", "-O", "vpc", "-o", "subformat=fixed,force_size", rawPath, outPath}
	case v1alpha1.OutputTypeGCPTar:
		return BuildGCPTarGz(rawPath, outPath)
	case v1alpha1.OutputTypeOVA:
		return BuildOVA(ctx, rawPath, outPath, vmName)
	case "vmdk":
		args = []string{"convert", "-f", "raw", "-O", "vmdk", "-o", "subformat=streamOptimized", rawPath, outPath}
	default:
		return fmt.Errorf("unsupported disk conversion format %q", format)
	}

	cmd := exec.CommandContext(ctx, "qemu-img", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("qemu-img %v failed: %w\n%s", args, err, string(out))
	}
	return nil
}

func parseDiskSizeMB(size string) (int, error) {
	size = strings.TrimSpace(strings.ToUpper(size))
	if strings.HasSuffix(size, "G") {
		n, err := strconv.Atoi(strings.TrimSuffix(size, "G"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid disk size %q", size)
		}
		return n * 1024, nil
	}
	if strings.HasSuffix(size, "M") {
		n, err := strconv.Atoi(strings.TrimSuffix(size, "M"))
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid disk size %q", size)
		}
		return n, nil
	}
	return 0, fmt.Errorf("invalid disk size %q (expected e.g. 4G or 2048M)", size)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = out.ReadFrom(in)
	return err
}
