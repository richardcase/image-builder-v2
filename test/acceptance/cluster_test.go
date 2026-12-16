//go:build acceptance

package acceptance

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/verify"
)

func TestTwoNodeKubernetesClusterAcceptance(t *testing.T) {
	diskPath := os.Getenv("ACCEPTANCE_DISK")
	if diskPath == "" {
		diskPath = filepath.Join("..", "..", "out", "ubuntu-2404-v1.37.4.qcow2")
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Fatalf("acceptance disk image %q not found (run `./bin/image-builder build -f examples/ubuntu-2404-qemu.yaml` first or set ACCEPTANCE_DISK): %v", diskPath, err)
	}

	artifactDir := os.Getenv("ACCEPTANCE_ARTIFACT_DIR")
	if artifactDir == "" {
		artifactDir = t.TempDir()
	}
	sshKeyOut := filepath.Join(artifactDir, "id_ed25519")
	kubeconfigOut := filepath.Join(artifactDir, "kubeconfig")

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	var verifiedViaKubeconfig bool

	res, err := verify.VerifyClusterQEMU(ctx, verify.ClusterOptions{
		DiskPath:      diskPath,
		OSFamily:      v1alpha1.OSFamilyUbuntu,
		Timeout:       10 * time.Minute,
		SSHKeyOut:     sshKeyOut,
		KubeconfigOut: kubeconfigOut,
		LogWriter:     os.Stderr,
		OnReady: func(ctx context.Context, res *verify.ClusterResult) error {
			// Verify generated SSH private key exists on disk with 0600 permissions.
			keyInfo, err := os.Stat(res.SSHPrivateKeyPath)
			if err != nil {
				t.Errorf("stat generated SSH private key %s: %v", res.SSHPrivateKeyPath, err)
				return err
			}
			if keyInfo.Mode().Perm() != 0o600 {
				t.Errorf("expected SSH private key permissions 0600, got %o", keyInfo.Mode().Perm())
			}

			// Verify generated host kubeconfig exists on disk and works directly with k8s.io/client-go.
			kcInfo, err := os.Stat(res.KubeconfigPath)
			if err != nil {
				t.Errorf("stat generated kubeconfig %s: %v", res.KubeconfigPath, err)
				return err
			}
			if kcInfo.Mode().Perm() != 0o600 {
				t.Errorf("expected kubeconfig permissions 0600, got %o", kcInfo.Mode().Perm())
			}

			restCfg, err := clientcmd.BuildConfigFromFlags("", res.KubeconfigPath)
			if err != nil {
				t.Errorf("load host kubeconfig %s: %v", res.KubeconfigPath, err)
				return err
			}
			clientset, err := kubernetes.NewForConfig(restCfg)
			if err != nil {
				t.Errorf("build kubernetes client from host kubeconfig: %v", err)
				return err
			}

			nodeList, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Errorf("list nodes via host kubeconfig: %v", err)
				return err
			}
			if len(nodeList.Items) != 2 {
				t.Errorf("expected 2 cluster nodes (cp-1 + worker-1), got %d", len(nodeList.Items))
			}

			readyNodes := map[string]bool{}
			for _, n := range nodeList.Items {
				if !strings.HasPrefix(n.Status.NodeInfo.KubeletVersion, "v1.37.") {
					t.Errorf("expected node %s kubelet version v1.37.x, got %q", n.Name, n.Status.NodeInfo.KubeletVersion)
				}
				for _, cond := range n.Status.Conditions {
					if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
						readyNodes[n.Name] = true
					}
				}
			}
			if !readyNodes["cp-1"] || !readyNodes["worker-1"] {
				t.Errorf("expected both cp-1 and worker-1 Ready via host kubeconfig, got %v", readyNodes)
			}

			verifiedViaKubeconfig = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("VerifyClusterQEMU failed: %v", err)
	}

	if !res.Passed {
		t.Fatalf("expected cluster verification Passed=true")
	}
	if !verifiedViaKubeconfig {
		t.Fatalf("expected OnReady host kubeconfig verification callback to run")
	}
	if !res.CoreDNSReady {
		t.Errorf("expected CoreDNSReady=true")
	}
	if res.WorkerPodStatus != "Succeeded" {
		t.Errorf("expected WorkerPodStatus=Succeeded, got %q", res.WorkerPodStatus)
	}
	if !strings.Contains(res.WorkerPodLogs, "WORKER_SMOKE_OK") {
		t.Errorf("expected WORKER_SMOKE_OK in worker pod logs, got %q", res.WorkerPodLogs)
	}

	t.Logf("2-node Kubernetes acceptance test PASSED in %s (cp-1=%s, worker-1=%s, api=%s)",
		res.Duration, res.ControlPlaneIP, res.WorkerIP, res.APIServerURL)
}
