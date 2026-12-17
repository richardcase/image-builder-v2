package verify

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	diskfs "github.com/diskfs/go-diskfs"
	diskpkg "github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

// BootOptions configures a headless QEMU/EDK2 boot verification (and optional interactive SSH session).
type BootOptions struct {
	DiskPath    string
	OSFamily    string
	Firmware    string // "uefi" (default) or "bios" (Legacy SeaBIOS, simulates AWS Non-Nitro Xen HVM)
	Timeout     time.Duration
	KeepRunning bool
	SSHKey      string // Path to public key file (supports ~/) or inline public key ("ssh-ed25519 ...")
	SSHUser     string // Defaults per OS family: ubuntu / core / cloud-user
	SSHPort     int    // Localhost TCP port forwarded to guest:22 (default 2222; 0 = auto free port)
	LogWriter   io.Writer
}

// BootResult captures the outcome of a headless QEMU/OVMF smoke-boot verification.
type BootResult struct {
	Passed            bool
	OSFamily          string
	ContainerdStatus  string
	KubeadmVersion    string
	KubeletVersion    string
	SSHPort           int    `json:",omitempty"`
	SSHCommand        string `json:",omitempty"`
	ConsoleLogSnippet string
}

// ValidateBootOSFamily ensures the requested verify-boot --os value is supported.
func ValidateBootOSFamily(osFamily string) (string, error) {
	if osFamily == "" {
		return v1alpha1.OSFamilyUbuntu, nil
	}
	switch osFamily {
	case v1alpha1.OSFamilyUbuntu, v1alpha1.OSFamilyBootc, v1alpha1.OSFamilyFlatcar:
		return osFamily, nil
	default:
		return "", fmt.Errorf("unsupported --os %q for verify-boot (supported: ubuntu, bootc, flatcar)", osFamily)
	}
}

func defaultSSHUser(osFamily string) string {
	switch osFamily {
	case v1alpha1.OSFamilyFlatcar:
		return "core"
	case v1alpha1.OSFamilyBootc:
		return "cloud-user"
	default:
		return "ubuntu"
	}
}

// VerifyBootQEMU boots a qcow2 or raw UEFI disk image headless in qemu-system-x86_64 with EDK2/OVMF
// and OS-appropriate provisioning (NoCloud cloud-init seed for ubuntu/bootc, Ignition fw_cfg for flatcar),
// asserting containerd is active and kubeadm/kubelet work.
// When opts.KeepRunning is true, the VM remains running with SSH forwarded until ctx is cancelled (Ctrl+C)
// or the guest shuts itself down.
func VerifyBootQEMU(ctx context.Context, opts BootOptions) (*BootResult, error) {
	osFamily, err := ValidateBootOSFamily(opts.OSFamily)
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	firmware := strings.ToLower(strings.TrimSpace(opts.Firmware))
	if firmware == "" {
		firmware = "uefi"
	}
	var ovmfPath string
	switch firmware {
	case "uefi":
		ovmfPath, err = findOVMFCode()
		if err != nil {
			return nil, err
		}
	case "bios":
		// Use QEMU's built-in SeaBIOS Legacy BIOS firmware (no pflash UEFI).
	default:
		return nil, fmt.Errorf("unsupported --firmware %q (supported: uefi, bios)", opts.Firmware)
	}

	sshUser := opts.SSHUser
	if sshUser == "" {
		sshUser = defaultSSHUser(osFamily)
	}

	enableSSH := opts.KeepRunning || strings.TrimSpace(opts.SSHKey) != ""
	var sshPubKey string
	var sshPort int
	if enableSSH {
		sshPubKey, err = resolveSSHPublicKey(opts.SSHKey, opts.KeepRunning)
		if err != nil {
			return nil, err
		}
		sshPort = opts.SSHPort
		if sshPort == 0 {
			sshPort, err = pickFreePort()
			if err != nil {
				return nil, fmt.Errorf("pick free localhost SSH port: %w", err)
			}
		}
	}

	tmpDir, err := os.MkdirTemp("", "ib-qemu-verify-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	// Create a disposable qcow2 overlay so we never mutate the user's built image!
	overlayDisk := filepath.Join(tmpDir, "overlay.qcow2")
	absDisk, err := filepath.Abs(opts.DiskPath)
	if err != nil {
		return nil, err
	}
	backingFmt := "raw"
	if strings.HasSuffix(opts.DiskPath, ".qcow2") {
		backingFmt = "qcow2"
	}
	if out, err := exec.CommandContext(ctx, "qemu-img", "create", "-f", "qcow2", "-b", absDisk, "-F", backingFmt, overlayDisk).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("create disposable qcow2 overlay: %w\n%s", err, string(out))
	}

	netdevArg := "user,id=net0"
	if enableSSH {
		netdevArg = fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort)
	}

	args := []string{
		"-m", "2048",
		"-smp", "2",
		"-nographic",
		"-no-reboot",
		"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio", overlayDisk),
		"-netdev", netdevArg,
		"-device", "virtio-net-pci,netdev=net0",
	}
	if firmware == "uefi" {
		args = append(args, "-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmfPath))
	}

	if osFamily == v1alpha1.OSFamilyFlatcar {
		ignPath := filepath.Join(tmpDir, "verify.ign")
		if err := createFlatcarIgnition(ignPath, sshUser, sshPubKey, opts.KeepRunning); err != nil {
			return nil, fmt.Errorf("create flatcar ignition config: %w", err)
		}
		args = append(args, "-fw_cfg", fmt.Sprintf("name=opt/org.flatcar-linux/config,file=%s", ignPath))
	} else {
		// Build a NoCloud seed FAT32 disk labeled "CIDATA" in pure Go via go-diskfs!
		seedDisk := filepath.Join(tmpDir, "cidata.img")
		if err := createCloudInitSeedDisk(seedDisk, sshUser, sshPubKey, opts.KeepRunning); err != nil {
			return nil, fmt.Errorf("create cloud-init seed disk: %w", err)
		}
		args = append(args, "-drive", fmt.Sprintf("file=%s,format=raw,if=virtio,readonly=on", seedDisk))
	}

	// Use KVM acceleration if available on host; fall back to TCG cleanly.
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err == nil {
		_ = f.Close()
		args = append([]string{"-enable-kvm", "-cpu", "host"}, args...)
	} else {
		args = append([]string{"-cpu", "qemu64"}, args...)
	}

	// Bind QEMU lifetime to parent ctx (Ctrl+C), NOT the boot timeout, so --keep-running stays alive!
	cmd := exec.CommandContext(ctx, "qemu-system-x86_64", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start qemu-system-x86_64: %w", err)
	}

	// Ensure QEMU is always terminated on return.
	stopQEMU := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}

	res := &BootResult{OSFamily: osFamily}
	if enableSSH {
		res.SSHPort = sshPort
		res.SSHCommand = fmt.Sprintf("ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -p %d %s@127.0.0.1", sshPort, sshUser)
	}

	// Stream console lines in a goroutine so we can enforce boot timeout cleanly and continue
	// draining stdout when KeepRunning is enabled.
	lineCh := make(chan string, 256)
	go func() {
		defer close(lineCh)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			lineCh <- strings.TrimSpace(scanner.Text())
		}
	}()

	bootTimer := time.NewTimer(timeout)
	defer bootTimer.Stop()

	var lines []string
	doneFound := false

	for !doneFound {
		select {
		case <-ctx.Done():
			stopQEMU()
			return res, ctx.Err()
		case <-bootTimer.C:
			stopQEMU()
			if len(lines) > 40 {
				lines = lines[len(lines)-40:]
			}
			res.ConsoleLogSnippet = strings.Join(lines, "\n")
			return res, fmt.Errorf("QEMU smoke boot did not reach IB_VERIFY_DONE within %s\nLast console lines:\n%s", timeout, res.ConsoleLogSnippet)
		case line, ok := <-lineCh:
			if !ok {
				goto bootFinished
			}
			lines = append(lines, line)
			if opts.LogWriter != nil && (strings.HasPrefix(line, "IB_VERIFY_") || strings.Contains(line, "cloud-init") || strings.Contains(line, "Welcome to")) {
				fmt.Fprintln(opts.LogWriter, "[qemu]", line)
			}
			if strings.Contains(line, "IB_VERIFY_CONTAINERD=") {
				res.ContainerdStatus = extractMarker(line, "IB_VERIFY_CONTAINERD=")
			}
			if strings.Contains(line, "IB_VERIFY_KUBEADM=") {
				res.KubeadmVersion = extractMarker(line, "IB_VERIFY_KUBEADM=")
			}
			if strings.Contains(line, "IB_VERIFY_KUBELET=") {
				res.KubeletVersion = extractMarker(line, "IB_VERIFY_KUBELET=")
			}
			if strings.Contains(line, "IB_VERIFY_DONE") {
				doneFound = true
			}
		}
	}

bootFinished:
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	res.ConsoleLogSnippet = strings.Join(lines, "\n")

	if !doneFound {
		stopQEMU()
		return res, fmt.Errorf("QEMU exited before reaching IB_VERIFY_DONE\nLast console lines:\n%s", res.ConsoleLogSnippet)
	}

	res.Passed = res.ContainerdStatus == "active" && res.KubeadmVersion != "" && res.KubeletVersion != ""
	if !res.Passed {
		stopQEMU()
		return res, fmt.Errorf("QEMU smoke boot checks failed: containerd=%q kubeadm=%q kubelet=%q",
			res.ContainerdStatus, res.KubeadmVersion, res.KubeletVersion)
	}

	if !opts.KeepRunning {
		stopQEMU()
		return res, nil
	}

	// KeepRunning mode: announce SSH access and wait until Ctrl+C or guest shutdown.
	if opts.LogWriter != nil {
		fmt.Fprintf(opts.LogWriter, "\n==> Boot verification passed! (containerd=%s, kubeadm=%s, kubelet=%s)\n",
			res.ContainerdStatus, res.KubeadmVersion, res.KubeletVersion)
		fmt.Fprintf(opts.LogWriter, "==> VM is running on a disposable overlay (press Ctrl+C to stop and clean up).\n")
		fmt.Fprintf(opts.LogWriter, "==> Connect via SSH:\n    %s\n\n", res.SSHCommand)
	}

	waitDone := make(chan error, 1)
	go func() {
		// Drain remaining serial console lines so QEMU never blocks on stdout.
		for range lineCh {
		}
		waitDone <- cmd.Wait()
	}()

	select {
	case <-ctx.Done():
		if opts.LogWriter != nil {
			fmt.Fprintln(opts.LogWriter, "\n==> Stopping QEMU VM and cleaning up disposable overlay...")
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitDone
	case <-waitDone:
		if opts.LogWriter != nil {
			fmt.Fprintln(opts.LogWriter, "==> QEMU VM shut down.")
		}
	}

	return res, nil
}

func resolveSSHPublicKey(keyArg string, autoDiscover bool) (string, error) {
	keyArg = strings.TrimSpace(keyArg)
	if keyArg == "" && autoDiscover {
		home, err := os.UserHomeDir()
		if err == nil {
			for _, candidate := range []string{
				filepath.Join(home, ".ssh", "id_ed25519.pub"),
				filepath.Join(home, ".ssh", "id_rsa.pub"),
			} {
				if b, err := os.ReadFile(candidate); err == nil {
					if key := strings.TrimSpace(string(b)); key != "" {
						return key, nil
					}
				}
			}
		}
		return "", fmt.Errorf("--keep-running requires an SSH public key: pass --ssh-key <path-to-.pub-file> (no default ~/.ssh/id_ed25519.pub or ~/.ssh/id_rsa.pub found)")
	}
	if keyArg == "" {
		return "", nil
	}

	// Support inline public keys directly.
	for _, prefix := range []string{"ssh-ed25519 ", "ssh-rsa ", "ecdsa-sha2-", "sk-ssh-", "sk-ecdsa-"} {
		if strings.HasPrefix(keyArg, prefix) {
			return keyArg, nil
		}
	}

	// Expand leading ~/ for convenience.
	path := keyArg
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand ~ in --ssh-key %q: %w", keyArg, err)
		}
		path = filepath.Join(home, path[2:])
	}

	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read --ssh-key %q: %w", keyArg, err)
	}
	key := strings.TrimSpace(string(b))
	if key == "" {
		return "", fmt.Errorf("SSH public key file %q is empty", path)
	}
	// If multiple lines exist, take the first non-empty key line.
	for _, line := range strings.Split(key, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line, nil
		}
	}
	return "", fmt.Errorf("no valid SSH public key found in %q", path)
}

func pickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func extractMarker(line, prefix string) string {
	idx := strings.Index(line, prefix)
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(line[idx+len(prefix):])
}

func createCloudInitSeedDisk(path, sshUser, sshPubKey string, keepRunning bool) error {
	const size int64 = 4 * 1024 * 1024 // 4 MiB FAT32 volume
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

	metaData := "instance-id: ib-verify-01\nlocal-hostname: ib-verify-node\n"
	userData := renderCloudInitUserData(sshUser, sshPubKey, keepRunning)

	for name, content := range map[string]string{
		"/meta-data": metaData,
		"/user-data": userData,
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

func renderCloudInitUserData(sshUser, sshPubKey string, keepRunning bool) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")

	if sshPubKey != "" {
		if sshUser == "" {
			sshUser = "ubuntu"
		}
		quotedKey, _ := json.Marshal(sshPubKey)
		if sshUser == "root" {
			b.WriteString("disable_root: false\n")
		}
		b.WriteString("ssh_pwauth: false\n")
		b.WriteString("users:\n")
		b.WriteString(fmt.Sprintf("  - name: %s\n", sshUser))
		b.WriteString("    shell: /bin/bash\n")
		if sshUser != "root" {
			b.WriteString("    groups: [sudo]\n")
			b.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
		}
		b.WriteString("    lock_passwd: true\n")
		b.WriteString("    ssh_authorized_keys:\n")
		b.WriteString(fmt.Sprintf("      - %s\n", string(quotedKey)))
	}

	poweroffLine := "    poweroff\n"
	if keepRunning {
		poweroffLine = ""
	}

	b.WriteString("runcmd:\n")
	b.WriteString("  - |\n")
	b.WriteString("    set -u\n")
	b.WriteString("    echo \"IB_VERIFY_CONTAINERD=$(systemctl is-active containerd || true)\" > /dev/ttyS0\n")
	b.WriteString("    echo \"IB_VERIFY_KUBEADM=$(kubeadm version -o short || true)\" > /dev/ttyS0\n")
	b.WriteString("    echo \"IB_VERIFY_KUBELET=$(kubelet --version || true)\" > /dev/ttyS0\n")
	b.WriteString("    echo \"IB_VERIFY_DONE\" > /dev/ttyS0\n")
	b.WriteString("    sync\n")
	b.WriteString(poweroffLine)

	return b.String()
}

func createFlatcarIgnition(path, sshUser, sshPubKey string, keepRunning bool) error {
	poweroffCmd := "; poweroff"
	if keepRunning {
		poweroffCmd = ""
	}

	unitContents := fmt.Sprintf(`[Unit]
Description=image-builder v2 boot smoke verification
After=multi-user.target containerd.service systemd-sysext.service
Wants=systemd-sysext.service

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'systemctl start containerd.service || true; echo "IB_VERIFY_CONTAINERD=$(systemctl is-active containerd || true)" > /dev/ttyS0; echo "IB_VERIFY_KUBEADM=$(kubeadm version -o short || true)" > /dev/ttyS0; echo "IB_VERIFY_KUBELET=$(kubelet --version || true)" > /dev/ttyS0; echo "IB_VERIFY_DONE" > /dev/ttyS0; sync%s'

[Install]
WantedBy=multi-user.target
`, poweroffCmd)

	ign := map[string]any{
		"ignition": map[string]any{"version": "3.4.0"},
		"systemd": map[string]any{
			"units": []map[string]any{
				{
					"name":     "ib-verify.service",
					"enabled":  true,
					"contents": unitContents,
				},
			},
		},
	}

	if sshPubKey != "" {
		if sshUser == "" {
			sshUser = "core"
		}
		ign["passwd"] = map[string]any{
			"users": []map[string]any{
				{
					"name":              sshUser,
					"sshAuthorizedKeys": []string{sshPubKey},
				},
			},
		}
	}

	b, err := json.MarshalIndent(ign, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func findOVMFCode() (string, error) {
	if env := os.Getenv("OVMF_CODE_PATH"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env, nil
		}
	}

	// Prefer QEMU's own bundled edk2-x86_64-code.fd (works across NixOS, Linux distros, and macOS).
	if qemuBin, err := exec.LookPath("qemu-system-x86_64"); err == nil {
		if resolved, err := filepath.EvalSymlinks(qemuBin); err == nil {
			bundled := filepath.Clean(filepath.Join(filepath.Dir(resolved), "..", "share", "qemu", "edk2-x86_64-code.fd"))
			if _, err := os.Stat(bundled); err == nil {
				return bundled, nil
			}
		}
	}

	candidates := []string{
		"/usr/share/qemu/edk2-x86_64-code.fd",
		"/usr/share/OVMF/OVMF_CODE.fd",
		"/usr/share/OVMF/OVMF_CODE_4M.fd",
		"/usr/share/edk2/ovmf/OVMF_CODE.fd",
		"/usr/share/qemu/OVMF.fd",
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}

	return "", fmt.Errorf("UEFI firmware (edk2-x86_64-code.fd / OVMF_CODE.fd) not found (set OVMF_CODE_PATH)")
}
