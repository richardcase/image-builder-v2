package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/disk"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
	"sigs.k8s.io/image-builder-v2/pkg/sbom"
)

// Local handles local file outputs: raw, qcow2, vhd, ova, gcp-tar, and sysext.
type Local struct{}

func NewLocal() *Local { return &Local{} }

func (l *Local) Supports(outputType string) bool {
	switch outputType {
	case v1alpha1.OutputTypeRaw, v1alpha1.OutputTypeQCOW2, v1alpha1.OutputTypeVHD, v1alpha1.OutputTypeOVA, v1alpha1.OutputTypeGCPTar, v1alpha1.OutputTypeSysext, v1alpha1.OutputTypeRecipe:
		return true
	default:
		return false
	}
}

func (l *Local) Publish(ctx context.Context, spec *v1alpha1.ImageBuildSpec, artifact *osbuilder.BuildResult, output v1alpha1.OutputSpec) (*PublishResult, error) {
	if output.Type == v1alpha1.OutputTypeRecipe {
		if artifact.RecipeDirPath == "" {
			return nil, fmt.Errorf("builder %q did not produce a recipe directory", artifact.Family)
		}
		if err := copyDir(artifact.RecipeDirPath, output.Target); err != nil {
			return nil, err
		}
		meta := make(map[string]string, len(artifact.Metadata)+1)
		for k, v := range artifact.Metadata {
			meta[k] = v
		}
		spdxPath := filepath.Join(output.Target, "sbom.spdx.json")
		if err := sbom.WriteSPDXFile(sbom.Input{
			Spec:         spec,
			ArtifactPath: output.Target,
		}, spdxPath); err != nil {
			return nil, err
		}
		meta["sbom.spdx"] = spdxPath
		return &PublishResult{
			Type:     output.Type,
			Target:   output.Target,
			Location: output.Target,
			Labels:   spec.EffectiveLabels(output, nil),
			Metadata: meta,
		}, nil
	}

	if err := os.MkdirAll(filepath.Dir(output.Target), 0o755); err != nil {
		return nil, err
	}

	switch output.Type {
	case v1alpha1.OutputTypeSysext:
		if artifact.SysextPath == "" {
			return nil, fmt.Errorf("builder %q did not produce a sysext artifact", artifact.Family)
		}
		if err := copyFile(artifact.SysextPath, output.Target); err != nil {
			return nil, err
		}
	case v1alpha1.OutputTypeRaw, v1alpha1.OutputTypeQCOW2, v1alpha1.OutputTypeVHD, v1alpha1.OutputTypeOVA, v1alpha1.OutputTypeGCPTar:
		if artifact.RawDiskPath == "" {
			return nil, fmt.Errorf("builder %q did not produce a raw disk image", artifact.Family)
		}
		if err := disk.ConvertRaw(ctx, artifact.RawDiskPath, output.Target, output.Type, spec.Metadata.Name); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported local output type %q", output.Type)
	}

	sum, err := fileSHA256(output.Target)
	if err != nil {
		return nil, err
	}

	meta := make(map[string]string, len(artifact.Metadata)+1)
	for k, v := range artifact.Metadata {
		meta[k] = v
	}

	// Emit real SPDX 2.3 JSON SBOM alongside every local artifact.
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

	labels := spec.EffectiveLabels(output, nil)
	res := &PublishResult{
		Type:     output.Type,
		Target:   output.Target,
		Location: output.Target,
		SHA256:   sum,
		Labels:   labels,
		Metadata: meta,
	}

	// Emit sidecar manifest JSON alongside local artifact.
	manifest := map[string]any{
		"name":       spec.Metadata.Name,
		"apiVersion": spec.APIVersion,
		"labels":     labels,
		"artifact":   res,
	}
	if b, err := json.MarshalIndent(manifest, "", "  "); err == nil {
		_ = os.WriteFile(output.Target+".manifest.json", b, 0o644)
	}

	return res, nil
}

func copyDir(srcDir, dstDir string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if err := copyFile(filepath.Join(srcDir, e.Name()), filepath.Join(dstDir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
