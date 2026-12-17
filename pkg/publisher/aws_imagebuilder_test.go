package publisher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/imagebuilder"
	ibtypes "github.com/aws/aws-sdk-go-v2/service/imagebuilder/types"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

type mockImageBuilder struct {
	getCalls         int
	failBuild        bool
	createdComp      *imagebuilder.CreateComponentInput
	createdRecipe    *imagebuilder.CreateImageRecipeInput
	createdInfra     *imagebuilder.CreateInfrastructureConfigurationInput
	createdDist      *imagebuilder.CreateDistributionConfigurationInput
	deletedDist      bool
	deletedInfra     bool
	deletedRecipe    bool
	deletedComponent bool
}

func (m *mockImageBuilder) CreateComponent(_ context.Context, in *imagebuilder.CreateComponentInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.CreateComponentOutput, error) {
	m.createdComp = in
	return &imagebuilder.CreateComponentOutput{
		ComponentBuildVersionArn: aws.String("arn:aws:imagebuilder:us-east-1:123456789012:component/test/1.0.0/1"),
	}, nil
}

func (m *mockImageBuilder) DeleteComponent(_ context.Context, _ *imagebuilder.DeleteComponentInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.DeleteComponentOutput, error) {
	m.deletedComponent = true
	return &imagebuilder.DeleteComponentOutput{}, nil
}

func (m *mockImageBuilder) CreateImageRecipe(_ context.Context, in *imagebuilder.CreateImageRecipeInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.CreateImageRecipeOutput, error) {
	m.createdRecipe = in
	return &imagebuilder.CreateImageRecipeOutput{
		ImageRecipeArn: aws.String("arn:aws:imagebuilder:us-east-1:123456789012:image-recipe/test/1.0.0"),
	}, nil
}

func (m *mockImageBuilder) DeleteImageRecipe(_ context.Context, _ *imagebuilder.DeleteImageRecipeInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.DeleteImageRecipeOutput, error) {
	m.deletedRecipe = true
	return &imagebuilder.DeleteImageRecipeOutput{}, nil
}

func (m *mockImageBuilder) CreateInfrastructureConfiguration(_ context.Context, in *imagebuilder.CreateInfrastructureConfigurationInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.CreateInfrastructureConfigurationOutput, error) {
	m.createdInfra = in
	return &imagebuilder.CreateInfrastructureConfigurationOutput{
		InfrastructureConfigurationArn: aws.String("arn:aws:imagebuilder:us-east-1:123456789012:infrastructure-configuration/test"),
	}, nil
}

func (m *mockImageBuilder) DeleteInfrastructureConfiguration(_ context.Context, _ *imagebuilder.DeleteInfrastructureConfigurationInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.DeleteInfrastructureConfigurationOutput, error) {
	m.deletedInfra = true
	return &imagebuilder.DeleteInfrastructureConfigurationOutput{}, nil
}

func (m *mockImageBuilder) CreateDistributionConfiguration(_ context.Context, in *imagebuilder.CreateDistributionConfigurationInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.CreateDistributionConfigurationOutput, error) {
	m.createdDist = in
	return &imagebuilder.CreateDistributionConfigurationOutput{
		DistributionConfigurationArn: aws.String("arn:aws:imagebuilder:us-east-1:123456789012:distribution-configuration/test"),
	}, nil
}

func (m *mockImageBuilder) DeleteDistributionConfiguration(_ context.Context, _ *imagebuilder.DeleteDistributionConfigurationInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.DeleteDistributionConfigurationOutput, error) {
	m.deletedDist = true
	return &imagebuilder.DeleteDistributionConfigurationOutput{}, nil
}

func (m *mockImageBuilder) CreateImage(_ context.Context, _ *imagebuilder.CreateImageInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.CreateImageOutput, error) {
	return &imagebuilder.CreateImageOutput{
		ImageBuildVersionArn: aws.String("arn:aws:imagebuilder:us-east-1:123456789012:image/test/1.0.0/1"),
	}, nil
}

func (m *mockImageBuilder) GetImage(_ context.Context, _ *imagebuilder.GetImageInput, _ ...func(*imagebuilder.Options)) (*imagebuilder.GetImageOutput, error) {
	m.getCalls++
	if m.getCalls == 1 {
		return &imagebuilder.GetImageOutput{
			Image: &ibtypes.Image{State: &ibtypes.ImageState{Status: ibtypes.ImageStatusBuilding}},
		}, nil
	}
	if m.failBuild {
		return &imagebuilder.GetImageOutput{
			Image: &ibtypes.Image{State: &ibtypes.ImageState{Status: ibtypes.ImageStatusFailed, Reason: aws.String("PowerShell step failed")}},
		}, nil
	}
	return &imagebuilder.GetImageOutput{
		Image: &ibtypes.Image{
			State: &ibtypes.ImageState{Status: ibtypes.ImageStatusAvailable},
			OutputResources: &ibtypes.OutputResources{
				Amis: []ibtypes.Ami{{Image: aws.String("ami-0win2022abcdef123"), Region: aws.String("us-east-1")}},
			},
		},
	}, nil
}

type mockIAM struct {
	profileExists    bool
	createdRole      bool
	attachedPolicies []string
	createdProfile   bool
	addedRole        bool
}

func (m *mockIAM) GetInstanceProfile(_ context.Context, _ *iam.GetInstanceProfileInput, _ ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error) {
	if !m.profileExists {
		return nil, &iamtypes.NoSuchEntityException{Message: aws.String("not found")}
	}
	return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: aws.String(defaultEC2IBProfileName)}}, nil
}

func (m *mockIAM) CreateInstanceProfile(_ context.Context, _ *iam.CreateInstanceProfileInput, _ ...func(*iam.Options)) (*iam.CreateInstanceProfileOutput, error) {
	m.createdProfile = true
	return &iam.CreateInstanceProfileOutput{}, nil
}

func (m *mockIAM) GetRole(_ context.Context, _ *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	return nil, &iamtypes.NoSuchEntityException{Message: aws.String("not found")}
}

func (m *mockIAM) CreateRole(_ context.Context, _ *iam.CreateRoleInput, _ ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	m.createdRole = true
	return &iam.CreateRoleOutput{}, nil
}

func (m *mockIAM) AttachRolePolicy(_ context.Context, in *iam.AttachRolePolicyInput, _ ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	m.attachedPolicies = append(m.attachedPolicies, aws.ToString(in.PolicyArn))
	return &iam.AttachRolePolicyOutput{}, nil
}

func (m *mockIAM) AddRoleToInstanceProfile(_ context.Context, _ *iam.AddRoleToInstanceProfileInput, _ ...func(*iam.Options)) (*iam.AddRoleToInstanceProfileOutput, error) {
	m.addedRole = true
	return &iam.AddRoleToInstanceProfileOutput{}, nil
}

func writeTestWindowsRecipeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ec2-image-builder-component.yaml"), []byte("name: test\nschemaVersion: 1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWindowsEC2ImageBuilderBootstrapAndCleanup(t *testing.T) {
	mIB := &mockImageBuilder{}
	mIAM := &mockIAM{profileExists: false}

	pub := NewAWSWithImageBuilderFactory(func(_ context.Context, _ string) (ImageBuilderClient, IAMClient, error) {
		return mIB, mIAM, nil
	})

	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "capi-windows-2022"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyWindows, Version: "2022", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
		},
	}
	spec.Default()

	res, err := pub.Publish(context.Background(), spec, &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Config: map[string]string{"imageName": "capi-win-2022-test"},
	})
	if err != nil {
		t.Fatalf("Windows EC2 Image Builder Publish failed: %v", err)
	}

	if res.Location != "ami-0win2022abcdef123" {
		t.Fatalf("unexpected AMI ID %q", res.Location)
	}
	if !mIAM.createdRole || !mIAM.createdProfile || !mIAM.addedRole || len(mIAM.attachedPolicies) != 2 {
		t.Fatalf("expected IAM auto-bootstrap, got %+v", mIAM)
	}
	if mIB.createdComp == nil || mIB.createdComp.Platform != ibtypes.PlatformWindows {
		t.Fatalf("expected Windows platform component")
	}
	if !strings.Contains(aws.ToString(mIB.createdRecipe.ParentImage), "windows-server-2022-english-core-base-x86") {
		t.Fatalf("unexpected parent image %q", aws.ToString(mIB.createdRecipe.ParentImage))
	}
	if !mIB.deletedDist || !mIB.deletedInfra || !mIB.deletedRecipe || !mIB.deletedComponent {
		t.Fatalf("expected all 4 temporary EC2 Image Builder resources to be cleaned up")
	}
}

func TestWindowsEC2ImageBuilderExplicitProfileAndFailureCleanup(t *testing.T) {
	mIB := &mockImageBuilder{failBuild: true}
	mIAM := &mockIAM{}

	pub := NewAWSWithImageBuilderFactory(func(_ context.Context, _ string) (ImageBuilderClient, IAMClient, error) {
		return mIB, mIAM, nil
	})

	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{Name: "capi-windows-2022"},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyWindows, Version: "2022", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
		},
	}
	spec.Default()

	_, err := pub.Publish(context.Background(), spec, &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Config: map[string]string{"instanceProfileName": "my-existing-profile"},
	})
	if err == nil || !strings.Contains(err.Error(), "PowerShell step failed") {
		t.Fatalf("expected build failure error with reason, got %v", err)
	}
	if mIAM.createdRole || mIAM.createdProfile {
		t.Fatalf("expected zero IAM mutations when instanceProfileName is explicitly configured")
	}
	if aws.ToString(mIB.createdInfra.InstanceProfileName) != "my-existing-profile" {
		t.Fatalf("expected explicit instance profile name, got %q", aws.ToString(mIB.createdInfra.InstanceProfileName))
	}
	if !mIB.deletedDist || !mIB.deletedInfra || !mIB.deletedRecipe || !mIB.deletedComponent {
		t.Fatalf("expected temporary resources to still be cleaned up on build failure")
	}
}
