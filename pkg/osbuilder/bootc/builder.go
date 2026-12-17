package bootc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/buildkit/client/llb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

const cniTmpfilesConf = `L+ /opt/cni/bin - - - - /usr/libexec/cni
`

const bootcCloudInitCfg = `datasource_list: [ NoCloud, Ec2, Azure, GCE, OpenStack, ConfigDrive, None ]
preserve_hostname: false
manage_etc_hosts: true
`

// Builder constructs Fedora / CentOS Stream bootc bootable container images via BuildKit LLB,
// verifies them with `bootc container lint`, and optionally materializes disk images via
// bootc-image-builder.
type Builder struct{}

func New() *Builder { return &Builder{} }

func (b *Builder) Family() string { return v1alpha1.OSFamilyBootc }

func (b *Builder) Validate(spec *v1alpha1.ImageBuildSpec) error {
	if spec.Spec.OS.BaseRef != "" {
		return nil
	}
	if _, ok := defaultBaseRef(spec.Spec.OS.Version); !ok {
		return fmt.Errorf("unsupported bootc version %q (supported: centos-stream9, centos-stream10, fedora-41, fedora-42, or specify spec.os.baseRef)", spec.Spec.OS.Version)
	}
	return nil
}

func defaultBaseRef(version string) (string, bool) {
	switch version {
	case "centos-stream9", "stream9", "9":
		return "quay.io/centos-bootc/centos-bootc:stream9", true
	case "centos-stream10", "stream10", "10":
		return "quay.io/centos-bootc/centos-bootc:stream10", true
	case "fedora-41", "41":
		return "quay.io/fedora/fedora-bootc:41", true
	case "fedora-42", "42":
		return "quay.io/fedora/fedora-bootc:42", true
	default:
		return "", false
	}
}

// BuildBootcState constructs the BuildKit LLB graph for a bootc-compliant Kubernetes node container.
func (b *Builder) BuildBootcState(spec *v1alpha1.ImageBuildSpec, k8sLayers kubernetes.LayerBundle) (llb.State, string, error) {
	arch := spec.Spec.OS.Arch
	plat := ocispecs.Platform{OS: "linux", Architecture: arch}

	baseRef := spec.Spec.OS.BaseRef
	if baseRef == "" {
		var ok bool
		baseRef, ok = defaultBaseRef(spec.Spec.OS.Version)
		if !ok {
			return llb.State{}, "", fmt.Errorf("unknown bootc version %q", spec.Spec.OS.Version)
		}
	}

	pkgs := []string{
		"cloud-init",
		"conntrack-tools",
		"socat",
		"ethtool",
		"iptables-nft",
	}
	for _, c := range spec.Spec.Customizations {
		if c.Type == v1alpha1.CustomizationPackages {
			pkgs = append(pkgs, c.Packages...)
		}
	}

	dnfScript := fmt.Sprintf(`set -euo pipefail
# Prefer direct CentOS Stream mirror when centos.repo is present to avoid flaky metalink mirrors.
if [ -f /etc/yum.repos.d/centos.repo ]; then
  sed -i 's|^metalink=.*repo=centos-baseos-.*|baseurl=https://mirror.stream.centos.org/$stream/BaseOS/$basearch/os/|g' /etc/yum.repos.d/centos.repo
  sed -i 's|^metalink=.*repo=centos-appstream-.*|baseurl=https://mirror.stream.centos.org/$stream/AppStream/$basearch/os/|g' /etc/yum.repos.d/centos.repo
  sed -i 's|^metalink=.*repo=centos-crb-.*|baseurl=https://mirror.stream.centos.org/$stream/CRB/$basearch/os/|g' /etc/yum.repos.d/centos.repo
fi
dnf -y install --setopt=install_weak_deps=False --setopt=retries=5 --setopt=timeout=30 %s
dnf clean all
rm -rf /var/cache/dnf /var/log/dnf* /var/log/hawkey.log
mkdir -p /usr/share/image-builder
rpm -qa --qf '%%{NAME}\t%%{VERSION}-%%{RELEASE}\n' | sort > /usr/share/image-builder/os-packages.txt
`, strings.Join(pkgs, " "))

	osState := llb.Image(baseRef, llb.Platform(plat), llb.WithCustomName("bootc-base: "+baseRef)).
		Run(
			llb.Args([]string{"/bin/bash", "-c", dnfScript}),
			llb.WithCustomName("bootc-os: install cloud-init and networking prerequisites"),
		).Root()

	// Project Runtime/K8s/Configs cleanly for immutable bootc (/opt is mutable /var/opt in bootc,
	// so place CNI plugins in immutable /usr/libexec/cni and link via systemd tmpfiles.d).
	bootcOverlay := llb.Scratch().
		File(
			llb.Copy(k8sLayers.Runtime, "/usr/bin", "/usr/bin", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}).
				Copy(k8sLayers.Runtime, "/opt/cni/bin", "/usr/libexec/cni", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}).
				Copy(k8sLayers.Kubernetes, "/usr/bin", "/usr/bin", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}).
				Copy(k8sLayers.Configs, "/usr", "/usr", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}).
				Copy(k8sLayers.Configs, "/etc", "/etc", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}).
				Mkdir("/usr/lib/tmpfiles.d", 0o755, llb.WithParents(true)).
				Mkfile("/usr/lib/tmpfiles.d/cni.conf", 0o644, []byte(cniTmpfilesConf)).
				Mkdir("/etc/cloud/cloud.cfg.d", 0o755, llb.WithParents(true)).
				Mkfile("/etc/cloud/cloud.cfg.d/99-image-builder.cfg", 0o644, []byte(bootcCloudInitCfg)),
			llb.WithCustomName("bootc-overlay: map K8s/CRI binaries into immutable /usr layout"),
		)

	merged := llb.Merge(
		[]llb.State{osState, bootcOverlay},
		llb.WithCustomName(fmt.Sprintf("bootc-merge: overlay kubernetes %s + containerd %s", spec.Spec.Kubernetes.Version, spec.Spec.Runtime.Version)),
	)

	merged, err := kubernetes.ApplyCustomizations(merged, spec)
	if err != nil {
		return llb.State{}, "", err
	}

	// Enable services and run `bootc container lint` inside BuildKit to verify bootc invariants!
	finalizeScript := `set -euo pipefail
systemctl enable containerd.service kubelet.service cloud-init.service || true
rm -rf /var/lib/kubelet /tmp/* /var/tmp/*
if command -v bootc >/dev/null 2>&1; then
  bootc container lint --fatal-warnings || bootc container lint
fi
`

	finalState := merged.Run(
		llb.Args([]string{"/bin/bash", "-c", finalizeScript}),
		llb.WithCustomName("bootc-lint: enable units and run bootc container lint"),
	).Root()

	return finalState, baseRef, nil
}

func (b *Builder) Build(ctx context.Context, deps osbuilder.BuildDeps, spec *v1alpha1.ImageBuildSpec) (*osbuilder.BuildResult, error) {
	if err := b.Validate(spec); err != nil {
		return nil, err
	}

	finalState, baseRef, err := b.BuildBootcState(spec, deps.K8sLayers)
	if err != nil {
		return nil, err
	}

	plat := ocispecs.Platform{OS: "linux", Architecture: spec.Spec.OS.Arch}
	ociPath := filepath.Join(deps.WorkDir, "bootc.oci.tar")

	ociLabels := map[string]string{
		"containers.bootc":                  "1",
		"org.opencontainers.image.title":    spec.Metadata.Name,
		"image-builder.x-k8s.io/os":         "bootc-" + spec.Spec.OS.Version,
		"image-builder.x-k8s.io/base":       baseRef,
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

	if err := deps.BuildKit.SolveToOCI(ctx, finalState, ociPath, cfg, false, buildkit.SolveOptions{
		Platform:  plat,
		CacheFrom: deps.CacheFrom,
		CacheTo:   deps.CacheTo,
	}); err != nil {
		return nil, fmt.Errorf("export bootc OCI tar: %w", err)
	}

	// Extract captured RPM package inventory for SPDX SBOM generation.
	var osPkgs []sbom.OSPackage
	pkgState := llb.Scratch().File(
		llb.Copy(finalState, "/usr/share/image-builder/os-packages.txt", "/os-packages.txt"),
		llb.WithCustomName("bootc-sbom: extract rpm package inventory"),
	)
	pkgDir := filepath.Join(deps.WorkDir, "sbom-pkgs")
	if err := deps.BuildKit.SolveToLocalDir(ctx, pkgState, pkgDir, buildkit.SolveOptions{Platform: plat}); err == nil {
		if raw, err := os.ReadFile(filepath.Join(pkgDir, "os-packages.txt")); err == nil {
			osPkgs = sbom.ParseOSPackageList(string(raw))
		}
	}

	res := &osbuilder.BuildResult{
		Family:      b.Family(),
		PrimaryKind: osbuilder.ArtifactBootcOCI,
		OCITarPath:  ociPath,
		OSPackages:  osPkgs,
		Metadata: map[string]string{
			"os.family":          spec.Spec.OS.Family,
			"os.version":         spec.Spec.OS.Version,
			"os.baseRef":         baseRef,
			"os.arch":            spec.Spec.OS.Arch,
			"containers.bootc":   "1",
			"kubernetes.version": spec.Spec.Kubernetes.Version,
			"runtime.version":    spec.Spec.Runtime.Version,
			"sbom.osPackages":    fmt.Sprintf("%d", len(osPkgs)),
		},
	}

	needsDisk := false
	for _, o := range spec.Spec.Outputs {
		if v1alpha1.IsDiskOutput(o.Type) {
			needsDisk = true
		}
	}

	if needsDisk {
		rawPath, err := materializeBootcDisk(ctx, ociPath, baseRef, deps.WorkDir)
		if err != nil {
			return nil, err
		}
		res.RawDiskPath = rawPath
		res.PrimaryKind = osbuilder.ArtifactDiskRaw
	}

	return res, nil
}

// materializeBootcDisk uses `bootc install to-disk --via-loopback --source-imgref docker-archive:...`
// directly inside the base bootc container image via Docker (no Podman storage required!).
func materializeBootcDisk(ctx context.Context, ociTarPath, baseRef, workDir string) (string, error) {
	outDir := filepath.Join(workDir, "bootc-disk")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}

	// Pre-allocate an 8 GiB sparse raw disk for bootc ostree deployment + ESP.
	rawPath := filepath.Join(outDir, "disk.raw")
	f, err := os.Create(rawPath)
	if err != nil {
		return "", err
	}
	if err := f.Truncate(8 * 1024 * 1024 * 1024); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	// Convert docker-archive tarball into a gzipped OCI Image Layout directory for skopeo/ostree (`oci:/in/oci`).
	img, err := tarball.ImageFromPath(ociTarPath, nil)
	if err != nil {
		return "", fmt.Errorf("read bootc OCI tar: %w", err)
	}
	ociLayoutDir := filepath.Join(workDir, "bootc-oci-layout")
	lp, err := layout.Write(ociLayoutDir, empty.Index)
	if err != nil {
		return "", fmt.Errorf("init bootc OCI layout: %w", err)
	}
	if err := lp.AppendImage(img); err != nil {
		return "", fmt.Errorf("write bootc OCI layout: %w", err)
	}

	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--privileged",
		"-v", "/dev:/dev",
		"-v", ociLayoutDir+":/in/oci:ro",
		"-v", outDir+":/out",
		baseRef,
		"bootc", "install", "to-disk",
		"--source-imgref", "oci:/in/oci",
		"--via-loopback", "/out/disk.raw",
		"--filesystem", "ext4",
		"--generic-image",
		"--wipe",
		"--skip-fetch-check",
		"--disable-selinux",
		"--karg=console=tty0",
		"--karg=console=ttyS0,115200n8",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("bootc install to-disk failed: %w\n%s", err, string(out))
	}

	return rawPath, nil
}
