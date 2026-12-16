package flatcar

import (
	"bytes"
	"compress/bzip2"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/moby/buildkit/client/llb"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

const squashfsHelperImage = "docker.io/library/alpine:3.21"

// Builder builds Kubernetes systemd-sysext (.raw SquashFS) images for Flatcar Container Linux,
// and can either emit the standalone sysext artifact or inject it offline (rootless via debugfs)
// into an official Flatcar vendor disk image.
type Builder struct{}

func New() *Builder { return &Builder{} }

func (b *Builder) Family() string { return v1alpha1.OSFamilyFlatcar }

func (b *Builder) Validate(spec *v1alpha1.ImageBuildSpec) error {
	switch spec.Spec.OS.Version {
	case "stable", "beta", "alpha", "lts":
		return nil
	default:
		if spec.Spec.OS.BaseRef != "" {
			return nil
		}
		return fmt.Errorf("unsupported flatcar channel %q (supported: stable, beta, alpha, lts, or specify spec.os.baseRef)", spec.Spec.OS.Version)
	}
}

// BuildSysextState builds an LLB graph producing /out/kubernetes.raw (zstd SquashFS systemd-sysext).
// Helper containers run on the native host platform so arm64 sysexts cross-build on amd64 with zero emulation!
func (b *Builder) BuildSysextState(spec *v1alpha1.ImageBuildSpec, k8sLayers kubernetes.LayerBundle) (llb.State, error) {
	hostPlat := kubernetes.HostPlatform()

	tree := k8sLayers.SysextTree(spec)
	var err error
	tree, err = kubernetes.ApplyCustomizations(tree, spec)
	if err != nil {
		return llb.State{}, err
	}

	packer := llb.Image(squashfsHelperImage, llb.Platform(hostPlat)).
		Run(
			llb.Args([]string{"/bin/sh", "-c", "apk add --no-cache squashfs-tools"}),
			llb.WithCustomName("flatcar-tools: install squashfs-tools"),
		).Root()

	sysextState := packer.Run(
		llb.Args([]string{"/bin/sh", "-c", "mkdir -p /out && mksquashfs /sysext /out/kubernetes.raw -all-root -no-xattrs -comp zstd -noappend"}),
		llb.AddMount("/sysext", tree, llb.Readonly),
		llb.WithCustomName(fmt.Sprintf("flatcar-sysext: pack kubernetes %s (%s) systemd-sysext (.raw)", spec.Spec.Kubernetes.Version, spec.Spec.OS.Arch)),
	).AddMount("/out", llb.Scratch())

	return sysextState, nil
}

func (b *Builder) Build(ctx context.Context, deps osbuilder.BuildDeps, spec *v1alpha1.ImageBuildSpec) (*osbuilder.BuildResult, error) {
	if err := b.Validate(spec); err != nil {
		return nil, err
	}

	hostPlat := kubernetes.HostPlatform()
	sysextState, err := b.BuildSysextState(spec, deps.K8sLayers)
	if err != nil {
		return nil, err
	}

	sysextDir := filepath.Join(deps.WorkDir, "sysext")
	if err := deps.BuildKit.SolveToLocalDir(ctx, sysextState, sysextDir, buildkit.SolveOptions{
		Platform:  hostPlat,
		CacheFrom: deps.CacheFrom,
		CacheTo:   deps.CacheTo,
	}); err != nil {
		return nil, fmt.Errorf("build flatcar sysext: %w", err)
	}

	sysArch := "x86-64"
	if spec.Spec.OS.Arch == v1alpha1.ArchARM64 {
		sysArch = "arm64"
	}
	sysextFilename := fmt.Sprintf("kubernetes-%s-%s.raw", spec.Spec.Kubernetes.Version, sysArch)
	sysextPath := filepath.Join(sysextDir, sysextFilename)
	if err := os.Rename(filepath.Join(sysextDir, "kubernetes.raw"), sysextPath); err != nil {
		return nil, err
	}

	res := &osbuilder.BuildResult{
		Family:      b.Family(),
		PrimaryKind: osbuilder.ArtifactSysextRaw,
		SysextPath:  sysextPath,
		Metadata: map[string]string{
			"os.family":          spec.Spec.OS.Family,
			"os.channel":         spec.Spec.OS.Version,
			"os.arch":            spec.Spec.OS.Arch,
			"kubernetes.version": spec.Spec.Kubernetes.Version,
			"sysext.filename":    sysextFilename,
		},
	}

	needsDisk := false
	for _, o := range spec.Spec.Outputs {
		if v1alpha1.IsDiskOutput(o.Type) {
			needsDisk = true
		}
	}

	if needsDisk {
		rawDisk, err := b.bakeFlatcarDiskOffline(ctx, deps, spec, sysextPath, sysextFilename)
		if err != nil {
			return nil, fmt.Errorf("offline inject sysext into flatcar disk: %w", err)
		}
		res.RawDiskPath = rawDisk
		res.PrimaryKind = osbuilder.ArtifactDiskRaw
	}

	return res, nil
}

// IsQCOW2 checks for the 4-byte QCOW2 magic header ("QFI\xfb").
func IsQCOW2(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return false
	}
	return bytes.Equal(magic, []byte{0x51, 0x46, 0x49, 0xfb})
}

// bakeFlatcarDiskOffline downloads (and caches) a stock Flatcar vendor image, converts it to raw if QCOW2,
// and injects the Kubernetes sysext directly into Flatcar's ROOT ext4 partition using rootless BuildKit debugfs —
// no sudo, no losetup, no builder VM.
func (b *Builder) bakeFlatcarDiskOffline(
	ctx context.Context,
	deps osbuilder.BuildDeps,
	spec *v1alpha1.ImageBuildSpec,
	sysextPath string,
	sysextFilename string,
) (string, error) {
	vendor := spec.Spec.OS.Params["flatcarVendor"]
	if vendor == "" {
		vendor = "qemu_uefi"
	}
	flatcarArch := "amd64-usr"
	if spec.Spec.OS.Arch == v1alpha1.ArchARM64 {
		flatcarArch = "arm64-usr"
	}

	imgURL := spec.Spec.OS.BaseRef
	if imgURL == "" {
		imgURL = fmt.Sprintf("https://%s.release.flatcar-linux.net/%s/current/flatcar_production_%s_image.img.bz2",
			spec.Spec.OS.Version, flatcarArch, vendor)
	}

	cacheBase, err := os.UserCacheDir()
	if err != nil || cacheBase == "" {
		cacheBase = os.TempDir()
	}
	cacheDir := filepath.Join(cacheBase, "image-builder-v2", "flatcar")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", err
	}
	cachedImg := filepath.Join(cacheDir, fmt.Sprintf("flatcar-%s-%s-%s.img", spec.Spec.OS.Version, flatcarArch, vendor))

	if info, err := os.Stat(cachedImg); err != nil || info.Size() < 1024*1024 {
		if deps.LogWriter != nil {
			fmt.Fprintf(deps.LogWriter, "[flatcar] downloading %s...\n", imgURL)
		}
		tmpDL := cachedImg + ".tmp"
		if err := downloadAndDecompressBzip2(ctx, imgURL, tmpDL); err != nil {
			_ = os.Remove(tmpDL)
			return "", err
		}
		if err := os.Rename(tmpDL, cachedImg); err != nil {
			_ = os.Remove(tmpDL)
			return "", err
		}
	} else if deps.LogWriter != nil {
		fmt.Fprintf(deps.LogWriter, "[flatcar] [CACHED] %s (%.1f MiB)\n", cachedImg, float64(info.Size())/(1024*1024))
	}

	rawPath := filepath.Join(deps.WorkDir, "flatcar-baked.raw")
	if IsQCOW2(cachedImg) {
		cmd := exec.CommandContext(ctx, "qemu-img", "convert", "-f", "qcow2", "-O", "raw", cachedImg, rawPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("convert flatcar qcow2 to raw: %w\n%s", err, string(out))
		}
	} else {
		if err := copyFileLocal(cachedImg, rawPath); err != nil {
			return "", err
		}
	}

	// Inspect GPT table to locate Flatcar ROOT partition (named "ROOT", typically partition 9).
	d, err := diskfs.Open(rawPath, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		return "", fmt.Errorf("open flatcar disk: %w", err)
	}
	pt, err := d.GetPartitionTable()
	_ = d.Close()
	if err != nil {
		return "", fmt.Errorf("read flatcar GPT: %w", err)
	}
	gptTable, ok := pt.(*gpt.Table)
	if !ok {
		return "", fmt.Errorf("expected GPT partition table in flatcar image, got %T", pt)
	}

	var rootPart *gpt.Partition
	for _, p := range gptTable.Partitions {
		if p.Name == "ROOT" {
			rootPart = p
			break
		}
	}
	if rootPart == nil {
		return "", fmt.Errorf("could not locate ROOT partition in flatcar image")
	}

	const sectorSize = int64(512)
	partOffset := int64(rootPart.Start) * sectorSize
	partLen := int64(rootPart.End-rootPart.Start+1) * sectorSize

	// Extract ROOT partition slice, inject sysext via rootless BuildKit debugfs, and write it back.
	injectDir := filepath.Join(deps.WorkDir, "flatcar-inject")
	if err := os.MkdirAll(injectDir, 0o755); err != nil {
		return "", err
	}
	partFile := filepath.Join(injectDir, "root.ext4")
	if err := extractSlice(rawPath, partFile, partOffset, partLen); err != nil {
		return "", err
	}
	if err := copyFileLocal(sysextPath, filepath.Join(injectDir, sysextFilename)); err != nil {
		return "", err
	}

	hostPlat := kubernetes.HostPlatform()
	debugfsScript := fmt.Sprintf(`set -euo pipefail
cp /in/root.ext4 /out/root.ext4
for d in /opt /opt/extensions /opt/extensions/kubernetes /etc /etc/extensions; do
  debugfs -w -R "mkdir ${d}" /out/root.ext4 >/dev/null 2>&1 || true
done
debugfs -w -R "rm /opt/extensions/kubernetes/%s" /out/root.ext4 >/dev/null 2>&1 || true
debugfs -w -R "write /in/%s /opt/extensions/kubernetes/%s" /out/root.ext4
debugfs -w -R "rm /etc/extensions/kubernetes.raw" /out/root.ext4 >/dev/null 2>&1 || true
debugfs -w -R "symlink /etc/extensions/kubernetes.raw /opt/extensions/kubernetes/%s" /out/root.ext4
`, sysextFilename, sysextFilename, sysextFilename, sysextFilename)

	injectState := llb.Image(squashfsHelperImage, llb.Platform(hostPlat)).
		Run(llb.Args([]string{"/bin/sh", "-c", "apk add --no-cache e2fsprogs-extra"}), llb.WithCustomName("flatcar-tools: install debugfs")).Root().
		Run(
			llb.Args([]string{"/bin/sh", "-c", "mkdir -p /out && " + debugfsScript}),
			llb.AddMount("/in", llb.Local("flatcar-in"), llb.Readonly),
			llb.WithCustomName("flatcar-bake: inject sysext into ROOT partition (rootless debugfs)"),
		).AddMount("/out", llb.Scratch())

	outDir := filepath.Join(deps.WorkDir, "flatcar-injected-out")
	if err := deps.BuildKit.SolveToLocalDir(ctx, injectState, outDir, buildkit.SolveOptions{
		Platform:  hostPlat,
		LocalDirs: map[string]string{"flatcar-in": injectDir},
	}); err != nil {
		return "", fmt.Errorf("debugfs inject sysext: %w", err)
	}

	if err := writeSlice(rawPath, filepath.Join(outDir, "root.ext4"), partOffset); err != nil {
		return "", err
	}
	return rawPath, nil
}

func downloadAndDecompressBzip2(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download flatcar image %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download flatcar image %s: HTTP %d", url, resp.StatusCode)
	}

	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = io.Copy(f, bzip2.NewReader(resp.Body))
	return err
}

func extractSlice(srcPath, dstPath string, offset, length int64) error {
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

func writeSlice(dstPath, srcPath string, offset int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(dstPath, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer dst.Close()
	if _, err := dst.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return err
}

func copyFileLocal(src, dst string) error {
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
	_, err = io.Copy(out, in)
	return err
}
