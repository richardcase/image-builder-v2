package windows

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

// ErrWindowsNotImplemented is returned by the Phase 1 Windows stub while preserving the
// OSBuilder contract for Phase 2 (Azure Image Builder / EC2 Image Builder / QEMU-WinRM).
var ErrWindowsNotImplemented = errors.New("windows OSBuilder is planned for Phase 2 (see docs/proposals/20261215-buildkit-go-image-builder.md#future-windows-strategy)")

// Builder is the reserved OSBuilder contract for Windows Server node images.
type Builder struct{}

func New() *Builder { return &Builder{} }

func (b *Builder) Family() string { return v1alpha1.OSFamilyWindows }

func (b *Builder) Validate(spec *v1alpha1.ImageBuildSpec) error {
	switch spec.Spec.OS.Version {
	case "2019", "2022", "2025":
	default:
		return fmt.Errorf("unsupported windows version %q (supported: 2019, 2022, 2025)", spec.Spec.OS.Version)
	}
	for i, o := range spec.Spec.Outputs {
		if o.Type == v1alpha1.OutputTypeSysext {
			return fmt.Errorf("spec.outputs[%d]: sysext output is not supported for windows", i)
		}
	}
	return nil
}

func (b *Builder) Build(_ context.Context, _ osbuilder.BuildDeps, spec *v1alpha1.ImageBuildSpec) (*osbuilder.BuildResult, error) {
	if err := b.Validate(spec); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("build windows %s (%s): %w", spec.Spec.OS.Version, spec.Spec.OS.Arch, ErrWindowsNotImplemented)
}
