package publisher

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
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

type mockEC2Network struct {
	subnets       []ec2types.Subnet
	defaultSGID   string
	createdVPC    bool
	deletedVPC    bool
	createdSubnet bool
	deletedSubnet bool
	createdIGW    bool
	deletedIGW    bool
	deletedRTB    bool
}

func (m *mockEC2Network) DescribeSubnets(_ context.Context, in *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	if len(in.SubnetIds) > 0 {
		for _, s := range m.subnets {
			if aws.ToString(s.SubnetId) == in.SubnetIds[0] {
				return &ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{s}}, nil
			}
		}
		return &ec2.DescribeSubnetsOutput{Subnets: []ec2types.Subnet{{SubnetId: aws.String(in.SubnetIds[0]), VpcId: aws.String("vpc-explicit")}}}, nil
	}
	return &ec2.DescribeSubnetsOutput{Subnets: m.subnets}, nil
}

func (m *mockEC2Network) DescribeSecurityGroups(_ context.Context, _ *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	sg := m.defaultSGID
	if sg == "" {
		sg = "sg-default123"
	}
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{GroupId: aws.String(sg)}}}, nil
}

func (m *mockEC2Network) CreateVpc(_ context.Context, _ *ec2.CreateVpcInput, _ ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error) {
	m.createdVPC = true
	return &ec2.CreateVpcOutput{Vpc: &ec2types.Vpc{VpcId: aws.String("vpc-ephemeral")}}, nil
}
func (m *mockEC2Network) ModifyVpcAttribute(_ context.Context, _ *ec2.ModifyVpcAttributeInput, _ ...func(*ec2.Options)) (*ec2.ModifyVpcAttributeOutput, error) {
	return &ec2.ModifyVpcAttributeOutput{}, nil
}
func (m *mockEC2Network) DeleteVpc(_ context.Context, _ *ec2.DeleteVpcInput, _ ...func(*ec2.Options)) (*ec2.DeleteVpcOutput, error) {
	m.deletedVPC = true
	return &ec2.DeleteVpcOutput{}, nil
}
func (m *mockEC2Network) CreateSubnet(_ context.Context, _ *ec2.CreateSubnetInput, _ ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error) {
	m.createdSubnet = true
	return &ec2.CreateSubnetOutput{Subnet: &ec2types.Subnet{SubnetId: aws.String("subnet-ephemeral"), VpcId: aws.String("vpc-ephemeral")}}, nil
}
func (m *mockEC2Network) ModifySubnetAttribute(_ context.Context, _ *ec2.ModifySubnetAttributeInput, _ ...func(*ec2.Options)) (*ec2.ModifySubnetAttributeOutput, error) {
	return &ec2.ModifySubnetAttributeOutput{}, nil
}
func (m *mockEC2Network) DeleteSubnet(_ context.Context, _ *ec2.DeleteSubnetInput, _ ...func(*ec2.Options)) (*ec2.DeleteSubnetOutput, error) {
	m.deletedSubnet = true
	return &ec2.DeleteSubnetOutput{}, nil
}
func (m *mockEC2Network) CreateInternetGateway(_ context.Context, _ *ec2.CreateInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.CreateInternetGatewayOutput, error) {
	m.createdIGW = true
	return &ec2.CreateInternetGatewayOutput{InternetGateway: &ec2types.InternetGateway{InternetGatewayId: aws.String("igw-ephemeral")}}, nil
}
func (m *mockEC2Network) AttachInternetGateway(_ context.Context, _ *ec2.AttachInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.AttachInternetGatewayOutput, error) {
	return &ec2.AttachInternetGatewayOutput{}, nil
}
func (m *mockEC2Network) DetachInternetGateway(_ context.Context, _ *ec2.DetachInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error) {
	return &ec2.DetachInternetGatewayOutput{}, nil
}
func (m *mockEC2Network) DeleteInternetGateway(_ context.Context, _ *ec2.DeleteInternetGatewayInput, _ ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error) {
	m.deletedIGW = true
	return &ec2.DeleteInternetGatewayOutput{}, nil
}
func (m *mockEC2Network) CreateRouteTable(_ context.Context, _ *ec2.CreateRouteTableInput, _ ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error) {
	return &ec2.CreateRouteTableOutput{RouteTable: &ec2types.RouteTable{RouteTableId: aws.String("rtb-ephemeral")}}, nil
}
func (m *mockEC2Network) CreateRoute(_ context.Context, _ *ec2.CreateRouteInput, _ ...func(*ec2.Options)) (*ec2.CreateRouteOutput, error) {
	return &ec2.CreateRouteOutput{}, nil
}
func (m *mockEC2Network) AssociateRouteTable(_ context.Context, _ *ec2.AssociateRouteTableInput, _ ...func(*ec2.Options)) (*ec2.AssociateRouteTableOutput, error) {
	return &ec2.AssociateRouteTableOutput{AssociationId: aws.String("rtbassoc-ephemeral")}, nil
}
func (m *mockEC2Network) DisassociateRouteTable(_ context.Context, _ *ec2.DisassociateRouteTableInput, _ ...func(*ec2.Options)) (*ec2.DisassociateRouteTableOutput, error) {
	return &ec2.DisassociateRouteTableOutput{}, nil
}
func (m *mockEC2Network) DeleteRouteTable(_ context.Context, _ *ec2.DeleteRouteTableInput, _ ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error) {
	m.deletedRTB = true
	return &ec2.DeleteRouteTableOutput{}, nil
}

func writeTestWindowsRecipeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ec2-image-builder-component.yaml"), []byte("name: test\nschemaVersion: 1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testWindowsSpec() *v1alpha1.ImageBuildSpec {
	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{
			Name:   "capi-windows-2022",
			Labels: map[string]string{"owner": "sig-windows", "env": "dev"},
		},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyWindows, Version: "2022", Arch: v1alpha1.ArchAMD64},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
		},
	}
	spec.Default()
	return spec
}

func TestWindowsEC2ImageBuilderBootstrapAndAutoDiscoverSubnet(t *testing.T) {
	mIB := &mockImageBuilder{}
	mIAM := &mockIAM{profileExists: false}
	mNet := &mockEC2Network{
		subnets: []ec2types.Subnet{
			{SubnetId: aws.String("subnet-priv"), VpcId: aws.String("vpc-1"), State: ec2types.SubnetStateAvailable, MapPublicIpOnLaunch: aws.Bool(false)},
			{SubnetId: aws.String("subnet-pub"), VpcId: aws.String("vpc-2"), State: ec2types.SubnetStateAvailable, MapPublicIpOnLaunch: aws.Bool(true)},
		},
		defaultSGID: "sg-vpc2-default",
	}

	pub := NewAWSWithImageBuilderFactory(func(_ context.Context, _ string) (ImageBuilderClient, IAMClient, EC2NetworkClient, error) {
		return mIB, mIAM, mNet, nil
	})

	res, err := pub.Publish(context.Background(), testWindowsSpec(), &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Labels: map[string]string{"env": "prod", "team": "capa"},
		Config: map[string]string{"imageName": "capi-win-2022-test"},
	})
	if err != nil {
		t.Fatalf("Windows EC2 Image Builder Publish failed: %v", err)
	}

	if res.Location != "ami-0win2022abcdef123" {
		t.Fatalf("unexpected AMI ID %q", res.Location)
	}
	amiTags := mIB.createdDist.Distributions[0].AmiDistributionConfiguration.AmiTags
	if amiTags["owner"] != "sig-windows" || amiTags["env"] != "prod" || amiTags["team"] != "capa" {
		t.Fatalf("expected custom labels on Windows AMI tags, got %v", amiTags)
	}
	if mIB.createdComp.Tags["team"] != "capa" || mIB.createdRecipe.Tags["owner"] != "sig-windows" {
		t.Fatalf("expected custom labels on EC2 Image Builder component/recipe tags")
	}
	if !mIAM.createdRole || !mIAM.createdProfile || !mIAM.addedRole || len(mIAM.attachedPolicies) != 2 {
		t.Fatalf("expected IAM auto-bootstrap, got %+v", mIAM)
	}
	if aws.ToString(mIB.createdInfra.SubnetId) != "subnet-pub" {
		t.Fatalf("expected auto-discovered public subnet-pub, got %q", aws.ToString(mIB.createdInfra.SubnetId))
	}
	if len(mIB.createdInfra.SecurityGroupIds) != 1 || mIB.createdInfra.SecurityGroupIds[0] != "sg-vpc2-default" {
		t.Fatalf("expected default SG sg-vpc2-default paired with subnet, got %v", mIB.createdInfra.SecurityGroupIds)
	}
	if !mIB.deletedDist || !mIB.deletedInfra || !mIB.deletedRecipe || !mIB.deletedComponent {
		t.Fatalf("expected all 4 temporary EC2 Image Builder resources to be cleaned up")
	}
}

func TestWindowsEC2ImageBuilderExplicitProfileAndFailureCleanup(t *testing.T) {
	mIB := &mockImageBuilder{failBuild: true}
	mIAM := &mockIAM{}
	mNet := &mockEC2Network{defaultSGID: "sg-explicit-def"}

	pub := NewAWSWithImageBuilderFactory(func(_ context.Context, _ string) (ImageBuilderClient, IAMClient, EC2NetworkClient, error) {
		return mIB, mIAM, mNet, nil
	})

	_, err := pub.Publish(context.Background(), testWindowsSpec(), &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Config: map[string]string{
			"instanceProfileName": "my-existing-profile",
			"subnetId":            "subnet-explicit",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "PowerShell step failed") {
		t.Fatalf("expected build failure error with reason, got %v", err)
	}
	if mIAM.createdRole || mIAM.createdProfile {
		t.Fatalf("expected zero IAM mutations when instanceProfileName is explicitly configured")
	}
	if aws.ToString(mIB.createdInfra.SubnetId) != "subnet-explicit" || len(mIB.createdInfra.SecurityGroupIds) != 1 || mIB.createdInfra.SecurityGroupIds[0] != "sg-explicit-def" {
		t.Fatalf("expected explicit subnet + auto-resolved default SG, got subnet=%q sgs=%v", aws.ToString(mIB.createdInfra.SubnetId), mIB.createdInfra.SecurityGroupIds)
	}
	if !mIB.deletedDist || !mIB.deletedInfra || !mIB.deletedRecipe || !mIB.deletedComponent {
		t.Fatalf("expected temporary resources to still be cleaned up on build failure")
	}
}

func TestWindowsEC2ImageBuilderNoSubnetsAndEphemeralVPC(t *testing.T) {
	mIB := &mockImageBuilder{}
	mIAM := &mockIAM{profileExists: true}
	mNet := &mockEC2Network{subnets: nil} // zero subnets in region

	pub := NewAWSWithImageBuilderFactory(func(_ context.Context, _ string) (ImageBuilderClient, IAMClient, EC2NetworkClient, error) {
		return mIB, mIAM, mNet, nil
	})

	// 1. Without autoCreateNetwork: fails fast with actionable error.
	_, err := pub.Publish(context.Background(), testWindowsSpec(), &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{Type: v1alpha1.OutputTypeAWSAMI, Target: "us-east-1"})
	if err == nil || !strings.Contains(err.Error(), "AWS_AUTO_NETWORK=1") {
		t.Fatalf("expected actionable missing-subnet error mentioning AWS_AUTO_NETWORK=1, got %v", err)
	}

	// 2. With autoCreateNetwork=true: provisions ephemeral VPC/IGW/subnet and tears it down after build.
	res, err := pub.Publish(context.Background(), testWindowsSpec(), &osbuilder.BuildResult{
		Family:        v1alpha1.OSFamilyWindows,
		PrimaryKind:   osbuilder.ArtifactRecipeDir,
		RecipeDirPath: writeTestWindowsRecipeDir(t),
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Config: map[string]string{"autoCreateNetwork": "true"},
	})
	if err != nil {
		t.Fatalf("ephemeral network Windows build failed: %v", err)
	}
	if res.Location != "ami-0win2022abcdef123" {
		t.Fatalf("unexpected AMI ID %q", res.Location)
	}
	if !mNet.createdVPC || !mNet.createdSubnet || !mNet.createdIGW {
		t.Fatalf("expected ephemeral VPC/Subnet/IGW creation")
	}
	if !mNet.deletedVPC || !mNet.deletedSubnet || !mNet.deletedIGW || !mNet.deletedRTB {
		t.Fatalf("expected full ephemeral VPC teardown after build")
	}
}
