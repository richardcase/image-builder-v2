package verify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	diskpkg "github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

const (
	defaultControlPlaneIP = "192.168.100.10"
	defaultWorkerIP       = "192.168.100.11"
	defaultPodCIDR        = "10.244.0.0/16"

	cpWANMAC     = "52:54:00:10:00:01"
	cpClusterMAC = "52:54:00:20:00:01"
	wkWANMAC     = "52:54:00:10:00:02"
	wkClusterMAC = "52:54:00:20:00:02"

	flannelManifestURL = "https://github.com/flannel-io/flannel/releases/latest/download/kube-flannel.yml"
)

// ClusterOptions configures a 2-node (1 control-plane + 1 worker) rootless QEMU Kubernetes cluster test.
type ClusterOptions struct {
	DiskPath      string
	OSFamily      string
	Timeout       time.Duration
	KeepRunning   bool
	ExtraSSHKey   string // Optional extra public key path/inline to also authorize on both nodes
	SSHKeyOut     string // Optional path to write generated ed25519 private key (defaults to temp dir)
	KubeconfigOut string // Optional path to write generated host-usable kubeconfig (defaults to temp dir)
	LogWriter     io.Writer
	// OnReady is invoked while both VMs are still running after the cluster is healthy and verified,
	// allowing callers (such as Go acceptance tests) to run additional checks against KubeconfigPath and SSH.
	OnReady func(ctx context.Context, res *ClusterResult) error
}

// NodeStatus summarizes a Kubernetes node's observed readiness.
type NodeStatus struct {
	Name       string `json:"name"`
	Ready      bool   `json:"ready"`
	InternalIP string `json:"internalIP"`
	Version    string `json:"version"`
}

// ClusterResult summarizes the outcome of a 2-node Kubernetes cluster verification.
type ClusterResult struct {
	Passed            bool         `json:"passed"`
	Duration          string       `json:"duration"`
	OSFamily          string       `json:"osFamily"`
	ControlPlaneIP    string       `json:"controlPlaneIP"`
	WorkerIP          string       `json:"workerIP"`
	APIServerURL      string       `json:"apiServerURL"`
	SSHPrivateKeyPath string       `json:"sshPrivateKeyPath"`
	SSHPublicKeyPath  string       `json:"sshPublicKeyPath"`
	KubeconfigPath    string       `json:"kubeconfigPath"`
	ControlPlaneSSH   string       `json:"controlPlaneSSH"`
	WorkerSSH         string       `json:"workerSSH"`
	Nodes             []NodeStatus `json:"nodes"`
	CoreDNSReady      bool         `json:"coreDNSReady"`
	WorkerPodStatus   string       `json:"workerPodStatus"`
	WorkerPodLogs     string       `json:"workerPodLogs,omitempty"`
}

// GeneratedSSHKey holds an on-disk ephemeral ed25519 SSH keypair and its Go signer.
type GeneratedSSHKey struct {
	PrivateKeyPath string
	PublicKeyPath  string
	PublicKey      string
	Signer         ssh.Signer
}

// GenerateSSHKeypair generates an OpenSSH-format ed25519 keypair and saves it to disk
// (privateKeyPath with 0600, privateKeyPath+".pub" with 0644).
func GenerateSSHKeypair(privateKeyPath string) (*GeneratedSSHKey, error) {
	if err := os.MkdirAll(filepath.Dir(privateKeyPath), 0o755); err != nil {
		return nil, fmt.Errorf("create dir for SSH key %s: %w", privateKeyPath, err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 keypair: %w", err)
	}

	pemBlock, err := ssh.MarshalPrivateKey(priv, "image-builder-v2-acceptance")
	if err != nil {
		return nil, fmt.Errorf("marshal OpenSSH private key: %w", err)
	}
	privBytes := pem.EncodeToMemory(pemBlock)
	if err := os.WriteFile(privateKeyPath, privBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write private key %s: %w", privateKeyPath, err)
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("create ssh public key: %w", err)
	}
	pubStr := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	pubPath := privateKeyPath + ".pub"
	if err := os.WriteFile(pubPath, []byte(pubStr+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("write public key %s: %w", pubPath, err)
	}

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, fmt.Errorf("create ssh signer: %w", err)
	}

	return &GeneratedSSHKey{
		PrivateKeyPath: privateKeyPath,
		PublicKeyPath:  pubPath,
		PublicKey:      pubStr,
		Signer:         signer,
	}, nil
}

// RewriteKubeconfigServer parses a Kubernetes admin.conf and rewrites every cluster server URL
// to newServerURL (e.g. https://127.0.0.1:<port>) while preserving CA and client certificate data.
func RewriteKubeconfigServer(adminConf []byte, newServerURL string) ([]byte, error) {
	cfg, err := clientcmd.Load(adminConf)
	if err != nil {
		return nil, fmt.Errorf("parse admin.conf: %w", err)
	}
	if len(cfg.Clusters) == 0 {
		return nil, fmt.Errorf("admin.conf contains no clusters")
	}
	for _, cluster := range cfg.Clusters {
		cluster.Server = newServerURL
	}
	out, err := clientcmd.Write(*cfg)
	if err != nil {
		return nil, fmt.Errorf("serialize rewritten kubeconfig: %w", err)
	}
	return out, nil
}

// PatchFlannelManifest patches upstream kube-flannel.yml so Flannel binds to the private cluster
// interface (--iface=eth1) and uses host-gw L2 routing (no vxlan kernel module required).
func PatchFlannelManifest(manifest string) (string, error) {
	if !strings.Contains(manifest, "--kube-subnet-mgr") {
		return "", fmt.Errorf("flannel manifest missing expected --kube-subnet-mgr arg")
	}
	patched := strings.ReplaceAll(manifest, `"Type": "vxlan"`, `"Type": "host-gw"`)
	patched = strings.Replace(patched, "- --kube-subnet-mgr", "- --kube-subnet-mgr\n        - --iface=eth1", 1)
	return patched, nil
}

type vmHandle struct {
	name    string
	cmd     *exec.Cmd
	sshPort int
	waitCh  chan error
}

func (v *vmHandle) stop() {
	if v == nil || v.cmd == nil {
		return
	}
	if v.cmd.Process != nil {
		_ = v.cmd.Process.Kill()
	}
	<-v.waitCh
}

// VerifyClusterQEMU boots 1 control-plane VM (cp-1) and 1 worker VM (worker-1) in rootless QEMU/KVM,
// generates an on-disk SSH keypair and host-usable kubeconfig, bootstraps Kubernetes via kubeadm +
// Flannel host-gw, verifies both nodes reach Ready, and runs a cross-node DNS smoke Pod on worker-1.
func VerifyClusterQEMU(ctx context.Context, opts ClusterOptions) (*ClusterResult, error) {
	start := time.Now()
	logf := func(format string, args ...any) {
		if opts.LogWriter != nil {
			fmt.Fprintf(opts.LogWriter, "[cluster] "+format+"\n", args...)
		}
	}

	osFamily, err := ValidateBootOSFamily(opts.OSFamily)
	if err != nil {
		return nil, err
	}
	if osFamily == v1alpha1.OSFamilyFlatcar {
		return nil, fmt.Errorf("verify-cluster currently supports cloud-init images (ubuntu, bootc); flatcar ignition cluster support is planned")
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ovmfPath, err := findOVMFCode()
	if err != nil {
		return nil, err
	}
	absDisk, err := filepath.Abs(opts.DiskPath)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(absDisk); err != nil {
		return nil, fmt.Errorf("stat disk image %s: %w", absDisk, err)
	}

	tmpDir, err := os.MkdirTemp("", "ib-cluster-verify-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	// 1. Generate ephemeral SSH keypair on disk (plus optional extra user key).
	sshKeyPath := opts.SSHKeyOut
	if sshKeyPath == "" {
		sshKeyPath = filepath.Join(tmpDir, "id_ed25519")
	}
	keypair, err := GenerateSSHKeypair(sshKeyPath)
	if err != nil {
		return nil, err
	}
	logf("Generated SSH keypair: %s", keypair.PrivateKeyPath)

	authorizedKeys := []string{keypair.PublicKey}
	if strings.TrimSpace(opts.ExtraSSHKey) != "" {
		extra, err := resolveSSHPublicKey(opts.ExtraSSHKey, false)
		if err != nil {
			return nil, err
		}
		authorizedKeys = append(authorizedKeys, extra)
	}

	// 2. Allocate free localhost ports for cp-1 SSH, cp-1 API (6443), worker-1 SSH, and L2 cluster socket.
	cpSSHPort, err := pickFreePort()
	if err != nil {
		return nil, err
	}
	apiPort, err := pickFreePort()
	if err != nil {
		return nil, err
	}
	wkSSHPort, err := pickFreePort()
	if err != nil {
		return nil, err
	}
	clusterSockPort, err := pickFreePort()
	if err != nil {
		return nil, err
	}

	sshUser := defaultSSHUser(osFamily)
	kubeconfigPath := opts.KubeconfigOut
	if kubeconfigPath == "" {
		kubeconfigPath = filepath.Join(tmpDir, "kubeconfig")
	}

	// 3. Prepare disposable 8G qcow2 overlays & NoCloud CIDATA seed disks for cp-1 and worker-1.
	cpOverlay := filepath.Join(tmpDir, "cp-1.qcow2")
	wkOverlay := filepath.Join(tmpDir, "worker-1.qcow2")
	for _, ov := range []string{cpOverlay, wkOverlay} {
		if err := createResizedOverlay(ctx, absDisk, ov, "8G"); err != nil {
			return nil, err
		}
	}

	cpSeed := filepath.Join(tmpDir, "cp-1-cidata.img")
	wkSeed := filepath.Join(tmpDir, "worker-1-cidata.img")
	if err := createClusterNodeSeedDisk(cpSeed, "cp-1", defaultControlPlaneIP, cpWANMAC, cpClusterMAC, sshUser, authorizedKeys); err != nil {
		return nil, fmt.Errorf("create cp-1 seed disk: %w", err)
	}
	if err := createClusterNodeSeedDisk(wkSeed, "worker-1", defaultWorkerIP, wkWANMAC, wkClusterMAC, sshUser, authorizedKeys); err != nil {
		return nil, fmt.Errorf("create worker-1 seed disk: %w", err)
	}

	// 4. Launch cp-1 first (listening on L2 cluster socket), then worker-1 (connecting to it).
	logf("Starting cp-1 (ssh=127.0.0.1:%d, api=127.0.0.1:%d, clusterIP=%s)", cpSSHPort, apiPort, defaultControlPlaneIP)
	cpVM, err := startClusterVM(ctx, "cp-1", ovmfPath, cpOverlay, cpSeed, 2048,
		fmt.Sprintf("user,id=wan,hostfwd=tcp:127.0.0.1:%d-:22,hostfwd=tcp:127.0.0.1:%d-:6443", cpSSHPort, apiPort),
		cpWANMAC,
		fmt.Sprintf("socket,id=cluster,listen=127.0.0.1:%d", clusterSockPort),
		cpClusterMAC,
		cpSSHPort,
	)
	if err != nil {
		return nil, err
	}
	defer cpVM.stop()

	if err := waitForTCPPort(ctx, fmt.Sprintf("127.0.0.1:%d", clusterSockPort), 15*time.Second); err != nil {
		return nil, fmt.Errorf("cp-1 cluster socket listener did not open: %w", err)
	}

	logf("Starting worker-1 (ssh=127.0.0.1:%d, clusterIP=%s)", wkSSHPort, defaultWorkerIP)
	wkVM, err := startClusterVM(ctx, "worker-1", ovmfPath, wkOverlay, wkSeed, 2048,
		fmt.Sprintf("user,id=wan,hostfwd=tcp:127.0.0.1:%d-:22", wkSSHPort),
		wkWANMAC,
		fmt.Sprintf("socket,id=cluster,connect=127.0.0.1:%d", clusterSockPort),
		wkClusterMAC,
		wkSSHPort,
	)
	if err != nil {
		return nil, err
	}
	defer wkVM.stop()

	// Enforce overall cluster bootstrap timeout on setup & verification (separate from --keep-running).
	verifyCtx, cancelVerify := context.WithTimeout(ctx, timeout)
	defer cancelVerify()

	cpAddr := fmt.Sprintf("127.0.0.1:%d", cpSSHPort)
	wkAddr := fmt.Sprintf("127.0.0.1:%d", wkSSHPort)

	// 5. Wait for SSH + cloud-init completion on both VMs in parallel.
	logf("Waiting for SSH and cloud-init on cp-1 and worker-1...")
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, node := range []struct {
		name string
		addr string
	}{{"cp-1", cpAddr}, {"worker-1", wkAddr}} {
		wg.Add(1)
		go func(name, addr string) {
			defer wg.Done()
			if err := waitForSSHReady(verifyCtx, addr, sshUser, keypair.Signer); err != nil {
				errCh <- fmt.Errorf("%s SSH readiness failed: %w", name, err)
				return
			}
			// Wait until cloud-init finishes configuring /etc/default/kubelet and eth1.
			if _, err := runSSH(verifyCtx, addr, sshUser, keypair.Signer, "sudo cloud-init status --wait || true"); err != nil {
				errCh <- fmt.Errorf("%s cloud-init wait failed: %w", name, err)
				return
			}
		}(node.name, node.addr)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return nil, err
		}
	}
	logf("Both VMs are reachable via generated SSH keypair.")

	// 6. Verify private L2 cluster connectivity between cp-1 and worker-1 over eth1.
	if out, err := runSSH(verifyCtx, cpAddr, sshUser, keypair.Signer,
		fmt.Sprintf("ping -c 2 -W 3 %s", defaultWorkerIP)); err != nil {
		return nil, fmt.Errorf("L2 ping from cp-1 to worker-1 (%s) failed: %w\n%s", defaultWorkerIP, err, out)
	}
	logf("Verified L2 cluster network: cp-1 (%s) <-> worker-1 (%s)", defaultControlPlaneIP, defaultWorkerIP)

	// 6b. If pre-pulled control-plane images are baked into the image, verify containerd imported them before kubeadm init!
	if preloadOut, err := runSSH(verifyCtx, cpAddr, sshUser, keypair.Signer,
		`if [ -f /var/lib/image-builder/preloaded-images.tar ]; then sudo systemctl start image-builder-preload.service; sudo ctr -n k8s.io images ls -q | grep -c 'registry.k8s.io/'; fi`); err == nil && strings.TrimSpace(preloadOut) != "" {
		logf("Verified pre-pulled air-gap images already loaded in containerd on cp-1 before kubeadm init: %s images", strings.TrimSpace(preloadOut))
	}

	// 7. Bootstrap control plane with kubeadm init (including 127.0.0.1 SAN for host kubeconfig!).
	logf("Running kubeadm init on cp-1...")
	initCmd := fmt.Sprintf(
		"sudo kubeadm init --apiserver-advertise-address=%s --apiserver-cert-extra-sans=127.0.0.1,localhost --pod-network-cidr=%s --node-name=cp-1",
		defaultControlPlaneIP, defaultPodCIDR,
	)
	if out, err := runSSH(verifyCtx, cpAddr, sshUser, keypair.Signer, initCmd); err != nil {
		return nil, fmt.Errorf("kubeadm init on cp-1 failed: %w\n%s", err, out)
	}
	logf("kubeadm init succeeded on cp-1.")

	// 8. Fetch /etc/kubernetes/admin.conf and generate host-usable kubeconfig pointing to 127.0.0.1:<apiPort>.
	rawAdminConf, err := runSSH(verifyCtx, cpAddr, sshUser, keypair.Signer, "sudo cat /etc/kubernetes/admin.conf")
	if err != nil {
		return nil, fmt.Errorf("read /etc/kubernetes/admin.conf from cp-1: %w", err)
	}
	apiURL := fmt.Sprintf("https://127.0.0.1:%d", apiPort)
	hostKubeconfig, err := RewriteKubeconfigServer([]byte(rawAdminConf), apiURL)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(kubeconfigPath, hostKubeconfig, 0o600); err != nil {
		return nil, fmt.Errorf("write kubeconfig %s: %w", kubeconfigPath, err)
	}
	logf("Generated host kubeconfig: %s (server=%s)", kubeconfigPath, apiURL)

	// 9. Install Flannel CNI patched for host-gw over eth1.
	logf("Installing Flannel CNI (host-gw over eth1)...")
	flannelYAML, err := fetchAndPatchFlannel(verifyCtx)
	if err != nil {
		return nil, err
	}
	if out, err := runSSHWithStdin(verifyCtx, cpAddr, sshUser, keypair.Signer,
		"sudo kubectl --kubeconfig=/etc/kubernetes/admin.conf apply -f -", flannelYAML); err != nil {
		return nil, fmt.Errorf("apply Flannel CNI failed: %w\n%s", err, out)
	}

	// 10. Generate join command on cp-1 and join worker-1!
	joinCmd, err := runSSH(verifyCtx, cpAddr, sshUser, keypair.Signer,
		"sudo kubeadm token create --print-join-command")
	if err != nil {
		return nil, fmt.Errorf("generate kubeadm join command: %w", err)
	}
	joinCmd = strings.TrimSpace(joinCmd)
	logf("Joining worker-1 to control plane...")
	if out, err := runSSH(verifyCtx, wkAddr, sshUser, keypair.Signer,
		fmt.Sprintf("sudo %s --node-name=worker-1", joinCmd)); err != nil {
		return nil, fmt.Errorf("kubeadm join on worker-1 failed: %w\n%s", err, out)
	}
	logf("worker-1 joined cluster.")

	// 11. Connect directly from the host using the generated kubeconfig + k8s.io/client-go!
	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("load generated kubeconfig %s: %w", kubeconfigPath, err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes clientset: %w", err)
	}

	logf("Waiting for cp-1 and worker-1 to become Ready (via host kubeconfig)...")
	nodes, err := waitForNodesReady(verifyCtx, clientset, []string{"cp-1", "worker-1"})
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		logf("Node %s Ready=%v IP=%s Version=%s", n.Name, n.Ready, n.InternalIP, n.Version)
	}

	logf("Waiting for CoreDNS deployment to become Ready...")
	if err := waitForCoreDNSReady(verifyCtx, clientset); err != nil {
		return nil, err
	}

	// 12. Run cross-node workload & DNS verification Pod pinned to worker-1.
	logf("Scheduling smoke test Pod on worker-1 (verifying containerd + CNI + CoreDNS)...")
	podPhase, podLogs, err := runWorkerSmokePod(verifyCtx, clientset)
	if err != nil {
		return nil, err
	}
	logf("Worker smoke Pod succeeded!\n%s", strings.TrimSpace(podLogs))

	res := &ClusterResult{
		Passed:            true,
		Duration:          time.Since(start).Round(time.Millisecond).String(),
		OSFamily:          osFamily,
		ControlPlaneIP:    defaultControlPlaneIP,
		WorkerIP:          defaultWorkerIP,
		APIServerURL:      apiURL,
		SSHPrivateKeyPath: keypair.PrivateKeyPath,
		SSHPublicKeyPath:  keypair.PublicKeyPath,
		KubeconfigPath:    kubeconfigPath,
		ControlPlaneSSH:   fmt.Sprintf("ssh -i %s -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -p %d %s@127.0.0.1", keypair.PrivateKeyPath, cpSSHPort, sshUser),
		WorkerSSH:         fmt.Sprintf("ssh -i %s -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -p %d %s@127.0.0.1", keypair.PrivateKeyPath, wkSSHPort, sshUser),
		Nodes:             nodes,
		CoreDNSReady:      true,
		WorkerPodStatus:   podPhase,
		WorkerPodLogs:     strings.TrimSpace(podLogs),
	}

	if opts.OnReady != nil {
		if err := opts.OnReady(verifyCtx, res); err != nil {
			return res, fmt.Errorf("acceptance OnReady callback failed: %w", err)
		}
	}

	if opts.KeepRunning {
		logf("")
		logf("==> 2-Node Kubernetes cluster is READY and staying up (press Ctrl+C to stop both VMs)!")
		logf("==> Host kubeconfig:\n    export KUBECONFIG=%s\n    kubectl get nodes -o wide", res.KubeconfigPath)
		logf("==> SSH to cp-1:\n    %s", res.ControlPlaneSSH)
		logf("==> SSH to worker-1:\n    %s", res.WorkerSSH)
		logf("")
		<-ctx.Done()
		logf("Stopping cp-1 and worker-1 VMs and cleaning up...")
	}

	return res, nil
}

func createResizedOverlay(ctx context.Context, baseDisk, overlayPath, size string) error {
	backingFmt := "raw"
	if strings.HasSuffix(baseDisk, ".qcow2") {
		backingFmt = "qcow2"
	}
	if out, err := exec.CommandContext(ctx, "qemu-img", "create", "-f", "qcow2", "-b", baseDisk, "-F", backingFmt, overlayPath).CombinedOutput(); err != nil {
		return fmt.Errorf("create overlay %s: %w\n%s", overlayPath, err, string(out))
	}
	if out, err := exec.CommandContext(ctx, "qemu-img", "resize", overlayPath, size).CombinedOutput(); err != nil {
		return fmt.Errorf("resize overlay %s to %s: %w\n%s", overlayPath, size, err, string(out))
	}
	return nil
}

func startClusterVM(
	ctx context.Context,
	name, ovmfPath, overlayPath, seedPath string,
	memMB int,
	wanNetdev, wanMAC, clusterNetdev, clusterMAC string,
	sshPort int,
) (*vmHandle, error) {
	args := []string{
		"-m", fmt.Sprintf("%d", memMB),
		"-smp", "2",
		"-nographic",
		"-no-reboot",
		"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmfPath),
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio", overlayPath),
		"-drive", fmt.Sprintf("file=%s,format=raw,if=virtio,readonly=on", seedPath),
		"-netdev", wanNetdev,
		"-device", fmt.Sprintf("virtio-net-pci,netdev=wan,mac=%s", wanMAC),
		"-netdev", clusterNetdev,
		"-device", fmt.Sprintf("virtio-net-pci,netdev=cluster,mac=%s", clusterMAC),
	}

	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		_ = f.Close()
		args = append([]string{"-enable-kvm", "-cpu", "host"}, args...)
	} else {
		args = append([]string{"-cpu", "qemu64"}, args...)
	}

	cmd := exec.CommandContext(ctx, "qemu-system-x86_64", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start QEMU VM %s: %w", name, err)
	}

	waitCh := make(chan error, 1)
	go func() {
		// Drain serial console so QEMU never blocks.
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
		}
		waitCh <- cmd.Wait()
	}()

	return &vmHandle{
		name:    name,
		cmd:     cmd,
		sshPort: sshPort,
		waitCh:  waitCh,
	}, nil
}

func createClusterNodeSeedDisk(path, hostname, clusterIP, wanMAC, clusterMAC, sshUser string, pubKeys []string) error {
	const size int64 = 4 * 1024 * 1024
	d, err := diskfs.Create(path, size, diskfs.SectorSizeDefault)
	if err != nil {
		return err
	}
	defer d.Close()

	fs, err := d.CreateFilesystem(diskpkg.FilesystemSpec{
		Partition:   0,
		FSType:      filesystem.TypeFat32,
		VolumeLabel: "CIDATA",
	})
	if err != nil {
		return err
	}

	metaData := fmt.Sprintf("instance-id: ib-cluster-%s\nlocal-hostname: %s\n", hostname, hostname)
	userData := renderClusterNodeUserData(hostname, clusterIP, sshUser, pubKeys)
	netConfig := renderClusterNetplanConfig(wanMAC, clusterMAC, clusterIP)

	for name, content := range map[string]string{
		"/meta-data":      metaData,
		"/user-data":      userData,
		"/network-config": netConfig,
	} {
		f, err := fs.OpenFile(name, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte(content)); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func renderClusterNodeUserData(hostname, clusterIP, sshUser string, pubKeys []string) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString(fmt.Sprintf("hostname: %s\n", hostname))
	b.WriteString("manage_etc_hosts: true\n")
	b.WriteString("growpart:\n  mode: auto\n  devices: ['/']\nresize_rootfs: true\n")
	b.WriteString("ssh_pwauth: false\n")
	b.WriteString("users:\n")
	b.WriteString(fmt.Sprintf("  - name: %s\n", sshUser))
	b.WriteString("    shell: /bin/bash\n")
	b.WriteString("    groups: [sudo]\n")
	b.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
	b.WriteString("    lock_passwd: true\n")
	b.WriteString("    ssh_authorized_keys:\n")
	for _, k := range pubKeys {
		q, _ := json.Marshal(k)
		b.WriteString(fmt.Sprintf("      - %s\n", string(q)))
	}
	b.WriteString("write_files:\n")
	b.WriteString("  - path: /etc/default/kubelet\n")
	b.WriteString("    permissions: '0644'\n")
	b.WriteString("    content: |\n")
	b.WriteString(fmt.Sprintf("      KUBELET_EXTRA_ARGS=--node-ip=%s\n", clusterIP))
	b.WriteString("runcmd:\n")
	b.WriteString(fmt.Sprintf("  - echo '%s cp-1' >> /etc/hosts\n", defaultControlPlaneIP))
	b.WriteString(fmt.Sprintf("  - echo '%s worker-1' >> /etc/hosts\n", defaultWorkerIP))
	b.WriteString("  - modprobe overlay || true\n")
	b.WriteString("  - modprobe br_netfilter || true\n")
	b.WriteString("  - sysctl --system || true\n")
	b.WriteString("  - systemctl restart containerd || true\n")
	return b.String()
}

func renderClusterNetplanConfig(wanMAC, clusterMAC, clusterIP string) string {
	return fmt.Sprintf(`version: 2
ethernets:
  eth0:
    match:
      macaddress: %q
    set-name: eth0
    dhcp4: true
  eth1:
    match:
      macaddress: %q
    set-name: eth1
    dhcp4: false
    addresses:
      - %s/24
`, wanMAC, clusterMAC, clusterIP)
}

func waitForTCPPort(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for TCP %s", addr)
}

func waitForSSHReady(ctx context.Context, addr, user string, signer ssh.Signer) error {
	for {
		if _, err := runSSH(ctx, addr, user, signer, "true"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func runSSH(ctx context.Context, addr, user string, signer ssh.Signer, command string) (string, error) {
	return runSSHWithStdin(ctx, addr, user, signer, command, "")
}

func runSSHWithStdin(ctx context.Context, addr, user string, signer ssh.Signer, command, stdinData string) (string, error) {
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return "", err
	}
	client := ssh.NewClient(c, chans, reqs)
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	sess.Stdout = &stdoutBuf
	sess.Stderr = &stderrBuf
	if stdinData != "" {
		sess.Stdin = strings.NewReader(stdinData)
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(command)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return combineOut(stdoutBuf.String(), stderrBuf.String()), ctx.Err()
	case err := <-done:
		if err != nil {
			return combineOut(stdoutBuf.String(), stderrBuf.String()), err
		}
		// On success, return stdout cleanly (so commands like `cat admin.conf` or `print-join-command` aren't polluted by stderr).
		return stdoutBuf.String(), nil
	}
}

func combineOut(stdout, stderr string) string {
	switch {
	case stdout != "" && stderr != "":
		return stdout + "\n" + stderr
	case stderr != "":
		return stderr
	default:
		return stdout
	}
}

func fetchAndPatchFlannel(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, flannelManifestURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download Flannel manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download Flannel manifest: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return PatchFlannelManifest(string(body))
}

func waitForNodesReady(ctx context.Context, clientset *kubernetes.Clientset, expectedNames []string) ([]NodeStatus, error) {
	want := map[string]bool{}
	for _, n := range expectedNames {
		want[n] = true
	}

	for {
		list, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err == nil {
			var statuses []NodeStatus
			readyCount := 0
			for _, node := range list.Items {
				if !want[node.Name] {
					continue
				}
				isReady := false
				for _, cond := range node.Status.Conditions {
					if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
						isReady = true
						break
					}
				}
				ip := ""
				for _, a := range node.Status.Addresses {
					if a.Type == corev1.NodeInternalIP {
						ip = a.Address
						break
					}
				}
				statuses = append(statuses, NodeStatus{
					Name:       node.Name,
					Ready:      isReady,
					InternalIP: ip,
					Version:    node.Status.NodeInfo.KubeletVersion,
				})
				if isReady {
					readyCount++
				}
			}
			if readyCount == len(expectedNames) {
				return statuses, nil
			}
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("timed out waiting for nodes %v to become Ready: %w", expectedNames, ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

func waitForCoreDNSReady(ctx context.Context, clientset *kubernetes.Clientset) error {
	for {
		dep, err := clientset.AppsV1().Deployments("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err == nil && dep.Status.ReadyReplicas >= 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for CoreDNS deployment to become Ready: %w", ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

func runWorkerSmokePod(ctx context.Context, clientset *kubernetes.Clientset) (string, string, error) {
	podName := "acceptance-worker-smoke"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			NodeName:      "worker-1",
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{
				{
					Name:    "smoke",
					Image:   "docker.io/library/busybox:1.36",
					Command: []string{"sh", "-c", "nslookup kubernetes.default.svc.cluster.local && echo WORKER_SMOKE_OK"},
				},
			},
		},
	}

	if _, err := clientset.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return "", "", fmt.Errorf("create worker smoke Pod: %w", err)
	}

	for {
		cur, err := clientset.CoreV1().Pods("default").Get(ctx, podName, metav1.GetOptions{})
		if err == nil {
			switch cur.Status.Phase {
			case corev1.PodSucceeded:
				logs, _ := getPodLogs(ctx, clientset, "default", podName)
				if !strings.Contains(logs, "WORKER_SMOKE_OK") {
					return string(cur.Status.Phase), logs, fmt.Errorf("smoke Pod succeeded but missing WORKER_SMOKE_OK in logs: %s", logs)
				}
				return string(cur.Status.Phase), logs, nil
			case corev1.PodFailed:
				logs, _ := getPodLogs(ctx, clientset, "default", podName)
				return string(cur.Status.Phase), logs, fmt.Errorf("smoke Pod on worker-1 failed:\n%s", logs)
			}
		}

		select {
		case <-ctx.Done():
			logs, _ := getPodLogs(ctx, clientset, "default", podName)
			return "Timeout", logs, fmt.Errorf("timed out waiting for smoke Pod on worker-1: %w\nLogs:\n%s", ctx.Err(), logs)
		case <-time.After(3 * time.Second):
		}
	}
}

func getPodLogs(ctx context.Context, clientset *kubernetes.Clientset, ns, name string) (string, error) {
	rc, err := clientset.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return string(b), err
}
