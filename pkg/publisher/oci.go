package publisher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

// OCI publishes OCI artifacts either to a local .oci.tar file or directly to a remote OCI registry.
type OCI struct{}

func NewOCI() *OCI { return &OCI{} }

func (o *OCI) Supports(outputType string) bool {
	return outputType == v1alpha1.OutputTypeOCI
}

func (o *OCI) Publish(ctx context.Context, spec *v1alpha1.ImageBuildSpec, artifact *osbuilder.BuildResult, output v1alpha1.OutputSpec) (*PublishResult, error) {
	if artifact.OCITarPath == "" {
		return nil, fmt.Errorf("builder %q did not produce an OCI image artifact", artifact.Family)
	}

	// Local tarball target (e.g. ./out/centos-bootc.oci.tar).
	if strings.HasSuffix(output.Target, ".tar") || strings.HasPrefix(output.Target, "./") || strings.HasPrefix(output.Target, "/") {
		if err := os.MkdirAll(filepath.Dir(output.Target), 0o755); err != nil {
			return nil, err
		}
		if err := copyFile(artifact.OCITarPath, output.Target); err != nil {
			return nil, err
		}
		// Copy sidecar config JSON if present.
		if _, err := os.Stat(artifact.OCITarPath + ".config.json"); err == nil {
			_ = copyFile(artifact.OCITarPath+".config.json", output.Target+".config.json")
		}
		sum, err := fileSHA256(output.Target)
		if err != nil {
			return nil, err
		}
		meta := make(map[string]string, len(artifact.Metadata)+1)
		for k, v := range artifact.Metadata {
			meta[k] = v
		}
		spdxPath := output.Target + ".spdx.json"
		if err := sbom.WriteSPDXFile(sbom.Input{
			Spec:           spec,
			ArtifactPath:   output.Target,
			ArtifactSHA256: sum,
			PrepulledImgs:  artifact.PrepulledImages,
			OSPackages:     artifact.OSPackages,
		}, spdxPath); err != nil {
			return nil, fmt.Errorf("write SPDX SBOM %s: %w", spdxPath, err)
		}
		meta["sbom.spdx"] = spdxPath
		return &PublishResult{
			Type:     output.Type,
			Target:   output.Target,
			Location: output.Target,
			SHA256:   sum,
			Labels:   spec.EffectiveLabels(output, nil),
			Metadata: meta,
		}, nil
	}

	// Remote registry push (e.g. ghcr.io/org/capi-bootc:v1.37.4).
	img, err := tarball.ImageFromPath(artifact.OCITarPath, nil)
	if err != nil {
		return nil, fmt.Errorf("read OCI tar %s: %w", artifact.OCITarPath, err)
	}
	ref, err := name.ParseReference(output.Target)
	if err != nil {
		return nil, fmt.Errorf("parse OCI reference %q: %w", output.Target, err)
	}
	if err := remote.Write(ref, img, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)); err != nil {
		return nil, fmt.Errorf("push OCI image to %q: %w", output.Target, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, err
	}
	return &PublishResult{
		Type:     output.Type,
		Target:   output.Target,
		Location: fmt.Sprintf("%s@%s", ref.Context().Name(), digest.String()),
		SHA256:   digest.Hex,
		Labels:   spec.EffectiveLabels(output, nil),
		Metadata: artifact.Metadata,
	}, nil
}
