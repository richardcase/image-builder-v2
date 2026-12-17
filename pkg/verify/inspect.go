package verify

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/disk"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

// CheckResult records one static inspection assertion.
type CheckResult struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Details string `json:"details,omitempty"`
}

// InspectReport aggregates all inspection checks for an artifact.
type InspectReport struct {
	Artifact string        `json:"artifact"`
	Kind     string        `json:"kind"`
	Checks   []CheckResult `json:"checks"`
}

func (r *InspectReport) Passed() bool {
	for _, c := range r.Checks {
		if !c.Passed {
			return false
		}
	}
	return len(r.Checks) > 0
}

func (r *InspectReport) add(name string, ok bool, details string) {
	r.Checks = append(r.Checks, CheckResult{Name: name, Passed: ok, Details: details})
}

// InspectArtifact detects the artifact type (.oci.tar, SquashFS sysext .raw, or GPT disk .raw/.qcow2)
// and runs offline static compliance checks against the provided ImageBuildSpec.
func InspectArtifact(ctx context.Context, artifactPath string, spec *v1alpha1.ImageBuildSpec) (*InspectReport, error) {
	if _, err := os.Stat(artifactPath); err != nil {
		return nil, fmt.Errorf("stat artifact %s: %w", artifactPath, err)
	}

	var (
		report *InspectReport
		err    error
	)
	switch {
	case strings.HasSuffix(artifactPath, ".tar"):
		report, err = inspectOCITar(artifactPath, spec)
	case isSquashFS(artifactPath):
		report, err = inspectSysextSquashFS(ctx, artifactPath, spec)
	default:
		report, err = inspectDiskImage(ctx, artifactPath, spec)
	}
	if err != nil {
		return nil, err
	}

	// Validate sidecar SPDX 2.3 SBOM if emitted alongside the artifact.
	spdxPath := artifactPath + ".spdx.json"
	if raw, err := os.ReadFile(spdxPath); err == nil {
		var doc sbom.Document
		parseErr := json.Unmarshal(raw, &doc)
		ok := parseErr == nil && doc.SPDXVersion == "SPDX-2.3" && strings.Contains(string(raw), spec.Spec.Kubernetes.Version)
		report.add("sbom.spdx", ok, fmt.Sprintf("path=%s spdxVersion=%s packages=%d", spdxPath, doc.SPDXVersion, len(doc.Packages)))
	}

	return report, nil
}

func inspectOCITar(path string, spec *v1alpha1.ImageBuildSpec) (*InspectReport, error) {
	report := &InspectReport{Artifact: path, Kind: "oci-tar"}

	img, err := tarball.ImageFromPath(path, nil)
	if err != nil {
		return nil, fmt.Errorf("open OCI tar %s: %w", path, err)
	}

	cf, err := img.ConfigFile()
	if err != nil {
		return nil, fmt.Errorf("read OCI config: %w", err)
	}

	report.add("oci.architecture", cf.Architecture == spec.Spec.OS.Arch,
		fmt.Sprintf("got=%s want=%s", cf.Architecture, spec.Spec.OS.Arch))

	if spec.Spec.OS.Family == v1alpha1.OSFamilyBootc {
		report.add("bootc.label", cf.Config.Labels["containers.bootc"] == "1",
			fmt.Sprintf("containers.bootc=%q", cf.Config.Labels["containers.bootc"]))
	}

	// Scan flattened OCI filesystem entries.
	found := map[string]int64{}
	var sshHostKeys []string
	var containerdCfg string

	rc := mutate.Extract(img)
	defer rc.Close()
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read OCI tar stream: %w", err)
		}
		clean := strings.TrimPrefix(filepath.Clean(hdr.Name), "./")
		clean = strings.TrimPrefix(clean, "/")
		found[clean] = hdr.Size

		if strings.HasPrefix(clean, "etc/ssh/ssh_host_") && strings.HasSuffix(clean, "_key") {
			sshHostKeys = append(sshHostKeys, clean)
		}
		if clean == "etc/containerd/config.toml" {
			b, _ := io.ReadAll(io.LimitReader(tr, 64*1024))
			containerdCfg = string(b)
		}
	}

	required := []string{
		"usr/bin/kubelet",
		"usr/bin/kubeadm",
		"usr/bin/kubectl",
		"usr/bin/containerd",
		"usr/bin/runc",
		"usr/bin/crictl",
		"usr/lib/systemd/system/kubelet.service",
		"usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf",
		"usr/lib/systemd/system/containerd.service",
		"etc/containerd/config.toml",
		"etc/sysctl.d/99-kubernetes-cri.conf",
		"etc/modules-load.d/k8s.conf",
	}
	if spec.Spec.OS.Family == v1alpha1.OSFamilyBootc {
		required = append(required, "usr/lib/tmpfiles.d/cni.conf")
	}

	for _, req := range required {
		_, ok := found[req]
		report.add("file:"+req, ok, fmt.Sprintf("present=%v", ok))
	}

	wantCfgVer := "version = 3"
	if strings.HasPrefix(strings.TrimPrefix(spec.Spec.Runtime.Version, "v"), "1.") {
		wantCfgVer = "version = 2"
	}
	report.add("containerd.configVersion", strings.Contains(containerdCfg, wantCfgVer),
		fmt.Sprintf("expects %s for containerd %s", wantCfgVer, spec.Spec.Runtime.Version))
	report.add("containerd.systemdCgroup", strings.Contains(containerdCfg, "SystemdCgroup = true"),
		"checks SystemdCgroup = true in /etc/containerd/config.toml")
	report.add("sysprep.noSSHHostKeys", len(sshHostKeys) == 0,
		fmt.Sprintf("found=%v", sshHostKeys))

	return report, nil
}

func inspectSysextSquashFS(ctx context.Context, path string, spec *v1alpha1.ImageBuildSpec) (*InspectReport, error) {
	report := &InspectReport{Artifact: path, Kind: "systemd-sysext"}
	report.add("squashfs.magic", isSquashFS(path), "SquashFS magic header (hsqs)")

	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	script := fmt.Sprintf(`set -eu
apk add --no-cache -q squashfs-tools file
unsquashfs -ll /in/%s
echo "===EXT_RELEASE==="
unsquashfs -cat /in/%s usr/lib/extension-release.d/extension-release.kubernetes || true
echo "===KUBELET_ELF==="
unsquashfs -cat /in/%s usr/bin/kubelet | file - || true
`, filepath.Base(absPath), filepath.Base(absPath), filepath.Base(absPath))

	cmd := exec.CommandContext(ctx, "docker", "run", "--rm",
		"-v", filepath.Dir(absPath)+":/in:ro",
		"docker.io/library/alpine:3.21",
		"/bin/sh", "-c", script,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("inspect squashfs via container: %w\n%s", err, string(out))
	}
	listing := string(out)

	required := []string{
		"usr/bin/kubelet",
		"usr/bin/kubeadm",
		"usr/bin/kubectl",
		"usr/bin/crictl",
		"usr/lib/systemd/system/kubelet.service",
		"usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf",
		"usr/lib/extension-release.d/extension-release.kubernetes",
	}
	for _, req := range required {
		ok := strings.Contains(listing, req)
		report.add("sysext:"+req, ok, fmt.Sprintf("present=%v", ok))
	}

	wantArch := "ARCHITECTURE=x86-64"
	wantELF := "x86-64"
	if spec.Spec.OS.Arch == v1alpha1.ArchARM64 {
		wantArch = "ARCHITECTURE=arm64"
		wantELF = "ARM aarch64"
	}
	report.add("sysext.architecture", strings.Contains(listing, wantArch), fmt.Sprintf("expects %s", wantArch))
	report.add("sysext.kubeletELF", strings.Contains(listing, wantELF), fmt.Sprintf("expects ELF %s", wantELF))
	return report, nil
}

func inspectDiskImage(ctx context.Context, path string, spec *v1alpha1.ImageBuildSpec) (*InspectReport, error) {
	report := &InspectReport{Artifact: path, Kind: "disk-image"}

	rawPath := path
	var tmpDir string
	if strings.HasSuffix(path, ".qcow2") {
		var err error
		tmpDir, err = os.MkdirTemp("", "ib-inspect-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpDir)
		rawPath = filepath.Join(tmpDir, "disk.raw")
		if err := disk.RunQemuImgConvert(ctx, path, rawPath, "-f", "qcow2", "-O", "raw"); err != nil {
			return nil, fmt.Errorf("convert qcow2 for inspection: %w", err)
		}
	}

	d, err := diskfs.Open(rawPath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return nil, fmt.Errorf("open disk %s: %w", rawPath, err)
	}
	pt, err := d.GetPartitionTable()
	_ = d.Close()
	if err != nil {
		return nil, fmt.Errorf("read partition table: %w", err)
	}
	gptTable, ok := pt.(*gpt.Table)
	report.add("disk.gpt", ok, fmt.Sprintf("partitionTable=%T", pt))
	if !ok {
		return report, nil
	}

	var biosPart, espPart, rootPart *gpt.Partition
	for _, p := range gptTable.Partitions {
		switch p.Name {
		case "BIOS":
			biosPart = p
		case "ESP", "EFI-SYSTEM":
			espPart = p
		case "root", "ROOT":
			rootPart = p
		}
	}
	if spec.Spec.OS.BootMode == v1alpha1.BootModeHybrid {
		report.add("disk.partition.BIOS", biosPart != nil && biosPart.Type == gpt.BIOSBoot, "BIOS Boot Partition (EF02) present for Non-Nitro Legacy BIOS")
		mbrOK := hasHybridMBRBootCode(rawPath)
		report.add("disk.mbr.biosBootCode", mbrOK, "Protective MBR (0x55AA) + GRUB BIOS bootstrap code in LBA 0")
	}
	report.add("disk.partition.ESP", espPart != nil, "UEFI System Partition present")
	report.add("disk.partition.root", rootPart != nil, "Root filesystem partition present")
	if espPart == nil || rootPart == nil {
		return report, nil
	}

	// Extract ESP & root partition slices and inspect with containerized mtools/debugfs (rootless!).
	if tmpDir == "" {
		tmpDir, err = os.MkdirTemp("", "ib-inspect-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmpDir)
	}
	espFile := filepath.Join(tmpDir, "esp.img")
	rootFile := filepath.Join(tmpDir, "root.ext4")
	if err := extractPartition(rawPath, espFile, int64(espPart.Start*disk.SectorSize), int64((espPart.End-espPart.Start+1)*disk.SectorSize)); err != nil {
		return nil, err
	}
	if err := extractPartition(rawPath, rootFile, int64(rootPart.Start*disk.SectorSize), int64((rootPart.End-rootPart.Start+1)*disk.SectorSize)); err != nil {
		return nil, err
	}

	efiName := "BOOTX64.EFI"
	if spec.Spec.OS.Arch == v1alpha1.ArchARM64 {
		efiName = "BOOTAA64.EFI"
	}

	checkScript := fmt.Sprintf(`set -eu
apk add --no-cache -q mtools e2fsprogs-extra
echo "===ESP==="
mdir -b -i /in/esp.img ::/EFI/BOOT || true
echo "===ROOT==="
for p in /boot/vmlinuz /boot/initrd.img /usr/bin/kubelet /usr/bin/kubeadm /usr/bin/kubectl /usr/bin/containerd /usr/bin/runc /usr/bin/crictl /etc/containerd/config.toml /etc/sysctl.d/99-kubernetes-cri.conf /etc/fstab /etc/machine-id /var/lib/image-builder/preloaded-images.tar /usr/lib/systemd/system/image-builder-preload.service; do
  if debugfs -R "stat ${p}" /in/root.ext4 2>/dev/null | grep -q "Inode:"; then
    SIZE=$(debugfs -R "stat ${p}" /in/root.ext4 2>/dev/null | awk '/Size:/ {print $6; exit}')
    echo "FOUND:${p}:SIZE=${SIZE}"
  else
    echo "MISSING:${p}"
  fi
done
echo "===CONTAINERD==="
debugfs -R "cat /etc/containerd/config.toml" /in/root.ext4 2>/dev/null || true
echo "===SSHKEYS==="
debugfs -R "ls /etc/ssh" /in/root.ext4 2>/dev/null || true
echo "===CLOUDINIT==="
debugfs -R "cat /etc/cloud/cloud.cfg.d/99-image-builder.cfg" /in/root.ext4 2>/dev/null || true
echo "===EC2DRIVERS==="
KVER=$(debugfs -R "ls -p /usr/lib/modules" /in/root.ext4 2>/dev/null | awk -F/ 'NF>5 && $6 !~ /^\.\.?$/ && $6 != "" {print $6; exit}')
if [ -n "$KVER" ]; then
  debugfs -R "cat /usr/lib/modules/${KVER}/modules.dep" /in/root.ext4 2>/dev/null | grep -E '(ena|nvme|ixgbevf|xen[-_]blkfront|xen[-_]netfront)\.ko' || true
  debugfs -R "cat /usr/lib/modules/${KVER}/modules.builtin" /in/root.ext4 2>/dev/null | grep -E '(ena|nvme|ixgbevf|xen[-_]blkfront|xen[-_]netfront)\.ko' || true
fi
`)

	cmd := exec.CommandContext(ctx, "docker", "run", "--rm",
		"-v", tmpDir+":/in:ro",
		"docker.io/library/alpine:3.21",
		"/bin/sh", "-c", checkScript,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("inspect disk partitions via container: %w\n%s", err, string(out))
	}
	output := string(out)

	report.add("esp.bootloader", strings.Contains(strings.ToUpper(output), efiName), fmt.Sprintf("expects %s in /EFI/BOOT", efiName))

	for _, p := range []string{
		"/boot/vmlinuz",
		"/boot/initrd.img",
		"/usr/bin/kubelet",
		"/usr/bin/kubeadm",
		"/usr/bin/kubectl",
		"/usr/bin/containerd",
		"/usr/bin/runc",
		"/usr/bin/crictl",
		"/etc/containerd/config.toml",
		"/etc/sysctl.d/99-kubernetes-cri.conf",
		"/etc/fstab",
	} {
		ok := strings.Contains(output, "FOUND:"+p+":")
		report.add("rootfs:"+p, ok, fmt.Sprintf("present=%v", ok))
	}

	wantCfgVer := "version = 3"
	if strings.HasPrefix(strings.TrimPrefix(spec.Spec.Runtime.Version, "v"), "1.") {
		wantCfgVer = "version = 2"
	}
	report.add("sysprep.emptyMachineID", strings.Contains(output, "FOUND:/etc/machine-id:SIZE=0"), "expects /etc/machine-id size=0")
	report.add("containerd.configVersion", strings.Contains(output, wantCfgVer), fmt.Sprintf("expects %s for containerd %s", wantCfgVer, spec.Spec.Runtime.Version))
	report.add("containerd.systemdCgroup", strings.Contains(output, "SystemdCgroup = true"), "SystemdCgroup = true")
	report.add("sysprep.noSSHHostKeys", !strings.Contains(output, "ssh_host_") || !strings.Contains(output, "_key"), "no baked SSH host keys")

	// CAPA / cloud readiness checks (Ubuntu cloud-init datasources + EC2 Nitro ENA/NVMe kernel drivers).
	if spec.Spec.OS.Family == v1alpha1.OSFamilyUbuntu {
		cloudInitIdx := strings.Index(output, "===CLOUDINIT===")
		ec2Idx := strings.Index(output, "===EC2DRIVERS===")
		var cloudInitSec, ec2Sec string
		if cloudInitIdx >= 0 && ec2Idx > cloudInitIdx {
			cloudInitSec = output[cloudInitIdx:ec2Idx]
		}
		if ec2Idx >= 0 {
			ec2Sec = output[ec2Idx:]
		}
		report.add("cloudinit.ec2Datasource", strings.Contains(cloudInitSec, "Ec2"), "cloud-init datasource_list includes Ec2")
		hasENA := strings.Contains(ec2Sec, "ena.ko")
		hasNVMe := strings.Contains(ec2Sec, "nvme.ko")
		hasXenBlk := strings.Contains(ec2Sec, "xen-blkfront.ko") || strings.Contains(ec2Sec, "xen_blkfront.ko")
		hasXenNet := strings.Contains(ec2Sec, "xen-netfront.ko") || strings.Contains(ec2Sec, "xen_netfront.ko")
		hasIxgbevf := strings.Contains(ec2Sec, "ixgbevf.ko")
		report.add("kernel.ec2Drivers", hasENA && hasNVMe && hasXenBlk && hasXenNet && hasIxgbevf,
			fmt.Sprintf("EC2 Nitro+Non-Nitro drivers (ena=%v, nvme=%v, xen-blkfront=%v, xen-netfront=%v, ixgbevf=%v)",
				hasENA, hasNVMe, hasXenBlk, hasXenNet, hasIxgbevf))
	}

	if spec.Spec.Kubernetes.PrepullImages {
		report.add("prepull.imagesTar", strings.Contains(output, "FOUND:/var/lib/image-builder/preloaded-images.tar:"), "expects /var/lib/image-builder/preloaded-images.tar")
		report.add("prepull.systemdUnit", strings.Contains(output, "FOUND:/usr/lib/systemd/system/image-builder-preload.service:"), "expects image-builder-preload.service")
	}

	return report, nil
}

func isSquashFS(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return false
	}
	return bytes.Equal(magic, []byte("hsqs"))
}

func extractPartition(srcPath, dstPath string, offset, length int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := src.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	dst, err := os.Create(dstPath)
	if err != nil {
		return err
	}
	defer dst.Close()
	_, err = io.CopyN(dst, src, length)
	return err
}

func hasHybridMBRBootCode(rawPath string) bool {
	f, err := os.Open(rawPath)
	if err != nil {
		return false
	}
	defer f.Close()
	mbr := make([]byte, 512)
	if _, err := io.ReadFull(f, mbr); err != nil {
		return false
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA || mbr[450] != 0xEE {
		return false
	}
	for _, b := range mbr[:440] {
		if b != 0 {
			return true
		}
	}
	return false
}
