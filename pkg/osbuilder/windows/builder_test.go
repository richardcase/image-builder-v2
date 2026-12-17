package windows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

type awstoeDocument struct {
	Name          string  `json:"name"`
	SchemaVersion float64 `json:"schemaVersion"`
	Phases        []struct {
		Name  string `json:"name"`
		Steps []struct {
			Name   string         `json:"name"`
			Action string         `json:"action"`
			Inputs map[string]any `json:"inputs"`
		} `json:"steps"`
	} `json:"phases"`
}

func TestWindowsRecipeGeneration(t *testing.T) {
	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{
			Name:   "capi-win-2022",
			Labels: map[string]string{"owner": "capa"},
		},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyWindows, Version: "2022", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
			Outputs:    []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeRecipe, Target: "./out/win-recipes", Labels: map[string]string{"env": "ci"}}},
		},
	}
	spec.Default()

	b := New()
	res, err := b.Build(context.Background(), osbuilder.BuildDeps{WorkDir: t.TempDir()}, spec)
	if err != nil {
		t.Fatalf("windows recipe Build failed: %v", err)
	}
	if res.PrimaryKind != osbuilder.ArtifactRecipeDir || res.RecipeDirPath == "" {
		t.Fatalf("unexpected BuildResult: %+v", res)
	}

	compBytes, err := os.ReadFile(filepath.Join(res.RecipeDirPath, "ec2-image-builder-component.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc awstoeDocument
	if err := yaml.Unmarshal(compBytes, &doc); err != nil {
		t.Fatalf("EC2 Image Builder component YAML is invalid: %v\n%s", err, string(compBytes))
	}
	if doc.SchemaVersion != 1.0 || len(doc.Phases) != 2 || doc.Phases[0].Name != "build" || doc.Phases[1].Name != "validate" {
		t.Fatalf("unexpected AWSTOE component structure: %+v", doc)
	}
	if len(doc.Phases[0].Steps) != 4 || doc.Phases[0].Steps[1].Action != "Reboot" {
		t.Fatalf("expected 4 build steps with Reboot at index 1, got %+v", doc.Phases[0].Steps)
	}
	compStr := string(compBytes)
	for _, want := range []string{"v1.37.4", "2.4.3", "SHA256", "kubelet.exe", "containerd.exe", "action: Reboot", `C:\Temp`, "crictl SHA256 mismatch"} {
		if !strings.Contains(compStr, want) {
			t.Errorf("expected %q in EC2 Image Builder component YAML", want)
		}
	}

	for _, jsonFile := range []string{"ec2-image-builder-recipe.json", "azure-image-builder-template.json"} {
		raw, err := os.ReadFile(filepath.Join(res.RecipeDirPath, jsonFile))
		if err != nil {
			t.Fatal(err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("invalid JSON in %s: %v", jsonFile, err)
		}
		tags, _ := parsed["tags"].(map[string]any)
		if tags["owner"] != "capa" || tags["env"] != "ci" {
			t.Fatalf("expected custom labels propagated to %s tags, got %v", jsonFile, tags)
		}
	}

	// Verify live aws-ami output is accepted and produces the recipe directory for the AWS publisher.
	awsSpec := *spec
	awsSpec.Spec.Outputs = []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeAWSAMI, Target: "us-east-1"}}
	awsRes, err := b.Build(context.Background(), osbuilder.BuildDeps{WorkDir: t.TempDir()}, &awsSpec)
	if err != nil {
		t.Fatalf("expected aws-ami windows build to render recipe dir, got %v", err)
	}
	if awsRes.PrimaryKind != osbuilder.ArtifactRecipeDir || awsRes.RecipeDirPath == "" {
		t.Fatalf("unexpected aws-ami BuildResult: %+v", awsRes)
	}

	// Verify unsupported local disk output (e.g. qcow2) still cleanly returns ErrWindowsNotImplemented.
	qcowSpec := *spec
	qcowSpec.Spec.Outputs = []v1alpha1.OutputSpec{{Type: v1alpha1.OutputTypeQCOW2, Target: "./out/win.qcow2"}}
	if _, err := b.Build(context.Background(), osbuilder.BuildDeps{WorkDir: t.TempDir()}, &qcowSpec); !errors.Is(err, ErrWindowsNotImplemented) {
		t.Fatalf("expected ErrWindowsNotImplemented for qcow2 windows build, got %v", err)
	}
}
