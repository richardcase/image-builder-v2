package osbuilder_test

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/bootc"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/flatcar"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/ubuntu"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/windows"
)

func TestRegistryAndLLBGraphs(t *testing.T) {
	ctx := context.Background()

	reg := osbuilder.NewRegistry()
	ub := ubuntu.New()
	bc := bootc.New()
	fc := flatcar.New()
	win := windows.New()

	reg.Register(ub)
	reg.Register(bc)
	reg.Register(fc)
	reg.Register(win)

	if len(reg.Families()) != 4 {
		t.Fatalf("expected 4 registered OS builders, got %v", reg.Families())
	}

	// Ubuntu LLB graph
	ubSpec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "ub-test"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyUbuntu, Version: "24.04"},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeQCOW2, Target: "./out/ub.qcow2"}},
		},
	}
	ubSpec.Default()
	ubState, err := ub.BuildRootfsState(ubSpec, kubernetes.BuildLayers(ubSpec))
	if err != nil {
		t.Fatalf("ubuntu BuildRootfsState: %v", err)
	}
	if def, err := buildkit.MarshalDef(ctx, ubState, "amd64"); err != nil || len(def.Def) == 0 {
		t.Fatalf("marshal ubuntu LLB failed: %v", err)
	}

	// Bootc LLB graph
	bcSpec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "bc-test"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyBootc, Version: "centos-stream9"},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeOCI, Target: "./out/bc.oci.tar"}},
		},
	}
	bcSpec.Default()
	bcState, baseRef, err := bc.BuildBootcState(bcSpec, kubernetes.BuildLayers(bcSpec))
	if err != nil {
		t.Fatalf("bootc BuildBootcState: %v", err)
	}
	if baseRef != "quay.io/centos-bootc/centos-bootc:stream9" {
		t.Fatalf("unexpected bootc baseRef %q", baseRef)
	}
	if def, err := buildkit.MarshalDef(ctx, bcState, "amd64"); err != nil || len(def.Def) == 0 {
		t.Fatalf("marshal bootc LLB failed: %v", err)
	}

	// Flatcar sysext LLB graph
	fcSpec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "fc-test"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyFlatcar, Version: "stable"},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeSysext, Target: "./out/k8s.raw"}},
		},
	}
	fcSpec.Default()
	fcState, err := fc.BuildSysextState(fcSpec, kubernetes.BuildLayers(fcSpec))
	if err != nil {
		t.Fatalf("flatcar BuildSysextState: %v", err)
	}
	if def, err := buildkit.MarshalDef(ctx, fcState, "amd64"); err != nil || len(def.Def) == 0 {
		t.Fatalf("marshal flatcar LLB failed: %v", err)
	}

	// Windows OSBuilder contract: aws-ami renders recipes for EC2 Image Builder; local qcow2 returns ErrWindowsNotImplemented.
	winSpec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "win-test"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyWindows, Version: "2022"},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeAWSAMI, Target: "us-east-1"}},
		},
	}
	winSpec.Default()
	winRes, err := win.Build(ctx, osbuilder.BuildDeps{WorkDir: t.TempDir()}, winSpec)
	if err != nil || winRes.PrimaryKind != osbuilder.ArtifactRecipeDir {
		t.Fatalf("expected windows aws-ami build to return recipe dir, got res=%+v err=%v", winRes, err)
	}
	winSpec.Spec.Outputs = []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeQCOW2, Target: "./out/win.qcow2"}}
	_, err = win.Build(ctx, osbuilder.BuildDeps{WorkDir: t.TempDir()}, winSpec)
	if !errors.Is(err, windows.ErrWindowsNotImplemented) {
		t.Fatalf("expected ErrWindowsNotImplemented for qcow2, got %v", err)
	}
}
