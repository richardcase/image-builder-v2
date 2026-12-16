package verify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
)

func TestGenerateSSHKeypair(t *testing.T) {
	privPath := filepath.Join(t.TempDir(), "keys", "id_ed25519")
	kp, err := GenerateSSHKeypair(privPath)
	if err != nil {
		t.Fatalf("GenerateSSHKeypair failed: %v", err)
	}

	info, err := os.Stat(kp.PrivateKeyPath)
	if err != nil {
		t.Fatalf("stat private key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("expected private key mode 0600, got %o", info.Mode().Perm())
	}

	if !strings.HasPrefix(kp.PublicKey, "ssh-ed25519 ") {
		t.Errorf("expected ssh-ed25519 public key, got %q", kp.PublicKey)
	}
	pubBytes, err := os.ReadFile(kp.PublicKeyPath)
	if err != nil {
		t.Fatalf("read public key file: %v", err)
	}
	if strings.TrimSpace(string(pubBytes)) != kp.PublicKey {
		t.Errorf("public key file mismatch")
	}
	if kp.Signer == nil {
		t.Fatalf("expected non-nil ssh.Signer")
	}
}

func TestRewriteKubeconfigServer(t *testing.T) {
	sample := `apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: dGVzdC1jYQ==
    server: https://192.168.100.10:6443
  name: kubernetes
contexts:
- context:
    cluster: kubernetes
    user: kubernetes-admin
  name: kubernetes-admin@kubernetes
current-context: kubernetes-admin@kubernetes
users:
- name: kubernetes-admin
  user:
    client-certificate-data: dGVzdC1jZXJ0
    client-key-data: dGVzdC1rZXk=
`
	rewritten, err := RewriteKubeconfigServer([]byte(sample), "https://127.0.0.1:16443")
	if err != nil {
		t.Fatalf("RewriteKubeconfigServer failed: %v", err)
	}

	cfg, err := clientcmd.Load(rewritten)
	if err != nil {
		t.Fatalf("reload rewritten kubeconfig: %v", err)
	}
	got := cfg.Clusters["kubernetes"].Server
	if got != "https://127.0.0.1:16443" {
		t.Fatalf("expected rewritten server https://127.0.0.1:16443, got %q", got)
	}
	if string(cfg.Clusters["kubernetes"].CertificateAuthorityData) != "test-ca" {
		t.Fatalf("expected CA data preserved")
	}
}

func TestClusterNodeSeedAndFlannelPatch(t *testing.T) {
	ud := renderClusterNodeUserData("cp-1", "192.168.100.10", "ubuntu", []string{"ssh-ed25519 AAAATest cp@test"})
	for _, want := range []string{
		"hostname: cp-1",
		"KUBELET_EXTRA_ARGS=--node-ip=192.168.100.10",
		"ssh-ed25519 AAAATest cp@test",
		"192.168.100.10 cp-1",
		"192.168.100.11 worker-1",
	} {
		if !strings.Contains(ud, want) {
			t.Errorf("expected %q in cluster user-data:\n%s", want, ud)
		}
	}

	netCfg := renderClusterNetplanConfig(cpWANMAC, cpClusterMAC, "192.168.100.10")
	if !strings.Contains(netCfg, cpWANMAC) || !strings.Contains(netCfg, cpClusterMAC) || !strings.Contains(netCfg, "192.168.100.10/24") {
		t.Errorf("unexpected netplan config:\n%s", netCfg)
	}

	sampleFlannel := `
  net-conf.json: |
    {
      "Network": "10.244.0.0/16",
      "Backend": {
        "Type": "vxlan"
      }
    }
        args:
        - --ip-masq
        - --kube-subnet-mgr
`
	patched, err := PatchFlannelManifest(sampleFlannel)
	if err != nil {
		t.Fatalf("PatchFlannelManifest failed: %v", err)
	}
	if !strings.Contains(patched, `"Type": "host-gw"`) || !strings.Contains(patched, "- --iface=eth1") {
		t.Fatalf("expected host-gw and --iface=eth1 in patched Flannel:\n%s", patched)
	}
}
