package sbom

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

func TestGenerateAndWriteSPDX(t *testing.T) {
	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "capi-ubuntu-2404"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyUbuntu, Version: "24.04", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4", PrepullImages: true},
		},
	}
	spec.Default()

	outPath := filepath.Join(t.TempDir(), "ubuntu.qcow2.spdx.json")
	err := WriteSPDXFile(Input{
		Spec:           spec,
		ArtifactPath:   "./out/ubuntu-2404-v1.37.4.qcow2",
		ArtifactSHA256: "deadbeef",
		PrepulledImgs:  []string{"registry.k8s.io/kube-apiserver:v1.37.4", "registry.k8s.io/pause:3.10.2"},
		OSPackages:     ParseOSPackageList("systemd 255.4-1ubuntu8\ncloud-init 26.2\n"),
	}, outPath)
	if err != nil {
		t.Fatalf("WriteSPDXFile failed: %v", err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal SPDX JSON: %v", err)
	}
	if doc.SPDXVersion != "SPDX-2.3" {
		t.Fatalf("expected SPDX-2.3, got %q", doc.SPDXVersion)
	}
	// Root + OS + 3 k8s bins + 4 runtime bins + 2 prepulled images + 2 OS pkgs = 13 packages
	if len(doc.Packages) != 13 {
		t.Fatalf("expected 13 SPDX packages, got %d", len(doc.Packages))
	}
	if !strings.Contains(string(raw), "pkg:generic/kubernetes-kubelet@v1.37.4") {
		t.Errorf("expected kubernetes-kubelet PURL in SPDX JSON")
	}
	if !strings.Contains(string(raw), "pkg:deb/ubuntu/systemd@255.4-1ubuntu8") {
		t.Errorf("expected dpkg PURL in SPDX JSON")
	}
}
