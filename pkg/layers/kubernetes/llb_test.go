package kubernetes

import (
	"context"
	"strings"
	"testing"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
)

func TestBuildLayersIndependentDigests(t *testing.T) {
	ctx := context.Background()

	spec1 := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "test1"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyUbuntu, Version: "24.04"},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.3"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeQCOW2, Target: "./out/a.qcow2"}},
		},
	}
	spec1.Default()

	spec2 := *spec1
	spec2.Spec.Kubernetes.Version = "v1.37.4"

	b1 := BuildLayers(spec1)
	b2 := BuildLayers(&spec2)

	rtDef1, err := buildkit.MarshalDef(ctx, b1.Runtime, "amd64")
	if err != nil {
		t.Fatalf("marshal runtime 1: %v", err)
	}
	rtDef2, err := buildkit.MarshalDef(ctx, b2.Runtime, "amd64")
	if err != nil {
		t.Fatalf("marshal runtime 2: %v", err)
	}
	if string(rtDef1.Def[len(rtDef1.Def)-1]) != string(rtDef2.Def[len(rtDef2.Def)-1]) {
		t.Fatalf("expected runtime LLB graph to remain identical when only Kubernetes version changes")
	}

	k8sDef1, err := buildkit.MarshalDef(ctx, b1.Kubernetes, "amd64")
	if err != nil {
		t.Fatalf("marshal k8s 1: %v", err)
	}
	k8sDef2, err := buildkit.MarshalDef(ctx, b2.Kubernetes, "amd64")
	if err != nil {
		t.Fatalf("marshal k8s 2: %v", err)
	}
	if string(k8sDef1.Def[len(k8sDef1.Def)-1]) == string(k8sDef2.Def[len(k8sDef2.Def)-1]) {
		t.Fatalf("expected Kubernetes LLB graph to change when Kubernetes version changes")
	}

	sysextDef, err := buildkit.MarshalDef(ctx, b1.SysextTree(spec1), "amd64")
	if err != nil {
		t.Fatalf("marshal sysext: %v", err)
	}
	if len(sysextDef.Def) == 0 {
		t.Fatalf("expected non-empty sysext LLB definition")
	}

	// Verify customization hook merges cleanly.
	spec1.Spec.Customizations = []v1alpha1.CustomizationSpec{
		{Type: v1alpha1.CustomizationFile, Path: "/etc/custom.conf", Mode: "0644", Content: "hello=1\n"},
	}
	merged, err := ApplyCustomizations(b1.MergedRootfsOverlay(), spec1)
	if err != nil {
		t.Fatalf("apply customizations: %v", err)
	}
	mergedDef, err := buildkit.MarshalDef(ctx, merged, "amd64")
	if err != nil {
		t.Fatalf("marshal merged: %v", err)
	}
	foundCustom := false
	for _, meta := range mergedDef.Metadata {
		if strings.Contains(meta.Description["llb.customname"], "/etc/custom.conf") {
			foundCustom = true
			break
		}
	}
	if !foundCustom {
		t.Fatalf("expected custom file step in LLB metadata")
	}
}

func TestRenderContainerdConfig(t *testing.T) {
	v3 := RenderContainerdConfig("2.4.3")
	for _, want := range []string{
		"version = 3",
		"io.containerd.cri.v1.images",
		"io.containerd.cri.v1.runtime",
		"registry.k8s.io/pause:3.10.2",
		"SystemdCgroup = true",
	} {
		if !strings.Contains(v3, want) {
			t.Errorf("expected %q in containerd v3 config:\n%s", want, v3)
		}
	}

	v2 := RenderContainerdConfig("1.7.36")
	if !strings.Contains(v2, "version = 2") || !strings.Contains(v2, "io.containerd.grpc.v1.cri") {
		t.Errorf("expected containerd v2 config for 1.7.x:\n%s", v2)
	}
}

func TestControlPlaneImagesAndPrepullOverlay(t *testing.T) {
	imgs := ControlPlaneImages("v1.37.4")
	if len(imgs) != 7 {
		t.Fatalf("expected 7 control-plane images, got %d: %v", len(imgs), imgs)
	}
	joined := strings.Join(imgs, "\n")
	for _, want := range []string{
		"registry.k8s.io/kube-apiserver:v1.37.4",
		"registry.k8s.io/etcd:3.7.0-0",
		"registry.k8s.io/coredns/coredns:v1.14.6",
		"registry.k8s.io/pause:3.10.2",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected control-plane image %q", want)
		}
	}

	st := PrepullOverlay("prepull", "k8s-v1.37.4-amd64.tar")
	def, err := buildkit.MarshalDef(context.Background(), st, "amd64")
	if err != nil || len(def.Def) == 0 {
		t.Fatalf("marshal PrepullOverlay failed: %v", err)
	}
}
