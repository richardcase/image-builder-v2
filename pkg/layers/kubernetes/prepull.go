package kubernetes

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

// ControlPlaneImages returns the canonical kubeadm control-plane OCI image references
// for the given Kubernetes version (aligned with kubeadm constants for v1.37.x).
func ControlPlaneImages(k8sVersion string) []string {
	etcdVer := "3.7.0-0"
	corednsVer := "v1.14.6"
	pauseVer := "3.10.2"

	if strings.HasPrefix(k8sVersion, "v1.32.") {
		etcdVer = "3.5.16-0"
		corednsVer = "v1.11.3"
		pauseVer = "3.10"
	}

	return []string{
		fmt.Sprintf("registry.k8s.io/kube-apiserver:%s", k8sVersion),
		fmt.Sprintf("registry.k8s.io/kube-controller-manager:%s", k8sVersion),
		fmt.Sprintf("registry.k8s.io/kube-scheduler:%s", k8sVersion),
		fmt.Sprintf("registry.k8s.io/kube-proxy:%s", k8sVersion),
		fmt.Sprintf("registry.k8s.io/etcd:%s", etcdVer),
		fmt.Sprintf("registry.k8s.io/coredns/coredns:%s", corednsVer),
		fmt.Sprintf("registry.k8s.io/pause:%s", pauseVer),
	}
}

// PrepullControlPlaneImages pulls all kubeadm control-plane images for spec.OS.Arch in pure Go
// (zero containerd daemon required at build time) and writes a cached multi-image Docker/OCI tar
// loadable on first boot via `ctr -n k8s.io images import`.
func PrepullControlPlaneImages(ctx context.Context, spec *v1alpha1.ImageBuildSpec, logW io.Writer) (string, []string, error) {
	k8sVer := spec.Spec.Kubernetes.Version
	arch := spec.Spec.OS.Arch
	refs := ControlPlaneImages(k8sVer)

	cacheBase, err := os.UserCacheDir()
	if err != nil || cacheBase == "" {
		cacheBase = os.TempDir()
	}
	cacheDir := filepath.Join(cacheBase, "image-builder-v2", "prepull")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", nil, err
	}
	tarPath := filepath.Join(cacheDir, fmt.Sprintf("k8s-%s-%s.tar", k8sVer, arch))

	if info, err := os.Stat(tarPath); err == nil && info.Size() > 1024*1024 {
		if logW != nil {
			fmt.Fprintf(logW, "[prepull] [CACHED] %s (%d images, %.1f MiB)\n", tarPath, len(refs), float64(info.Size())/(1024*1024))
		}
		return tarPath, refs, nil
	}

	plat := v1.Platform{OS: "linux", Architecture: arch}
	tagMap := make(map[name.Tag]v1.Image, len(refs))

	for _, refStr := range refs {
		if logW != nil {
			fmt.Fprintf(logW, "[prepull] pulling %s (%s)...\n", refStr, arch)
		}
		tag, err := name.NewTag(refStr)
		if err != nil {
			return "", nil, fmt.Errorf("parse image tag %q: %w", refStr, err)
		}
		img, err := remote.Image(tag, remote.WithContext(ctx), remote.WithPlatform(plat))
		if err != nil {
			return "", nil, fmt.Errorf("pull %s (%s): %w", refStr, arch, err)
		}
		tagMap[tag] = img
	}

	tmpTar := tarPath + ".tmp"
	if err := tarball.MultiWriteToFile(tmpTar, tagMap); err != nil {
		_ = os.Remove(tmpTar)
		return "", nil, fmt.Errorf("write prepulled image archive: %w", err)
	}
	if err := os.Rename(tmpTar, tarPath); err != nil {
		_ = os.Remove(tmpTar)
		return "", nil, err
	}

	if info, err := os.Stat(tarPath); err == nil && logW != nil {
		fmt.Fprintf(logW, "[prepull] [DONE] wrote %s (%.1f MiB)\n", tarPath, float64(info.Size())/(1024*1024))
	}
	return tarPath, refs, nil
}
