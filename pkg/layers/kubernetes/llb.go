package kubernetes

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/moby/buildkit/client/llb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

const helperAlpineImage = "docker.io/library/alpine:3.21"

// HostPlatform returns the native Linux execution platform for BuildKit helper containers
// (e.g. sha256sum, tar, mksquashfs), enabling zero-emulation cross-arch builds (such as arm64 on amd64).
func HostPlatform() ocispecs.Platform {
	arch := runtime.GOARCH
	if arch != v1alpha1.ArchARM64 {
		arch = v1alpha1.ArchAMD64
	}
	return ocispecs.Platform{OS: "linux", Architecture: arch}
}

// LayerBundle exposes the separately cacheable BuildKit LLB states for runtime and Kubernetes components.
type LayerBundle struct {
	Runtime    llb.State // containerd, runc, crictl, cni-plugins
	Kubernetes llb.State // kubelet, kubeadm, kubectl
	Configs    llb.State // systemd units, sysctl, modules-load, containerd config
}

// BuildLayers constructs independently cacheable LLB states for CRI runtime, Kubernetes binaries,
// and CAPI node configuration. Changing spec.Kubernetes.Version invalidates ONLY the Kubernetes
// binary layer while keeping the OS and Runtime layers cached.
func BuildLayers(spec *v1alpha1.ImageBuildSpec) LayerBundle {
	targetArch := spec.Spec.OS.Arch
	hostPlat := HostPlatform()

	return LayerBundle{
		Runtime:    buildRuntimeLayer(spec.Spec.Runtime, targetArch, hostPlat),
		Kubernetes: buildKubernetesBinariesLayer(spec.Spec.Kubernetes, targetArch, hostPlat),
		Configs:    buildConfigLayer(spec),
	}
}

// PrepullOverlay builds an LLB overlay containing /var/lib/image-builder/preloaded-images.tar
// (sourced from BuildKit local dir localName) and the first-boot image-builder-preload.service unit.
func PrepullOverlay(localName, tarFilename string) llb.State {
	localSrc := llb.Local(localName, llb.IncludePatterns([]string{tarFilename}))
	return llb.Scratch().File(
		llb.Mkdir("/var/lib/image-builder", 0o755, llb.WithParents(true)).
			Copy(localSrc, "/"+tarFilename, "/var/lib/image-builder/preloaded-images.tar", &llb.CopyInfo{CreateDestPath: true}).
			Mkdir("/usr/lib/systemd/system", 0o755, llb.WithParents(true)).
			Mkfile("/usr/lib/systemd/system/image-builder-preload.service", 0o644, []byte(preloadImagesService)).
			Mkdir("/etc/systemd/system/multi-user.target.wants", 0o755, llb.WithParents(true)).
			Symlink("/usr/lib/systemd/system/image-builder-preload.service", "/etc/systemd/system/multi-user.target.wants/image-builder-preload.service"),
		llb.WithCustomName("prepull-layer: embed pre-pulled Kubernetes control-plane images and first-boot import unit"),
	)
}

// MergedRootfsOverlay merges Runtime + Kubernetes + Configs into a single overlay state
// suitable for merging onto Ubuntu or Fedora/CentOS bootc root filesystems.
func (b LayerBundle) MergedRootfsOverlay() llb.State {
	return llb.Merge([]llb.State{b.Runtime, b.Kubernetes, b.Configs})
}

// SysextTree projects the Kubernetes binaries, crictl, CNI plugins, and systemd units into
// a /usr-only systemd-sysext directory layout with /usr/lib/extension-release.d/extension-release.kubernetes.
func (b LayerBundle) SysextTree(spec *v1alpha1.ImageBuildSpec) llb.State {
	arch := spec.Spec.OS.Arch
	sysArch := "x86-64"
	if arch == v1alpha1.ArchARM64 {
		sysArch = "arm64"
	}

	releaseContent := fmt.Sprintf("ID=_any\nARCHITECTURE=%s\nEXTENSION_RELOAD_MANAGER=1\n", sysArch)

	// Start from scratch and copy only /usr content (systemd-sysext overlays /usr and /opt).
	st := llb.Scratch().
		File(
			llb.Copy(b.Kubernetes, "/usr", "/usr", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}),
			llb.WithCustomName("sysext: copy kubernetes binaries to /usr"),
		).
		File(
			llb.Copy(b.Runtime, "/usr/bin/crictl", "/usr/bin/crictl", &llb.CopyInfo{CreateDestPath: true}),
			llb.WithCustomName("sysext: copy crictl to /usr/bin"),
		).
		File(
			llb.Copy(b.Runtime, "/opt/cni", "/opt/cni", &llb.CopyInfo{CopyDirContentsOnly: true, CreateDestPath: true}),
			llb.WithCustomName("sysext: copy cni plugins to /opt/cni"),
		).
		File(
			llb.Mkdir("/usr/lib/systemd/system/kubelet.service.d", 0o755, llb.WithParents(true)).
				Mkfile("/usr/lib/systemd/system/kubelet.service", 0o644, []byte(kubeletService)).
				Mkfile("/usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf", 0o644, []byte(kubeadmDropin)).
				Mkdir("/usr/lib/systemd/system/multi-user.target.wants", 0o755, llb.WithParents(true)).
				Symlink("../kubelet.service", "/usr/lib/systemd/system/multi-user.target.wants/kubelet.service").
				Mkdir("/usr/lib/extension-release.d", 0o755, llb.WithParents(true)).
				Mkfile("/usr/lib/extension-release.d/extension-release.kubernetes", 0o644, []byte(releaseContent)),
			llb.WithCustomName("sysext: write systemd units and extension-release"),
		)

	return st
}

// ApplyCustomizations applies bounded spec.customizations[] (file & oci overlays) onto a target state.
// Note: type=packages is handled by OS-specific builders (apt/dnf) before sysprep.
func ApplyCustomizations(base llb.State, spec *v1alpha1.ImageBuildSpec) (llb.State, error) {
	states := []llb.State{base}
	plat := ocispecs.Platform{OS: "linux", Architecture: spec.Spec.OS.Arch}

	for i, c := range spec.Spec.Customizations {
		switch c.Type {
		case v1alpha1.CustomizationOCI:
			states = append(states, llb.Image(c.Image, llb.Platform(plat), llb.WithCustomName(fmt.Sprintf("customization[%d]: oci overlay %s", i, c.Image))))
		case v1alpha1.CustomizationFile:
			mode := os.FileMode(0o644)
			if c.Mode != "" {
				parsed, err := strconv.ParseUint(c.Mode, 8, 32)
				if err != nil {
					return llb.State{}, fmt.Errorf("customization[%d]: invalid file mode %q: %w", i, c.Mode, err)
				}
				mode = os.FileMode(parsed)
			}
			dir := filepath.Dir(c.Path)
			fa := llb.Mkdir(dir, 0o755, llb.WithParents(true)).
				Mkfile(c.Path, mode, []byte(c.Content))
			states = append(states, llb.Scratch().File(fa, llb.WithCustomName(fmt.Sprintf("customization[%d]: file %s", i, c.Path))))
		case v1alpha1.CustomizationPackages:
			// Handled inside OS package manager step.
		}
	}

	if len(states) == 1 {
		return base, nil
	}
	return llb.Merge(states, llb.WithCustomName("merge user customizations")), nil
}

func buildKubernetesBinariesLayer(k8s v1alpha1.KubernetesSpec, arch string, plat ocispecs.Platform) llb.State {
	baseURL := fmt.Sprintf("https://dl.k8s.io/release/%s/bin/linux/%s", k8s.Version, arch)

	// Fetch binaries and their official .sha256 files via BuildKit llb.HTTP (content-addressed & cached).
	dl := llb.Image(helperAlpineImage, llb.Platform(plat))
	bins := []string{"kubelet", "kubeadm", "kubectl"}

	var runOpts []llb.RunOption
	runOpts = append(runOpts, llb.WithCustomName(fmt.Sprintf("k8s-layer: verify and stage kubernetes %s (%s)", k8s.Version, arch)))

	script := "set -euo pipefail\nmkdir -p /out/usr/bin\n"
	for _, bin := range bins {
		binURL := fmt.Sprintf("%s/%s", baseURL, bin)
		shaURL := binURL + ".sha256"
		binState := llb.HTTP(binURL, llb.Filename(bin), llb.Chmod(0o755), llb.WithCustomName(fmt.Sprintf("fetch %s %s", bin, k8s.Version)))
		shaState := llb.HTTP(shaURL, llb.Filename(bin+".sha256"), llb.WithCustomName(fmt.Sprintf("fetch %s.sha256 %s", bin, k8s.Version)))

		runOpts = append(runOpts,
			llb.AddMount("/src/"+bin, binState, llb.Readonly),
			llb.AddMount("/sha/"+bin, shaState, llb.Readonly),
		)
		script += fmt.Sprintf(
			`echo "$(cat /sha/%s/%s.sha256)  /src/%s/%s" | sha256sum -c -
install -m 0755 /src/%s/%s /out/usr/bin/%s
`, bin, bin, bin, bin, bin, bin, bin)
	}

	out := dl.Run(append(runOpts, llb.Args([]string{"/bin/sh", "-c", script}))...).
		AddMount("/out", llb.Scratch())

	return out
}

func buildRuntimeLayer(rt v1alpha1.RuntimeSpec, arch string, plat ocispecs.Platform) llb.State {
	containerdURL := fmt.Sprintf("https://github.com/containerd/containerd/releases/download/v%s/containerd-%s-linux-%s.tar.gz", rt.Version, rt.Version, arch)
	containerdShaURL := containerdURL + ".sha256sum"

	runcURL := fmt.Sprintf("https://github.com/opencontainers/runc/releases/download/v%s/runc.%s", rt.RuncVersion, arch)
	runcShaURL := fmt.Sprintf("https://github.com/opencontainers/runc/releases/download/v%s/runc.sha256sum", rt.RuncVersion)

	crictlURL := fmt.Sprintf("https://github.com/kubernetes-sigs/cri-tools/releases/download/v%s/crictl-v%s-linux-%s.tar.gz", rt.CrictlVersion, rt.CrictlVersion, arch)
	crictlShaURL := crictlURL + ".sha256"

	cniURL := fmt.Sprintf("https://github.com/containernetworking/plugins/releases/download/v%s/cni-plugins-linux-%s-v%s.tgz", rt.CNIPluginsVersion, arch, rt.CNIPluginsVersion)
	cniShaURL := cniURL + ".sha256"

	containerdTgz := llb.HTTP(containerdURL, llb.Filename("containerd.tar.gz"), llb.WithCustomName("fetch containerd "+rt.Version))
	containerdSha := llb.HTTP(containerdShaURL, llb.Filename("containerd.sha256"), llb.WithCustomName("fetch containerd.sha256"))

	runcBin := llb.HTTP(runcURL, llb.Filename("runc."+arch), llb.Chmod(0o755), llb.WithCustomName("fetch runc "+rt.RuncVersion))
	runcSha := llb.HTTP(runcShaURL, llb.Filename("runc.sha256sum"), llb.WithCustomName("fetch runc.sha256sum"))

	crictlTgz := llb.HTTP(crictlURL, llb.Filename("crictl.tar.gz"), llb.WithCustomName("fetch crictl "+rt.CrictlVersion))
	crictlSha := llb.HTTP(crictlShaURL, llb.Filename("crictl.sha256"), llb.WithCustomName("fetch crictl.sha256"))

	cniTgz := llb.HTTP(cniURL, llb.Filename("cni.tgz"), llb.WithCustomName("fetch cni-plugins "+rt.CNIPluginsVersion))
	cniSha := llb.HTTP(cniShaURL, llb.Filename("cni.sha256"), llb.WithCustomName("fetch cni-plugins.sha256"))

	script := fmt.Sprintf(`set -euo pipefail
mkdir -p /out/usr/bin /out/opt/cni/bin

# Verify & extract containerd
echo "$(awk '{print $1}' /dl/containerd-sha/containerd.sha256)  /dl/containerd/containerd.tar.gz" | sha256sum -c -
tar -xzf /dl/containerd/containerd.tar.gz -C /out/usr

# Verify & install runc
RUNC_SHA=$(grep "runc.%s$" /dl/runc-sha/runc.sha256sum | awk '{print $1}')
echo "${RUNC_SHA}  /dl/runc/runc.%s" | sha256sum -c -
install -m 0755 /dl/runc/runc.%s /out/usr/bin/runc

# Verify & extract crictl
echo "$(awk '{print $1}' /dl/crictl-sha/crictl.sha256)  /dl/crictl/crictl.tar.gz" | sha256sum -c -
tar -xzf /dl/crictl/crictl.tar.gz -C /out/usr/bin

# Verify & extract cni-plugins
echo "$(awk '{print $1}' /dl/cni-sha/cni.sha256)  /dl/cni/cni.tgz" | sha256sum -c -
tar -xzf /dl/cni/cni.tgz -C /out/opt/cni/bin
`, arch, arch, arch)

	out := llb.Image(helperAlpineImage, llb.Platform(plat)).
		Run(
			llb.Args([]string{"/bin/sh", "-c", script}),
			llb.AddMount("/dl/containerd", containerdTgz, llb.Readonly),
			llb.AddMount("/dl/containerd-sha", containerdSha, llb.Readonly),
			llb.AddMount("/dl/runc", runcBin, llb.Readonly),
			llb.AddMount("/dl/runc-sha", runcSha, llb.Readonly),
			llb.AddMount("/dl/crictl", crictlTgz, llb.Readonly),
			llb.AddMount("/dl/crictl-sha", crictlSha, llb.Readonly),
			llb.AddMount("/dl/cni", cniTgz, llb.Readonly),
			llb.AddMount("/dl/cni-sha", cniSha, llb.Readonly),
			llb.WithCustomName(fmt.Sprintf("runtime-layer: verify and stage containerd %s / runc %s / crictl %s", rt.Version, rt.RuncVersion, rt.CrictlVersion)),
		).
		AddMount("/out", llb.Scratch())

	return out
}

func buildConfigLayer(spec *v1alpha1.ImageBuildSpec) llb.State {
	fa := llb.Mkdir("/usr/lib/systemd/system/kubelet.service.d", 0o755, llb.WithParents(true)).
		Mkfile("/usr/lib/systemd/system/kubelet.service", 0o644, []byte(kubeletService)).
		Mkfile("/usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf", 0o644, []byte(kubeadmDropin)).
		Mkfile("/usr/lib/systemd/system/containerd.service", 0o644, []byte(containerdService)).
		Mkdir("/usr/lib/systemd/system-preset", 0o755, llb.WithParents(true)).
		Mkfile("/usr/lib/systemd/system-preset/90-k8s.preset", 0o644, []byte(systemdPreset)).
		Mkdir("/etc/containerd/conf.d", 0o755, llb.WithParents(true)).
		Mkdir("/etc/containerd/certs.d", 0o755, llb.WithParents(true)).
		Mkfile("/etc/containerd/config.toml", 0o644, []byte(RenderContainerdConfig(spec.Spec.Runtime.Version))).
		Mkdir("/etc/sysctl.d", 0o755, llb.WithParents(true)).
		Mkfile("/etc/sysctl.d/99-kubernetes-cri.conf", 0o644, []byte(sysctlCRISettings)).
		Mkdir("/etc/modules-load.d", 0o755, llb.WithParents(true)).
		Mkfile("/etc/modules-load.d/k8s.conf", 0o644, []byte(k8sKernelModules)).
		Mkdir("/etc/kubernetes/manifests", 0o755, llb.WithParents(true)).
		Mkdir("/var/lib/kubelet", 0o755, llb.WithParents(true))

	return llb.Scratch().File(fa, llb.WithCustomName(fmt.Sprintf("config-layer: CAPI systemd/sysctl/containerd configs (%s)", spec.Spec.Kubernetes.Version)))
}
