package publisher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/imagebuilder"
	ibtypes "github.com/aws/aws-sdk-go-v2/service/imagebuilder/types"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

const (
	defaultEC2IBRoleName    = "image-builder-v2-ec2-role"
	defaultEC2IBProfileName = "image-builder-v2-ec2-profile"

	ec2TrustPolicy = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "Service": "ec2.amazonaws.com" },
      "Action": "sts:AssumeRole"
    }
  ]
}`
)

// ImageBuilderClient is the minimal subset of AWS EC2 Image Builder APIs needed to submit
// zero-Packer Windows Server AMI builds and poll until AVAILABLE.
type ImageBuilderClient interface {
	CreateComponent(ctx context.Context, params *imagebuilder.CreateComponentInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.CreateComponentOutput, error)
	DeleteComponent(ctx context.Context, params *imagebuilder.DeleteComponentInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.DeleteComponentOutput, error)
	CreateImageRecipe(ctx context.Context, params *imagebuilder.CreateImageRecipeInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.CreateImageRecipeOutput, error)
	DeleteImageRecipe(ctx context.Context, params *imagebuilder.DeleteImageRecipeInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.DeleteImageRecipeOutput, error)
	CreateInfrastructureConfiguration(ctx context.Context, params *imagebuilder.CreateInfrastructureConfigurationInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.CreateInfrastructureConfigurationOutput, error)
	DeleteInfrastructureConfiguration(ctx context.Context, params *imagebuilder.DeleteInfrastructureConfigurationInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.DeleteInfrastructureConfigurationOutput, error)
	CreateDistributionConfiguration(ctx context.Context, params *imagebuilder.CreateDistributionConfigurationInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.CreateDistributionConfigurationOutput, error)
	DeleteDistributionConfiguration(ctx context.Context, params *imagebuilder.DeleteDistributionConfigurationInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.DeleteDistributionConfigurationOutput, error)
	CreateImage(ctx context.Context, params *imagebuilder.CreateImageInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.CreateImageOutput, error)
	GetImage(ctx context.Context, params *imagebuilder.GetImageInput, optFns ...func(*imagebuilder.Options)) (*imagebuilder.GetImageOutput, error)
}

// IAMClient is the minimal subset of AWS IAM APIs needed to auto-bootstrap an EC2 Image Builder
// instance profile when config.instanceProfileName is omitted.
type IAMClient interface {
	GetInstanceProfile(ctx context.Context, params *iam.GetInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error)
	CreateInstanceProfile(ctx context.Context, params *iam.CreateInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.CreateInstanceProfileOutput, error)
	GetRole(ctx context.Context, params *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	CreateRole(ctx context.Context, params *iam.CreateRoleInput, optFns ...func(*iam.Options)) (*iam.CreateRoleOutput, error)
	AttachRolePolicy(ctx context.Context, params *iam.AttachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error)
	AddRoleToInstanceProfile(ctx context.Context, params *iam.AddRoleToInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.AddRoleToInstanceProfileOutput, error)
}

// EC2NetworkClient is the minimal subset of AWS EC2 VPC/Subnet/SG APIs needed to discover an
// existing build subnet (or provision & clean up an ephemeral build VPC when AWS_AUTO_NETWORK=1).
type EC2NetworkClient interface {
	DescribeSubnets(ctx context.Context, params *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeSecurityGroups(ctx context.Context, params *ec2.DescribeSecurityGroupsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error)
	CreateVpc(ctx context.Context, params *ec2.CreateVpcInput, optFns ...func(*ec2.Options)) (*ec2.CreateVpcOutput, error)
	ModifyVpcAttribute(ctx context.Context, params *ec2.ModifyVpcAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyVpcAttributeOutput, error)
	DeleteVpc(ctx context.Context, params *ec2.DeleteVpcInput, optFns ...func(*ec2.Options)) (*ec2.DeleteVpcOutput, error)
	CreateSubnet(ctx context.Context, params *ec2.CreateSubnetInput, optFns ...func(*ec2.Options)) (*ec2.CreateSubnetOutput, error)
	ModifySubnetAttribute(ctx context.Context, params *ec2.ModifySubnetAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifySubnetAttributeOutput, error)
	DeleteSubnet(ctx context.Context, params *ec2.DeleteSubnetInput, optFns ...func(*ec2.Options)) (*ec2.DeleteSubnetOutput, error)
	CreateInternetGateway(ctx context.Context, params *ec2.CreateInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.CreateInternetGatewayOutput, error)
	AttachInternetGateway(ctx context.Context, params *ec2.AttachInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.AttachInternetGatewayOutput, error)
	DetachInternetGateway(ctx context.Context, params *ec2.DetachInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error)
	DeleteInternetGateway(ctx context.Context, params *ec2.DeleteInternetGatewayInput, optFns ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error)
	CreateRouteTable(ctx context.Context, params *ec2.CreateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.CreateRouteTableOutput, error)
	CreateRoute(ctx context.Context, params *ec2.CreateRouteInput, optFns ...func(*ec2.Options)) (*ec2.CreateRouteOutput, error)
	AssociateRouteTable(ctx context.Context, params *ec2.AssociateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.AssociateRouteTableOutput, error)
	DisassociateRouteTable(ctx context.Context, params *ec2.DisassociateRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.DisassociateRouteTableOutput, error)
	DeleteRouteTable(ctx context.Context, params *ec2.DeleteRouteTableInput, optFns ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error)
}

// ImageBuilderClientFactory constructs region-scoped AWS EC2 Image Builder, IAM, and EC2 network clients.
type ImageBuilderClientFactory func(ctx context.Context, region string) (ImageBuilderClient, IAMClient, EC2NetworkClient, error)

func defaultImageBuilderClients(ctx context.Context, region string) (ImageBuilderClient, IAMClient, EC2NetworkClient, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load AWS config for region %q: %w", region, err)
	}
	return imagebuilder.NewFromConfig(cfg), iam.NewFromConfig(cfg), ec2.NewFromConfig(cfg), nil
}

func configOrEnv(cfg map[string]string, key, envKey string) string {
	if envKey != "" {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return v
		}
	}
	if cfg != nil {
		return strings.TrimSpace(cfg[key])
	}
	return ""
}

func (a *AWS) publishWindowsEC2ImageBuilder(
	ctx context.Context,
	spec *v1alpha1.ImageBuildSpec,
	artifact *osbuilder.BuildResult,
	output v1alpha1.OutputSpec,
) (*PublishResult, error) {
	region := output.Target
	if envRegion := strings.TrimSpace(os.Getenv("AWS_REGION")); envRegion != "" {
		region = envRegion
	}

	ibCli, iamCli, ec2NetCli, err := a.ibClientFactory(ctx, region)
	if err != nil {
		return nil, err
	}

	compData, err := os.ReadFile(filepath.Join(artifact.RecipeDirPath, "ec2-image-builder-component.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read rendered EC2 Image Builder component YAML: %w", err)
	}

	// 1. Resolve build subnet + security group (explicit, auto-discovered, or ephemeral VPC when AWS_AUTO_NETWORK=1).
	subnetID := configOrEnv(output.Config, "subnetId", "AWS_SUBNET_ID")
	var sgIDs []string
	if sgs := configOrEnv(output.Config, "securityGroupIds", "AWS_SECURITY_GROUP_IDS"); sgs != "" {
		for _, s := range strings.Split(sgs, ",") {
			if s = strings.TrimSpace(s); s != "" {
				sgIDs = append(sgIDs, s)
			}
		}
	}
	autoNetwork := output.Config["autoCreateNetwork"] == "true" ||
		os.Getenv("AWS_AUTO_NETWORK") == "1" ||
		strings.EqualFold(os.Getenv("AWS_AUTO_NETWORK"), "true")

	imageName := output.Config["imageName"]
	if imageName == "" {
		imageName = fmt.Sprintf("capi-windows-%s-%s", spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)
	}

	commonTags := spec.EffectiveLabels(output, map[string]string{
		"image-builder-v2":   "true",
		"kubernetes-version": spec.Spec.Kubernetes.Version,
		"os-family":          spec.Spec.OS.Family,
		"os-version":         spec.Spec.OS.Version,
	})
	amiTags := spec.EffectiveLabels(output, map[string]string{
		"Name":               imageName,
		"image-builder-v2":   "true",
		"kubernetes-version": spec.Spec.Kubernetes.Version,
		"os-family":          spec.Spec.OS.Family,
		"os-version":         spec.Spec.OS.Version,
	})

	resolvedSubnet, resolvedSGs, netCleanup, err := a.resolveBuildNetwork(ctx, ec2NetCli, region, subnetID, sgIDs, autoNetwork, commonTags)
	if err != nil {
		return nil, err
	}
	if netCleanup != nil {
		defer netCleanup()
	}

	// 2. Ensure IAM instance profile (reuse configured name or idempotently auto-bootstrap).
	profileName, err := a.ensureInstanceProfile(ctx, iamCli, configOrEnv(output.Config, "instanceProfileName", "AWS_INSTANCE_PROFILE_NAME"))
	if err != nil {
		return nil, err
	}

	runStamp := time.Now().UTC().Format("20060102-150405")
	k8sClean := strings.ReplaceAll(strings.TrimPrefix(spec.Spec.Kubernetes.Version, "v"), ".", "-")
	baseRunName := fmt.Sprintf("capi-win-%s-k8s-%s-%s", spec.Spec.OS.Version, k8sClean, runStamp)

	cleanup := output.Config["cleanupResources"] != "false"
	var compARN, recipeARN, infraARN, distARN string
	defer func() {
		if !cleanup {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		a.cleanupImageBuilderResources(cleanCtx, ibCli, distARN, infraARN, recipeARN, compARN)
	}()

	// 3. Create Component (Windows PowerShell + Reboot + SHA256 verification).
	a.logf("[aws-ec2-ib] creating component %s in %s...\n", baseRunName, region)
	compOut, err := ibCli.CreateComponent(ctx, &imagebuilder.CreateComponentInput{
		Name:              aws.String(baseRunName),
		SemanticVersion:   aws.String("1.0.0"),
		Platform:          ibtypes.PlatformWindows,
		Data:              aws.String(string(compData)),
		Description:       aws.String(fmt.Sprintf("Cluster API Windows %s + Kubernetes %s", spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)),
		ChangeDescription: aws.String("Generated by image-builder v2"),
		Tags:              commonTags,
	})
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateComponent: %w", err)
	}
	compARN = aws.ToString(compOut.ComponentBuildVersionArn)

	// 4. Create ImageRecipe targeting AWS-managed Windows Server base image
	// (includes AWS PV Xen + ixgbevf + ENA + NVMe drivers for both Nitro and Non-Nitro instances).
	parentImage := output.Config["parentImage"]
	if parentImage == "" {
		parentImage = fmt.Sprintf("arn:aws:imagebuilder:%s:aws:image/windows-server-%s-english-core-base-x86/x.x.x", region, spec.Spec.OS.Version)
	}
	a.logf("[aws-ec2-ib] creating image recipe %s (parent=%s)...\n", baseRunName, parentImage)
	recipeOut, err := ibCli.CreateImageRecipe(ctx, &imagebuilder.CreateImageRecipeInput{
		Name:            aws.String(baseRunName),
		SemanticVersion: aws.String("1.0.0"),
		Description:     aws.String(fmt.Sprintf("Cluster API Windows %s node image for Kubernetes %s", spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)),
		ParentImage:     aws.String(parentImage),
		Components: []ibtypes.ComponentConfiguration{
			{ComponentArn: aws.String(compARN)},
		},
		BlockDeviceMappings: []ibtypes.InstanceBlockDeviceMapping{
			{
				DeviceName: aws.String("/dev/sda1"),
				Ebs: &ibtypes.EbsInstanceBlockDeviceSpecification{
					VolumeSize:          aws.Int32(50),
					VolumeType:          ibtypes.EbsVolumeTypeGp3,
					DeleteOnTermination: aws.Bool(true),
				},
			},
		},
		Tags: commonTags,
	})
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateImageRecipe: %w", err)
	}
	recipeARN = aws.ToString(recipeOut.ImageRecipeArn)

	// 5. Create InfrastructureConfiguration.
	instanceTypes := []string{"m5.large", "m6i.large", "t3.large", "m4.large"}
	if customType := configOrEnv(output.Config, "instanceType", "AWS_INSTANCE_TYPE"); customType != "" {
		instanceTypes = nil
		for _, t := range strings.Split(customType, ",") {
			if t = strings.TrimSpace(t); t != "" {
				instanceTypes = append(instanceTypes, t)
			}
		}
	}
	infraIn := &imagebuilder.CreateInfrastructureConfigurationInput{
		Name:                       aws.String(baseRunName),
		Description:                aws.String("Temporary infrastructure config generated by image-builder v2"),
		InstanceProfileName:        aws.String(profileName),
		InstanceTypes:              instanceTypes,
		TerminateInstanceOnFailure: aws.Bool(true),
		Tags:                       commonTags,
	}
	if resolvedSubnet != "" {
		infraIn.SubnetId = aws.String(resolvedSubnet)
		infraIn.SecurityGroupIds = resolvedSGs
	}
	a.logf("[aws-ec2-ib] creating infrastructure config %s (profile=%s, subnet=%s, sgs=%v, types=%v)...\n",
		baseRunName, profileName, resolvedSubnet, resolvedSGs, instanceTypes)
	infraOut, err := ibCli.CreateInfrastructureConfiguration(ctx, infraIn)
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateInfrastructureConfiguration: %w", err)
	}
	infraARN = aws.ToString(infraOut.InfrastructureConfigurationArn)

	// 6. Create DistributionConfiguration for target region + AMI naming/tags.
	distOut, err := ibCli.CreateDistributionConfiguration(ctx, &imagebuilder.CreateDistributionConfigurationInput{
		Name:        aws.String(baseRunName),
		Description: aws.String("Temporary distribution config generated by image-builder v2"),
		Distributions: []ibtypes.Distribution{
			{
				Region: aws.String(region),
				AmiDistributionConfiguration: &ibtypes.AmiDistributionConfiguration{
					Name:        aws.String(imageName + "-{{ imagebuilder:buildDate }}"),
					Description: aws.String(fmt.Sprintf("Cluster API Windows Server %s Kubernetes %s (image-builder v2)", spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)),
					AmiTags:     amiTags,
				},
			},
		},
		Tags: commonTags,
	})
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateDistributionConfiguration: %w", err)
	}
	distARN = aws.ToString(distOut.DistributionConfigurationArn)

	// 7. Trigger one-shot CreateImage build & validate phase!
	a.logf("[aws-ec2-ib] submitting CreateImage build in %s (typically 20-35 min for Windows Server)...\n", region)
	imgOut, err := ibCli.CreateImage(ctx, &imagebuilder.CreateImageInput{
		ImageRecipeArn:                 aws.String(recipeARN),
		InfrastructureConfigurationArn: aws.String(infraARN),
		DistributionConfigurationArn:   aws.String(distARN),
		ImageTestsConfiguration: &ibtypes.ImageTestsConfiguration{
			ImageTestsEnabled: aws.Bool(true),
			TimeoutMinutes:    aws.Int32(60),
		},
		Tags: commonTags,
	})
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateImage: %w", err)
	}
	imageBuildARN := aws.ToString(imgOut.ImageBuildVersionArn)
	a.logf("[aws-ec2-ib] build started: %s\n", imageBuildARN)

	// 8. Poll GetImage until AVAILABLE (or FAILED/CANCELLED).
	amiID, err := a.waitForEC2ImageBuilder(ctx, ibCli, imageBuildARN)
	if err != nil {
		return nil, err
	}
	a.logf("[aws-ec2-ib] Windows AMI AVAILABLE: %s in %s\n", amiID, region)

	return &PublishResult{
		Type:     output.Type,
		Target:   region,
		Location: amiID,
		Labels:   amiTags,
		Metadata: map[string]string{
			"aws.region":          region,
			"aws.amiId":           amiID,
			"aws.imageBuildArn":   imageBuildARN,
			"aws.instanceProfile": profileName,
			"aws.subnetId":        resolvedSubnet,
			"aws.parentImage":     parentImage,
			"kubernetes.version":  spec.Spec.Kubernetes.Version,
			"os.family":           spec.Spec.OS.Family,
			"os.version":          spec.Spec.OS.Version,
		},
	}, nil
}

// resolveBuildNetwork returns a valid (subnetID, securityGroupIDs) pair for EC2 Image Builder,
// plus an optional cleanup function when an ephemeral build VPC was created (AWS_AUTO_NETWORK=1).
func (a *AWS) resolveBuildNetwork(
	ctx context.Context,
	ec2Cli EC2NetworkClient,
	region string,
	subnetID string,
	sgIDs []string,
	autoCreate bool,
	extraTags map[string]string,
) (string, []string, func(), error) {
	if subnetID != "" {
		if len(sgIDs) > 0 {
			return subnetID, sgIDs, nil, nil
		}
		// AWS EC2 Image Builder requires SecurityGroupIds whenever SubnetId is specified.
		out, err := ec2Cli.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{subnetID}})
		if err != nil || len(out.Subnets) == 0 {
			return "", nil, nil, fmt.Errorf("describe subnet %q: %w", subnetID, err)
		}
		vpcID := aws.ToString(out.Subnets[0].VpcId)
		defSG, err := findDefaultSecurityGroup(ctx, ec2Cli, vpcID)
		if err != nil {
			return "", nil, nil, err
		}
		a.logf("[aws-ec2-ib] using subnet %s with VPC %s default security group %s\n", subnetID, vpcID, defSG)
		return subnetID, []string{defSG}, nil, nil
	}

	// Auto-discover existing available subnets in the region.
	subOut, err := ec2Cli.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{})
	if err != nil {
		return "", nil, nil, fmt.Errorf("ec2 DescribeSubnets in %s: %w", region, err)
	}

	var chosen *ec2types.Subnet
	for i := range subOut.Subnets {
		s := &subOut.Subnets[i]
		if s.State != ec2types.SubnetStateAvailable {
			continue
		}
		if chosen == nil {
			chosen = s
			continue
		}
		// Prefer default-for-AZ public subnet > any public subnet > any available subnet.
		chosenScore := subnetScore(chosen)
		candScore := subnetScore(s)
		if candScore > chosenScore {
			chosen = s
		}
	}

	if chosen != nil {
		sid := aws.ToString(chosen.SubnetId)
		vpcID := aws.ToString(chosen.VpcId)
		if len(sgIDs) == 0 {
			defSG, err := findDefaultSecurityGroup(ctx, ec2Cli, vpcID)
			if err != nil {
				return "", nil, nil, err
			}
			sgIDs = []string{defSG}
		}
		a.logf("[aws-ec2-ib] auto-discovered subnet %s (vpc=%s, publicIP=%v) with security group %v\n",
			sid, vpcID, aws.ToBool(chosen.MapPublicIpOnLaunch), sgIDs)
		return sid, sgIDs, nil, nil
	}

	// Zero subnets exist in the target region.
	if !autoCreate {
		return "", nil, nil, fmt.Errorf(
			"no available EC2 subnets found in region %s; specify one via AWS_SUBNET_ID=subnet-... (or config.subnetId), switch regions via AWS_REGION=..., or set AWS_AUTO_NETWORK=1 to create & clean up a temporary build VPC automatically",
			region,
		)
	}

	return a.createEphemeralBuildNetwork(ctx, ec2Cli, region, extraTags)
}

func subnetScore(s *ec2types.Subnet) int {
	score := 0
	if aws.ToBool(s.MapPublicIpOnLaunch) {
		score += 2
	}
	if aws.ToBool(s.DefaultForAz) {
		score += 1
	}
	return score
}

func findDefaultSecurityGroup(ctx context.Context, ec2Cli EC2NetworkClient, vpcID string) (string, error) {
	out, err := ec2Cli.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("vpc-id"), Values: []string{vpcID}},
			{Name: aws.String("group-name"), Values: []string{"default"}},
		},
	})
	if err != nil {
		return "", fmt.Errorf("describe default security group for VPC %s: %w", vpcID, err)
	}
	if len(out.SecurityGroups) == 0 {
		return "", fmt.Errorf("no default security group found for VPC %s; set AWS_SECURITY_GROUP_IDS / config.securityGroupIds", vpcID)
	}
	return aws.ToString(out.SecurityGroups[0].GroupId), nil
}

func (a *AWS) createEphemeralBuildNetwork(ctx context.Context, ec2Cli EC2NetworkClient, region string, extraTags map[string]string) (string, []string, func(), error) {
	a.logf("[aws-ec2-ib] no subnets found in %s; creating temporary public build VPC (AWS_AUTO_NETWORK=1)...\n", region)
	tagSpec := func(rt ec2types.ResourceType, name string) []ec2types.TagSpecification {
		merged := make(map[string]string, len(extraTags)+2)
		for k, v := range extraTags {
			merged[k] = v
		}
		merged["Name"] = name
		merged["image-builder-v2-ephemeral"] = "true"
		return []ec2types.TagSpecification{{
			ResourceType: rt,
			Tags:         toEC2Tags(merged),
		}}
	}

	var vpcID, igwID, rtbID, assocID, subnetID string
	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		a.logf("[aws-ec2-ib] tearing down temporary build VPC %s...\n", vpcID)
		if assocID != "" {
			_, _ = ec2Cli.DisassociateRouteTable(cleanCtx, &ec2.DisassociateRouteTableInput{AssociationId: aws.String(assocID)})
		}
		if rtbID != "" {
			_, _ = ec2Cli.DeleteRouteTable(cleanCtx, &ec2.DeleteRouteTableInput{RouteTableId: aws.String(rtbID)})
		}
		if subnetID != "" {
			// Retry briefly while EC2 finishes detaching the terminated builder instance's ENI.
			for attempt := 0; attempt < 12; attempt++ {
				if _, err := ec2Cli.DeleteSubnet(cleanCtx, &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetID)}); err == nil {
					break
				}
				if a.pollInterval > 0 {
					time.Sleep(a.pollInterval)
				}
			}
		}
		if igwID != "" && vpcID != "" {
			_, _ = ec2Cli.DetachInternetGateway(cleanCtx, &ec2.DetachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID)})
		}
		if igwID != "" {
			_, _ = ec2Cli.DeleteInternetGateway(cleanCtx, &ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(igwID)})
		}
		if vpcID != "" {
			for attempt := 0; attempt < 6; attempt++ {
				if _, err := ec2Cli.DeleteVpc(cleanCtx, &ec2.DeleteVpcInput{VpcId: aws.String(vpcID)}); err == nil {
					break
				}
				if a.pollInterval > 0 {
					time.Sleep(a.pollInterval)
				}
			}
		}
	}

	vpcOut, err := ec2Cli.CreateVpc(ctx, &ec2.CreateVpcInput{
		CidrBlock:         aws.String("10.250.0.0/16"),
		TagSpecifications: tagSpec(ec2types.ResourceTypeVpc, "image-builder-v2-ephemeral"),
	})
	if err != nil {
		return "", nil, nil, fmt.Errorf("create ephemeral VPC: %w", err)
	}
	vpcID = aws.ToString(vpcOut.Vpc.VpcId)

	// Enable DNS support + hostnames so AWS SSM and package endpoints resolve cleanly.
	_, _ = ec2Cli.ModifyVpcAttribute(ctx, &ec2.ModifyVpcAttributeInput{
		VpcId:            aws.String(vpcID),
		EnableDnsSupport: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
	})
	_, _ = ec2Cli.ModifyVpcAttribute(ctx, &ec2.ModifyVpcAttributeInput{
		VpcId:              aws.String(vpcID),
		EnableDnsHostnames: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
	})

	igwOut, err := ec2Cli.CreateInternetGateway(ctx, &ec2.CreateInternetGatewayInput{
		TagSpecifications: tagSpec(ec2types.ResourceTypeInternetGateway, "image-builder-v2-ephemeral"),
	})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("create ephemeral IGW: %w", err)
	}
	igwID = aws.ToString(igwOut.InternetGateway.InternetGatewayId)

	if _, err := ec2Cli.AttachInternetGateway(ctx, &ec2.AttachInternetGatewayInput{
		InternetGatewayId: aws.String(igwID),
		VpcId:             aws.String(vpcID),
	}); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("attach ephemeral IGW: %w", err)
	}

	subOut, err := ec2Cli.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId:             aws.String(vpcID),
		CidrBlock:         aws.String("10.250.1.0/24"),
		TagSpecifications: tagSpec(ec2types.ResourceTypeSubnet, "image-builder-v2-ephemeral"),
	})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("create ephemeral subnet: %w", err)
	}
	subnetID = aws.ToString(subOut.Subnet.SubnetId)

	if _, err := ec2Cli.ModifySubnetAttribute(ctx, &ec2.ModifySubnetAttributeInput{
		SubnetId:            aws.String(subnetID),
		MapPublicIpOnLaunch: &ec2types.AttributeBooleanValue{Value: aws.Bool(true)},
	}); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("enable public IP on ephemeral subnet: %w", err)
	}

	rtbOut, err := ec2Cli.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{
		VpcId:             aws.String(vpcID),
		TagSpecifications: tagSpec(ec2types.ResourceTypeRouteTable, "image-builder-v2-ephemeral"),
	})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("create ephemeral route table: %w", err)
	}
	rtbID = aws.ToString(rtbOut.RouteTable.RouteTableId)

	if _, err := ec2Cli.CreateRoute(ctx, &ec2.CreateRouteInput{
		RouteTableId:         aws.String(rtbID),
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId:            aws.String(igwID),
	}); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("create ephemeral default route: %w", err)
	}

	assocOut, err := ec2Cli.AssociateRouteTable(ctx, &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(rtbID),
		SubnetId:     aws.String(subnetID),
	})
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("associate ephemeral route table: %w", err)
	}
	assocID = aws.ToString(assocOut.AssociationId)

	defSG, err := findDefaultSecurityGroup(ctx, ec2Cli, vpcID)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}

	a.logf("[aws-ec2-ib] temporary build network ready: vpc=%s subnet=%s sg=%s igw=%s\n", vpcID, subnetID, defSG, igwID)
	return subnetID, []string{defSG}, cleanup, nil
}

func (a *AWS) ensureInstanceProfile(ctx context.Context, iamCli IAMClient, configuredName string) (string, error) {
	if name := strings.TrimSpace(configuredName); name != "" {
		a.logf("[aws-ec2-ib] using configured IAM instance profile %q\n", name)
		return name, nil
	}

	if out, err := iamCli.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{
		InstanceProfileName: aws.String(defaultEC2IBProfileName),
	}); err == nil && out.InstanceProfile != nil {
		a.logf("[aws-ec2-ib] reusing existing IAM instance profile %q\n", defaultEC2IBProfileName)
		return defaultEC2IBProfileName, nil
	} else {
		var noSuch *iamtypes.NoSuchEntityException
		if !errors.As(err, &noSuch) {
			return "", fmt.Errorf("iam GetInstanceProfile %q: %w", defaultEC2IBProfileName, err)
		}
	}

	a.logf("[aws-ec2-ib] bootstrapping IAM role %q and instance profile %q...\n", defaultEC2IBRoleName, defaultEC2IBProfileName)
	if _, err := iamCli.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(defaultEC2IBRoleName)}); err != nil {
		var noSuch *iamtypes.NoSuchEntityException
		if !errors.As(err, &noSuch) {
			return "", fmt.Errorf("iam GetRole %q: %w", defaultEC2IBRoleName, err)
		}
		if _, err := iamCli.CreateRole(ctx, &iam.CreateRoleInput{
			RoleName:                 aws.String(defaultEC2IBRoleName),
			AssumeRolePolicyDocument: aws.String(ec2TrustPolicy),
			Description:              aws.String("EC2 Image Builder instance role bootstrapped by image-builder v2"),
		}); err != nil {
			return "", fmt.Errorf("iam CreateRole %q: %w", defaultEC2IBRoleName, err)
		}
	}

	for _, policyARN := range []string{
		"arn:aws:iam::aws:policy/EC2InstanceProfileForImageBuilder",
		"arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore",
	} {
		if _, err := iamCli.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(defaultEC2IBRoleName),
			PolicyArn: aws.String(policyARN),
		}); err != nil {
			return "", fmt.Errorf("iam AttachRolePolicy %s: %w", policyARN, err)
		}
	}

	if _, err := iamCli.CreateInstanceProfile(ctx, &iam.CreateInstanceProfileInput{
		InstanceProfileName: aws.String(defaultEC2IBProfileName),
	}); err != nil {
		var exists *iamtypes.EntityAlreadyExistsException
		if !errors.As(err, &exists) {
			return "", fmt.Errorf("iam CreateInstanceProfile %q: %w", defaultEC2IBProfileName, err)
		}
	}

	if _, err := iamCli.AddRoleToInstanceProfile(ctx, &iam.AddRoleToInstanceProfileInput{
		InstanceProfileName: aws.String(defaultEC2IBProfileName),
		RoleName:            aws.String(defaultEC2IBRoleName),
	}); err != nil {
		var limit *iamtypes.LimitExceededException
		if !errors.As(err, &limit) {
			return "", fmt.Errorf("iam AddRoleToInstanceProfile %q: %w", defaultEC2IBProfileName, err)
		}
	}

	// Brief settle delay for IAM global eventual consistency before EC2 Image Builder launches an instance.
	if a.iamSettleWait > 0 {
		a.logf("[aws-ec2-ib] waiting %s for IAM instance profile propagation...\n", a.iamSettleWait)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(a.iamSettleWait):
		}
	}
	return defaultEC2IBProfileName, nil
}

func (a *AWS) waitForEC2ImageBuilder(ctx context.Context, ibCli ImageBuilderClient, imageBuildARN string) (string, error) {
	var lastStatus ibtypes.ImageStatus
	for {
		out, err := ibCli.GetImage(ctx, &imagebuilder.GetImageInput{
			ImageBuildVersionArn: aws.String(imageBuildARN),
		})
		if err != nil {
			return "", fmt.Errorf("imagebuilder GetImage %s: %w", imageBuildARN, err)
		}
		if out.Image != nil && out.Image.State != nil {
			status := out.Image.State.Status
			if status != lastStatus {
				a.logf("[aws-ec2-ib] image state: %s\n", status)
				lastStatus = status
			}
			switch status {
			case ibtypes.ImageStatusAvailable:
				if out.Image.OutputResources != nil && len(out.Image.OutputResources.Amis) > 0 {
					return aws.ToString(out.Image.OutputResources.Amis[0].Image), nil
				}
				return "", fmt.Errorf("image %s reached AVAILABLE but reported no output AMIs", imageBuildARN)
			case ibtypes.ImageStatusFailed, ibtypes.ImageStatusCancelled, ibtypes.ImageStatusDeleted, ibtypes.ImageStatusDeprecated:
				return "", fmt.Errorf("EC2 Image Builder build %s ended in state %s: %s",
					imageBuildARN, status, aws.ToString(out.Image.State.Reason))
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(a.ibPollInterval):
		}
	}
}

func (a *AWS) cleanupImageBuilderResources(ctx context.Context, ibCli ImageBuilderClient, distARN, infraARN, recipeARN, compARN string) {
	a.logf("[aws-ec2-ib] cleaning up temporary Image Builder configuration resources (keeping resulting AMI)...\n")
	if distARN != "" {
		if _, err := ibCli.DeleteDistributionConfiguration(ctx, &imagebuilder.DeleteDistributionConfigurationInput{
			DistributionConfigurationArn: aws.String(distARN),
		}); err != nil {
			a.logf("[aws-ec2-ib] warning: delete distribution config %s: %v\n", distARN, err)
		}
	}
	if infraARN != "" {
		if _, err := ibCli.DeleteInfrastructureConfiguration(ctx, &imagebuilder.DeleteInfrastructureConfigurationInput{
			InfrastructureConfigurationArn: aws.String(infraARN),
		}); err != nil {
			a.logf("[aws-ec2-ib] warning: delete infrastructure config %s: %v\n", infraARN, err)
		}
	}
	if recipeARN != "" {
		if _, err := ibCli.DeleteImageRecipe(ctx, &imagebuilder.DeleteImageRecipeInput{
			ImageRecipeArn: aws.String(recipeARN),
		}); err != nil {
			a.logf("[aws-ec2-ib] warning: delete image recipe %s: %v\n", recipeARN, err)
		}
	}
	if compARN != "" {
		if _, err := ibCli.DeleteComponent(ctx, &imagebuilder.DeleteComponentInput{
			ComponentBuildVersionArn: aws.String(compARN),
		}); err != nil {
			a.logf("[aws-ec2-ib] warning: delete component %s: %v\n", compARN, err)
		}
	}
}
