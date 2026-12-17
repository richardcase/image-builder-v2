package osbuilder

import (
	"context"
	"io"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

// ArtifactKind describes the primary artifact produced by an OSBuilder.
type ArtifactKind string

const (
	ArtifactDiskRaw   ArtifactKind = "disk-raw"
	ArtifactBootcOCI  ArtifactKind = "bootc-oci"
	ArtifactSysextRaw ArtifactKind = "sysext-raw"
	ArtifactRecipeDir ArtifactKind = "recipe-dir"
)

// BuildDeps bundles shared build dependencies passed to OSBuilders.
type BuildDeps struct {
	BuildKit  *buildkit.Client
	K8sLayers kubernetes.LayerBundle
	WorkDir   string
	CacheFrom []string
	CacheTo   []string
	LogWriter io.Writer
}

// BuildResult holds the output artifacts produced by an OSBuilder for downstream verification & publishing.
type BuildResult struct {
	Family          string
	PrimaryKind     ArtifactKind
	RawDiskPath     string            // Populated when a bootable raw disk was materialized
	OCITarPath      string            // Populated when an OCI image tarball was produced (e.g. bootc)
	SysextPath      string            // Populated when a systemd-sysext .raw squashfs was produced (e.g. flatcar)
	RecipeDirPath   string            // Populated when cloud-native build recipes were rendered (e.g. windows)
	PrepulledImages []string          // Populated when spec.kubernetes.prepullImages is true
	OSPackages      []sbom.OSPackage  // Optional captured distro package inventory for SPDX SBOM
	Metadata        map[string]string // Informational metadata (k8s version, base ref, arch, etc.)
}

// OSBuilder is the pluggable interface implemented per OS family (ubuntu, bootc, flatcar, and future windows).
type OSBuilder interface {
	Family() string
	Validate(spec *v1alpha1.ImageBuildSpec) error
	Build(ctx context.Context, deps BuildDeps, spec *v1alpha1.ImageBuildSpec) (*BuildResult, error)
}
