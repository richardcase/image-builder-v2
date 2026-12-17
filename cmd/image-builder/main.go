package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/buildkit"
	"sigs.k8s.io/image-builder-v2/pkg/layers/kubernetes"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/bootc"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/flatcar"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/ubuntu"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder/windows"
	"sigs.k8s.io/image-builder-v2/pkg/publisher"
	"sigs.k8s.io/image-builder-v2/pkg/verify"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	root := &cobra.Command{
		Use:          "image-builder",
		Short:        "Next-generation Go + BuildKit node image builder for Kubernetes Cluster API",
		SilenceUsage: true,
	}

	root.AddCommand(
		newBuildCmd(),
		newValidateCmd(),
		newInspectCmd(),
		newVerifyBootCmd(),
		newVerifyClusterCmd(),
	)

	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func defaultOSRegistry() *osbuilder.Registry {
	r := osbuilder.NewRegistry()
	r.Register(ubuntu.New())
	r.Register(bootc.New())
	r.Register(flatcar.New())
	r.Register(windows.New())
	return r
}

func defaultPublisherRegistry() *publisher.Registry {
	return publisher.NewRegistry(
		publisher.NewLocal(),
		publisher.NewOCI(),
		publisher.NewAWS(),
	)
}

func newValidateCmd() *cobra.Command {
	var specPath string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate an ImageBuildSpec YAML file",
		RunE: func(_ *cobra.Command, _ []string) error {
			spec, err := v1alpha1.LoadFromFile(specPath)
			if err != nil {
				return err
			}
			builder, err := defaultOSRegistry().Get(spec.Spec.OS.Family)
			if err != nil {
				return err
			}
			if err := builder.Validate(spec); err != nil {
				return err
			}
			fmt.Printf("Spec %q (%s %s / k8s %s) is valid.\n",
				spec.Metadata.Name, spec.Spec.OS.Family, spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)
			return nil
		},
	}
	cmd.Flags().StringVarP(&specPath, "file", "f", "", "Path to ImageBuildSpec YAML file")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

func newBuildCmd() *cobra.Command {
	var (
		specPath     string
		buildkitAddr string
		cacheFrom    []string
		cacheTo      []string
		cliLabels    []string
	)

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build and publish node image artifacts from an ImageBuildSpec",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			start := time.Now()

			spec, err := v1alpha1.LoadFromFile(specPath)
			if err != nil {
				return err
			}

			if len(cliLabels) > 0 {
				if err := applyCLILabels(spec, cliLabels); err != nil {
					return err
				}
			}

			osReg := defaultOSRegistry()
			builder, err := osReg.Get(spec.Spec.OS.Family)
			if err != nil {
				return err
			}
			if err := builder.Validate(spec); err != nil {
				return err
			}

			var bk *buildkit.Client
			if spec.Spec.OS.Family != v1alpha1.OSFamilyWindows {
				bk, err = buildkit.New(ctx, buildkit.Options{
					Addr:      buildkitAddr,
					ProgressW: os.Stderr,
				})
				if err != nil {
					return err
				}
				defer bk.Close()
			}

			workDir, err := os.MkdirTemp("", "image-builder-v2-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(workDir)

			fmt.Fprintf(os.Stderr, "==> Building %s (%s %s / %s / k8s %s)\n",
				spec.Metadata.Name, spec.Spec.OS.Family, spec.Spec.OS.Version, spec.Spec.OS.Arch, spec.Spec.Kubernetes.Version)

			k8sLayers := kubernetes.BuildLayers(spec)
			buildRes, err := builder.Build(ctx, osbuilder.BuildDeps{
				BuildKit:  bk,
				K8sLayers: k8sLayers,
				WorkDir:   workDir,
				CacheFrom: cacheFrom,
				CacheTo:   cacheTo,
				LogWriter: os.Stderr,
			}, spec)
			if err != nil {
				return err
			}

			pubReg := defaultPublisherRegistry()
			var published []*publisher.PublishResult
			for _, outSpec := range spec.Spec.Outputs {
				pub, err := pubReg.ForType(outSpec.Type)
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "==> Publishing %s -> %s\n", outSpec.Type, outSpec.Target)
				pr, err := pub.Publish(ctx, spec, buildRes, outSpec)
				if err != nil {
					return err
				}
				published = append(published, pr)
			}

			summary := map[string]any{
				"name":      spec.Metadata.Name,
				"duration":  time.Since(start).Round(time.Millisecond).String(),
				"published": published,
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(summary)
		},
	}

	cmd.Flags().StringVarP(&specPath, "file", "f", "", "Path to ImageBuildSpec YAML file")
	cmd.Flags().StringVar(&buildkitAddr, "buildkit-host", "", "BuildKit address (defaults to BUILDKIT_HOST or local Docker Engine BuildKit)")
	cmd.Flags().StringSliceVar(&cacheFrom, "cache-from", nil, "BuildKit registry cache import refs")
	cmd.Flags().StringSliceVar(&cacheTo, "cache-to", nil, "BuildKit registry cache export refs")
	cmd.Flags().StringArrayVarP(&cliLabels, "label", "l", nil, "Custom label/tag in key=value form (repeatable; overrides spec/output labels on AMIs, OCI images, and manifests)")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}

func applyCLILabels(spec *v1alpha1.ImageBuildSpec, pairs []string) error {
	if spec.Metadata.Labels == nil {
		spec.Metadata.Labels = map[string]string{}
	}
	for _, raw := range pairs {
		k, v, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return fmt.Errorf("invalid --label %q (expected key=value with non-empty key)", raw)
		}
		spec.Metadata.Labels[k] = v
		for i := range spec.Spec.Outputs {
			if spec.Spec.Outputs[i].Labels == nil {
				spec.Spec.Outputs[i].Labels = map[string]string{}
			}
			spec.Spec.Outputs[i].Labels[k] = v
		}
	}
	return nil
}

func newInspectCmd() *cobra.Command {
	var (
		artifactPath string
		specPath     string
	)
	cmd := &cobra.Command{
		Use:   "inspect",
		Short: "Run offline static inspection assertions on a built artifact",
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := v1alpha1.LoadFromFile(specPath)
			if err != nil {
				return err
			}
			report, err := verify.InspectArtifact(cmd.Context(), artifactPath, spec)
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(report)
			if !report.Passed() {
				return fmt.Errorf("one or more inspection checks failed for %s", artifactPath)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&artifactPath, "artifact", "", "Path to built artifact (.qcow2, .raw, .oci.tar)")
	cmd.Flags().StringVarP(&specPath, "spec", "f", "", "Path to ImageBuildSpec YAML file")
	_ = cmd.MarkFlagRequired("artifact")
	_ = cmd.MarkFlagRequired("spec")
	return cmd
}

func newVerifyBootCmd() *cobra.Command {
	var (
		diskPath    string
		osFamily    string
		firmware    string
		timeout     time.Duration
		keepRunning bool
		sshKey      string
		sshUser     string
		sshPort     int
	)
	cmd := &cobra.Command{
		Use:   "verify-boot",
		Short: "Boot a built UEFI or hybrid BIOS disk image in headless QEMU and verify containerd, kubeadm, and kubelet",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := verify.VerifyBootQEMU(cmd.Context(), verify.BootOptions{
				DiskPath:    diskPath,
				OSFamily:    osFamily,
				Firmware:    firmware,
				Timeout:     timeout,
				KeepRunning: keepRunning,
				SSHKey:      sshKey,
				SSHUser:     sshUser,
				SSHPort:     sshPort,
				LogWriter:   os.Stderr,
			})
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		},
	}
	cmd.Flags().StringVar(&diskPath, "disk", "", "Path to built .qcow2 or .raw disk image")
	cmd.Flags().StringVar(&osFamily, "os", v1alpha1.OSFamilyUbuntu, "Target OS family (ubuntu, bootc, flatcar)")
	cmd.Flags().StringVar(&firmware, "firmware", "uefi", "QEMU firmware mode: uefi (EDK2/OVMF, simulates AWS Nitro) or bios (SeaBIOS, simulates AWS Non-Nitro Xen)")
	cmd.Flags().DurationVar(&timeout, "timeout", 3*time.Minute, "Maximum boot verification timeout")
	cmd.Flags().BoolVar(&keepRunning, "keep-running", false, "Keep the QEMU VM running after verification until Ctrl+C for interactive inspection")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "Path to SSH public key file (e.g. ~/.ssh/id_ed25519.pub) or inline public key to authorize")
	cmd.Flags().StringVar(&sshUser, "ssh-user", "", "SSH login user (defaults to ubuntu, core, or cloud-user depending on --os)")
	cmd.Flags().IntVar(&sshPort, "ssh-port", 2222, "Localhost TCP port forwarded to guest SSH port 22 (0 to auto-select)")
	_ = cmd.MarkFlagRequired("disk")
	return cmd
}

func newVerifyClusterCmd() *cobra.Command {
	var (
		diskPath      string
		osFamily      string
		timeout       time.Duration
		keepRunning   bool
		sshKey        string
		sshKeyOut     string
		kubeconfigOut string
	)
	cmd := &cobra.Command{
		Use:   "verify-cluster",
		Short: "Boot a 2-node QEMU/OVMF Kubernetes cluster (1 control plane + 1 worker), generate SSH keypair & host kubeconfig, and run workload verification",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := verify.VerifyClusterQEMU(cmd.Context(), verify.ClusterOptions{
				DiskPath:      diskPath,
				OSFamily:      osFamily,
				Timeout:       timeout,
				KeepRunning:   keepRunning,
				ExtraSSHKey:   sshKey,
				SSHKeyOut:     sshKeyOut,
				KubeconfigOut: kubeconfigOut,
				LogWriter:     os.Stderr,
			})
			if err != nil {
				return err
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		},
	}
	cmd.Flags().StringVar(&diskPath, "disk", "", "Path to built .qcow2 or .raw disk image")
	cmd.Flags().StringVar(&osFamily, "os", v1alpha1.OSFamilyUbuntu, "Target OS family (ubuntu, bootc)")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "Maximum cluster bootstrap and verification timeout")
	cmd.Flags().BoolVar(&keepRunning, "keep-running", false, "Keep both VMs running after cluster verification until Ctrl+C")
	cmd.Flags().StringVar(&sshKey, "ssh-key", "", "Optional extra SSH public key (path or inline) to authorize alongside the generated keypair")
	cmd.Flags().StringVar(&sshKeyOut, "ssh-key-out", "", "Optional path to save the generated ed25519 private key (and .pub)")
	cmd.Flags().StringVar(&kubeconfigOut, "kubeconfig-out", "", "Optional path to save the generated host-usable kubeconfig")
	_ = cmd.MarkFlagRequired("disk")
	return cmd
}
