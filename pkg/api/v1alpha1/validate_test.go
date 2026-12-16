package v1alpha1

import (
	"strings"
	"testing"
)

func TestParseValidSpecs(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "ubuntu-minimal-defaults",
			yaml: `
metadata:
  name: ubuntu-test
spec:
  os:
    family: ubuntu
    version: "24.04"
  kubernetes:
    version: v1.37.4
  outputs:
    - type: qcow2
      target: ./out/ubuntu.qcow2
`,
		},
		{
			name: "bootc-oci",
			yaml: `
apiVersion: imagebuilder.x-k8s.io/v1alpha1
kind: ImageBuildSpec
metadata:
  name: centos-bootc
spec:
  os:
    family: bootc
    version: centos-stream9
    arch: arm64
  kubernetes:
    version: v1.37.4
  outputs:
    - type: oci
      target: ./out/centos-bootc.oci.tar
`,
		},
		{
			name: "flatcar-sysext",
			yaml: `
metadata:
  name: flatcar-k8s
spec:
  os:
    family: flatcar
    version: stable
  kubernetes:
    version: v1.37.4
  outputs:
    - type: sysext
      target: ./out/kubernetes.raw
`,
		},
		{
			name: "windows-valid-schema",
			yaml: `
metadata:
  name: win-2022
spec:
  os:
    family: windows
    version: "2022"
  kubernetes:
    version: v1.37.4
  outputs:
    - type: aws-ami
      target: us-east-1
`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if spec.APIVersion != APIVersionV1Alpha1 {
				t.Errorf("expected default apiVersion, got %q", spec.APIVersion)
			}
			if spec.Spec.OS.BootMode != BootModeUEFI {
				t.Errorf("expected default bootMode uefi, got %q", spec.Spec.OS.BootMode)
			}
		})
	}
}

func TestParseInvalidSpecs(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "bad-k8s-version",
			yaml: `
metadata:
  name: bad
spec:
  os:
    family: ubuntu
    version: "24.04"
  kubernetes:
    version: "1.37.4"
  outputs:
    - type: raw
      target: ./out/a.raw
`,
			wantErr: "spec.kubernetes.version",
		},
		{
			name: "flatcar-packages-disallowed",
			yaml: `
metadata:
  name: bad-flatcar
spec:
  os:
    family: flatcar
    version: stable
  kubernetes:
    version: v1.37.4
  customizations:
    - type: packages
      packages: ["vim"]
  outputs:
    - type: sysext
      target: ./out/k8s.raw
`,
			wantErr: "immutable flatcar",
		},
		{
			name: "windows-sysext-disallowed",
			yaml: `
metadata:
  name: bad-win
spec:
  os:
    family: windows
    version: "2022"
  kubernetes:
    version: v1.37.4
  outputs:
    - type: sysext
      target: ./out/k8s.raw
`,
			wantErr: "sysext output is not supported for windows",
		},
		{
			name: "missing-outputs",
			yaml: `
metadata:
  name: no-outputs
spec:
  os:
    family: ubuntu
    version: "24.04"
  kubernetes:
    version: v1.37.4
`,
			wantErr: "spec.outputs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}
