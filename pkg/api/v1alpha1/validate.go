package v1alpha1

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	k8sSemverRe = regexp.MustCompile(`^v\d+\.\d+\.\d+([-.][0-9A-Za-z.]+)?$`)
	plainVerRe  = regexp.MustCompile(`^\d+\.\d+\.\d+([-.][0-9A-Za-z.]+)?$`)
	diskSizeRe  = regexp.MustCompile(`^\d+[MG]$`)
)

// Validate checks that the ImageBuildSpec satisfies all v1alpha1 schema constraints.
func (s *ImageBuildSpec) Validate() error {
	var errs []error

	if s.APIVersion != APIVersionV1Alpha1 {
		errs = append(errs, fmt.Errorf("unsupported apiVersion %q (expected %q)", s.APIVersion, APIVersionV1Alpha1))
	}
	if s.Kind != KindImageBuildSpec {
		errs = append(errs, fmt.Errorf("unsupported kind %q (expected %q)", s.Kind, KindImageBuildSpec))
	}
	if strings.TrimSpace(s.Metadata.Name) == "" {
		errs = append(errs, errors.New("metadata.name is required"))
	}
	for k := range s.Metadata.Labels {
		if strings.TrimSpace(k) == "" {
			errs = append(errs, errors.New("metadata.labels contains an empty key"))
		}
	}

	switch s.Spec.OS.Family {
	case OSFamilyUbuntu, OSFamilyBootc, OSFamilyFlatcar, OSFamilyWindows:
	default:
		errs = append(errs, fmt.Errorf("unsupported spec.os.family %q (allowed: ubuntu, bootc, flatcar, windows)", s.Spec.OS.Family))
	}

	if strings.TrimSpace(s.Spec.OS.Version) == "" {
		errs = append(errs, errors.New("spec.os.version is required"))
	}

	switch s.Spec.OS.Arch {
	case ArchAMD64, ArchARM64:
	default:
		errs = append(errs, fmt.Errorf("unsupported spec.os.arch %q (allowed: amd64, arm64)", s.Spec.OS.Arch))
	}

	switch s.Spec.OS.BootMode {
	case BootModeUEFI, BootModeHybrid:
	default:
		errs = append(errs, fmt.Errorf("unsupported spec.os.bootMode %q (allowed: uefi, hybrid)", s.Spec.OS.BootMode))
	}

	if !diskSizeRe.MatchString(s.Spec.OS.DiskSize) {
		errs = append(errs, fmt.Errorf("invalid spec.os.diskSize %q (expected e.g. 4G or 2048M)", s.Spec.OS.DiskSize))
	}

	if s.Spec.Runtime.Type != RuntimeContainerd {
		errs = append(errs, fmt.Errorf("unsupported spec.runtime.type %q (allowed: containerd)", s.Spec.Runtime.Type))
	}
	for name, val := range map[string]string{
		"spec.runtime.version":           s.Spec.Runtime.Version,
		"spec.runtime.runcVersion":       s.Spec.Runtime.RuncVersion,
		"spec.runtime.crictlVersion":     s.Spec.Runtime.CrictlVersion,
		"spec.runtime.cniPluginsVersion": s.Spec.Runtime.CNIPluginsVersion,
	} {
		if !plainVerRe.MatchString(val) {
			errs = append(errs, fmt.Errorf("invalid %s %q (expected semver without leading v)", name, val))
		}
	}

	if !k8sSemverRe.MatchString(s.Spec.Kubernetes.Version) {
		errs = append(errs, fmt.Errorf("invalid spec.kubernetes.version %q (expected e.g. v1.37.4)", s.Spec.Kubernetes.Version))
	}

	for i, c := range s.Spec.Customizations {
		switch c.Type {
		case CustomizationOCI:
			if strings.TrimSpace(c.Image) == "" {
				errs = append(errs, fmt.Errorf("spec.customizations[%d].image is required for type=oci", i))
			}
		case CustomizationFile:
			if !strings.HasPrefix(c.Path, "/") {
				errs = append(errs, fmt.Errorf("spec.customizations[%d].path %q must be an absolute path", i, c.Path))
			}
		case CustomizationPackages:
			if len(c.Packages) == 0 {
				errs = append(errs, fmt.Errorf("spec.customizations[%d].packages must not be empty for type=packages", i))
			}
			if s.Spec.OS.Family == OSFamilyFlatcar {
				errs = append(errs, fmt.Errorf("spec.customizations[%d]: type=packages is not supported for immutable flatcar OS", i))
			}
		default:
			errs = append(errs, fmt.Errorf("spec.customizations[%d].type %q is unsupported (allowed: oci, file, packages)", i, c.Type))
		}
	}

	if len(s.Spec.Outputs) == 0 {
		errs = append(errs, errors.New("at least one entry in spec.outputs is required"))
	}

	for i, o := range s.Spec.Outputs {
		switch o.Type {
		case OutputTypeRaw, OutputTypeQCOW2, OutputTypeVHD, OutputTypeOVA, OutputTypeGCPTar, OutputTypeOCI, OutputTypeSysext, OutputTypeAWSAMI, OutputTypeRecipe:
		default:
			errs = append(errs, fmt.Errorf("spec.outputs[%d].type %q is unsupported", i, o.Type))
		}
		if strings.TrimSpace(o.Target) == "" {
			errs = append(errs, fmt.Errorf("spec.outputs[%d].target is required", i))
		}
		if o.Type == OutputTypeSysext && s.Spec.OS.Family == OSFamilyWindows {
			errs = append(errs, fmt.Errorf("spec.outputs[%d]: sysext output is not supported for windows", i))
		}
		for k := range o.Labels {
			if strings.TrimSpace(k) == "" {
				errs = append(errs, fmt.Errorf("spec.outputs[%d].labels contains an empty key", i))
			}
		}
	}

	return errors.Join(errs...)
}
