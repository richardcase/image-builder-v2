package verify

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

func TestInspectBootcOCITar(t *testing.T) {
	tmp := t.TempDir()
	layerTar := filepath.Join(tmp, "layer.tar")
	ociTar := filepath.Join(tmp, "bootc.oci.tar")

	// Build a minimal valid bootc-like OCI layer tarball.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := map[string]string{
		"usr/bin/kubelet":                                  "bin",
		"usr/bin/kubeadm":                                  "bin",
		"usr/bin/kubectl":                                  "bin",
		"usr/bin/containerd":                               "bin",
		"usr/bin/runc":                                     "bin",
		"usr/bin/crictl":                                   "bin",
		"usr/lib/systemd/system/kubelet.service":           "[Unit]\n",
		"usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf": "[Service]\n",
		"usr/lib/systemd/system/containerd.service":        "[Unit]\n",
		"usr/lib/tmpfiles.d/cni.conf":                      "L+ /opt/cni/bin - - - - /usr/libexec/cni\n",
		"etc/containerd/config.toml":                       "version = 3\nSystemdCgroup = true\n",
		"etc/sysctl.d/99-kubernetes-cri.conf":              "net.ipv4.ip_forward = 1\n",
		"etc/modules-load.d/k8s.conf":                      "overlay\n",
	}
	for p, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: p, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layerTar, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	layer, err := tarball.LayerFromFile(layerTar)
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.Architecture = "amd64"
	cf.OS = "linux"
	cf.Config.Labels = map[string]string{"containers.bootc": "1"}
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}

	tag, _ := name.NewTag("image-builder.x-k8s.io/test:latest")
	if err := tarball.WriteToFile(ociTar, tag, img); err != nil {
		t.Fatal(err)
	}

	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "bootc-inspect-test"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyBootc, Version: "centos-stream9", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
		},
	}
	spec.Default()

	report, err := InspectArtifact(context.Background(), ociTar, spec)
	if err != nil {
		t.Fatalf("InspectArtifact failed: %v", err)
	}
	if !report.Passed() {
		t.Fatalf("expected all inspect checks to pass, got: %+v", report.Checks)
	}
}

func TestCreateCloudInitSeedDisk(t *testing.T) {
	seed := filepath.Join(t.TempDir(), "cidata.img")
	if err := createCloudInitSeedDisk(seed, "ubuntu", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test@local", true); err != nil {
		t.Fatalf("createCloudInitSeedDisk failed: %v", err)
	}
	info, err := os.Stat(seed)
	if err != nil || info.Size() != 4*1024*1024 {
		t.Fatalf("unexpected seed disk size: %v %v", info, err)
	}

	udKeep := renderCloudInitUserData("ubuntu", "ssh-ed25519 AAAATest user@host", true)
	if !bytes.Contains([]byte(udKeep), []byte("ssh_authorized_keys:")) || !bytes.Contains([]byte(udKeep), []byte("ssh-ed25519 AAAATest user@host")) {
		t.Fatalf("expected ssh_authorized_keys in cloud-init user-data:\n%s", udKeep)
	}
	if bytes.Contains([]byte(udKeep), []byte("poweroff")) {
		t.Fatalf("did not expect poweroff when keepRunning=true:\n%s", udKeep)
	}

	udStop := renderCloudInitUserData("ubuntu", "", false)
	if !bytes.Contains([]byte(udStop), []byte("poweroff")) {
		t.Fatalf("expected poweroff when keepRunning=false:\n%s", udStop)
	}
}

func TestValidateBootOSFamilyAndFlatcarIgnition(t *testing.T) {
	for _, valid := range []string{"", "ubuntu", "bootc", "flatcar"} {
		got, err := ValidateBootOSFamily(valid)
		if err != nil {
			t.Fatalf("ValidateBootOSFamily(%q) unexpected error: %v", valid, err)
		}
		if valid == "" && got != "ubuntu" {
			t.Fatalf("expected default os ubuntu, got %q", got)
		}
	}
	if _, err := ValidateBootOSFamily("windows"); err == nil {
		t.Fatalf("expected error for unsupported verify-boot os=windows")
	}

	ignPath := filepath.Join(t.TempDir(), "verify.ign")
	if err := createFlatcarIgnition(ignPath, "core", "ssh-ed25519 AAAATest core@host", true); err != nil {
		t.Fatalf("createFlatcarIgnition failed: %v", err)
	}
	data, err := os.ReadFile(ignPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("IB_VERIFY_DONE")) {
		t.Fatalf("expected IB_VERIFY_DONE marker in ignition config")
	}
	if !bytes.Contains(data, []byte("ssh-ed25519 AAAATest core@host")) {
		t.Fatalf("expected sshAuthorizedKeys in ignition config")
	}
	if bytes.Contains(data, []byte("poweroff")) {
		t.Fatalf("did not expect poweroff in ignition config when keepRunning=true")
	}
}

func TestResolveSSHPublicKeyAndPort(t *testing.T) {
	inline := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIInlineKey dev@host"
	got, err := resolveSSHPublicKey(inline, false)
	if err != nil || got != inline {
		t.Fatalf("inline key resolve failed: got=%q err=%v", got, err)
	}

	keyFile := filepath.Join(t.TempDir(), "id_test.pub")
	if err := os.WriteFile(keyFile, []byte(inline+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = resolveSSHPublicKey(keyFile, false)
	if err != nil || got != inline {
		t.Fatalf("file key resolve failed: got=%q err=%v", got, err)
	}

	if _, err := resolveSSHPublicKey("/nonexistent/key.pub", false); err == nil {
		t.Fatalf("expected error for missing key file")
	}

	port, err := pickFreePort()
	if err != nil || port <= 0 {
		t.Fatalf("pickFreePort failed: port=%d err=%v", port, err)
	}
}
