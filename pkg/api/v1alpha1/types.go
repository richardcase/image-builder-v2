package v1alpha1

import (
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

const (
	APIVersionV1Alpha1 = "imagebuilder.x-k8s.io/v1alpha1"
	KindImageBuildSpec = "ImageBuildSpec"

	OSFamilyUbuntu  = "ubuntu"
	OSFamilyBootc   = "bootc"
	OSFamilyFlatcar = "flatcar"
	OSFamilyWindows = "windows"

	ArchAMD64 = "amd64"
	ArchARM64 = "arm64"

	BootModeUEFI   = "uefi"
	BootModeHybrid = "hybrid"

	RuntimeContainerd = "containerd"

	OutputTypeRaw    = "raw"
	OutputTypeQCOW2  = "qcow2"
	OutputTypeVHD    = "vhd"
	OutputTypeOVA    = "ova"
	OutputTypeGCPTar = "gcp-tar"
	OutputTypeOCI    = "oci"
	OutputTypeSysext = "sysext"
	OutputTypeAWSAMI = "aws-ami"
	OutputTypeRecipe = "recipe"

	CustomizationOCI      = "oci"
	CustomizationFile     = "file"
	CustomizationPackages = "packages"
)

// IsDiskOutput reports whether the output type requires a materialized bootable raw disk image.
func IsDiskOutput(outputType string) bool {
	switch outputType {
	case OutputTypeRaw, OutputTypeQCOW2, OutputTypeVHD, OutputTypeOVA, OutputTypeGCPTar, OutputTypeAWSAMI:
		return true
	default:
		return false
	}
}

// ImageBuildSpec is the top-level declarative specification for an image-builder v2 build.
type ImageBuildSpec struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   ObjectMeta      `json:"metadata"`
	Spec       BuildSpecConfig `json:"spec"`
}

// ObjectMeta identifies a build spec.
type ObjectMeta struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
}

// BuildSpecConfig describes the OS, runtime, Kubernetes version, bounded customizations, and outputs.
type BuildSpecConfig struct {
	OS             OSSpec              `json:"os"`
	Runtime        RuntimeSpec         `json:"runtime"`
	Kubernetes     KubernetesSpec      `json:"kubernetes"`
	Customizations []CustomizationSpec `json:"customizations,omitempty"`
	Outputs        []OutputSpec        `json:"outputs"`
}

// OSSpec selects the OS family/model and its base configuration.
type OSSpec struct {
	Family   string            `json:"family"`
	Version  string            `json:"version"`
	Arch     string            `json:"arch,omitempty"`
	BaseRef  string            `json:"baseRef,omitempty"`
	BootMode string            `json:"bootMode,omitempty"`
	DiskSize string            `json:"diskSize,omitempty"` // e.g. "4G", "8G"
	Params   map[string]string `json:"params,omitempty"`
}

// RuntimeSpec defines the CRI container runtime and related binaries.
type RuntimeSpec struct {
	Type              string `json:"type,omitempty"`
	Version           string `json:"version,omitempty"`
	RuncVersion       string `json:"runcVersion,omitempty"`
	CrictlVersion     string `json:"crictlVersion,omitempty"`
	CNIPluginsVersion string `json:"cniPluginsVersion,omitempty"`
}

// KubernetesSpec defines the Kubernetes binaries and behavior to install.
type KubernetesSpec struct {
	Version       string `json:"version"`
	PrepullImages bool   `json:"prepullImages,omitempty"`
}

// CustomizationSpec defines a bounded user extension hook.
type CustomizationSpec struct {
	Type     string   `json:"type"` // "oci" | "file" | "packages"
	Image    string   `json:"image,omitempty"`
	Path     string   `json:"path,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Content  string   `json:"content,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

// OutputSpec declares a build output artifact or cloud publishing target.
type OutputSpec struct {
	Type   string            `json:"type"`   // "raw", "qcow2", "oci", "sysext", "aws-ami", "recipe"
	Target string            `json:"target"` // file path, OCI ref, or AWS region
	Labels map[string]string `json:"labels,omitempty"`
	Config map[string]string `json:"config,omitempty"`
}

// EffectiveLabels merges built-in defaults, spec metadata.labels, and per-output labels
// in ascending precedence: defaults < metadata.labels < output.labels.
func (s *ImageBuildSpec) EffectiveLabels(output OutputSpec, defaults map[string]string) map[string]string {
	merged := make(map[string]string, len(defaults)+len(s.Metadata.Labels)+len(output.Labels))
	for k, v := range defaults {
		merged[k] = v
	}
	for k, v := range s.Metadata.Labels {
		merged[k] = v
	}
	for k, v := range output.Labels {
		merged[k] = v
	}
	return merged
}

// LoadFromFile parses, applies defaults to, and validates an ImageBuildSpec YAML file.
func LoadFromFile(path string) (*ImageBuildSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", path, err)
	}
	return Parse(data)
}

// Parse unmarshals YAML bytes, applies defaults, and validates the spec.
func Parse(data []byte) (*ImageBuildSpec, error) {
	var spec ImageBuildSpec
	if err := yaml.UnmarshalStrict(data, &spec); err != nil {
		return nil, fmt.Errorf("parse ImageBuildSpec YAML: %w", err)
	}
	spec.Default()
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	return &spec, nil
}

// Default populates sensible defaults for omitted optional fields.
func (s *ImageBuildSpec) Default() {
	if s.APIVersion == "" {
		s.APIVersion = APIVersionV1Alpha1
	}
	if s.Kind == "" {
		s.Kind = KindImageBuildSpec
	}
	if s.Spec.OS.Arch == "" {
		s.Spec.OS.Arch = ArchAMD64
	}
	if s.Spec.OS.BootMode == "" {
		s.Spec.OS.BootMode = BootModeUEFI
	}
	if s.Spec.OS.DiskSize == "" {
		s.Spec.OS.DiskSize = "4G"
	}
	if s.Spec.Runtime.Type == "" {
		s.Spec.Runtime.Type = RuntimeContainerd
	}
	if s.Spec.Runtime.Version == "" {
		s.Spec.Runtime.Version = "2.4.3"
	}
	if s.Spec.Runtime.RuncVersion == "" {
		s.Spec.Runtime.RuncVersion = "1.6.0"
	}
	if s.Spec.Runtime.CrictlVersion == "" {
		s.Spec.Runtime.CrictlVersion = "1.37.0"
	}
	if s.Spec.Runtime.CNIPluginsVersion == "" {
		s.Spec.Runtime.CNIPluginsVersion = "1.10.0"
	}
}
