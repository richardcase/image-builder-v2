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

// ImageBuilderClientFactory constructs region-scoped AWS EC2 Image Builder and IAM clients.
type ImageBuilderClientFactory func(ctx context.Context, region string) (ImageBuilderClient, IAMClient, error)

func defaultImageBuilderClients(ctx context.Context, region string) (ImageBuilderClient, IAMClient, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, nil, fmt.Errorf("load AWS config for region %q: %w", region, err)
	}
	return imagebuilder.NewFromConfig(cfg), iam.NewFromConfig(cfg), nil
}

func (a *AWS) publishWindowsEC2ImageBuilder(
	ctx context.Context,
	spec *v1alpha1.ImageBuildSpec,
	artifact *osbuilder.BuildResult,
	output v1alpha1.OutputSpec,
) (*PublishResult, error) {
	region := output.Target
	ibCli, iamCli, err := a.ibClientFactory(ctx, region)
	if err != nil {
		return nil, err
	}

	compData, err := os.ReadFile(filepath.Join(artifact.RecipeDirPath, "ec2-image-builder-component.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read rendered EC2 Image Builder component YAML: %w", err)
	}

	// 1. Ensure IAM instance profile (reuse configured name or idempotently auto-bootstrap).
	profileName, err := a.ensureInstanceProfile(ctx, iamCli, output.Config["instanceProfileName"])
	if err != nil {
		return nil, err
	}

	runStamp := time.Now().UTC().Format("20060102-150405")
	k8sClean := strings.ReplaceAll(strings.TrimPrefix(spec.Spec.Kubernetes.Version, "v"), ".", "-")
	baseRunName := fmt.Sprintf("capi-win-%s-k8s-%s-%s", spec.Spec.OS.Version, k8sClean, runStamp)

	imageName := output.Config["imageName"]
	if imageName == "" {
		imageName = fmt.Sprintf("capi-windows-%s-%s", spec.Spec.OS.Version, spec.Spec.Kubernetes.Version)
	}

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

	commonTags := map[string]string{
		"image-builder-v2":   "true",
		"kubernetes-version": spec.Spec.Kubernetes.Version,
		"os-family":          spec.Spec.OS.Family,
		"os-version":         spec.Spec.OS.Version,
	}

	// 2. Create Component (Windows PowerShell + Reboot + SHA256 verification).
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

	// 3. Create ImageRecipe targeting AWS-managed Windows Server base image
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

	// 4. Create InfrastructureConfiguration.
	instanceTypes := []string{"m5.large", "m6i.large", "t3.large", "m4.large"}
	if customType := strings.TrimSpace(output.Config["instanceType"]); customType != "" {
		instanceTypes = strings.Split(customType, ",")
		for i := range instanceTypes {
			instanceTypes[i] = strings.TrimSpace(instanceTypes[i])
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
	if subnet := strings.TrimSpace(output.Config["subnetId"]); subnet != "" {
		infraIn.SubnetId = aws.String(subnet)
	}
	if sgs := strings.TrimSpace(output.Config["securityGroupIds"]); sgs != "" {
		parts := strings.Split(sgs, ",")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		infraIn.SecurityGroupIds = parts
	}
	a.logf("[aws-ec2-ib] creating infrastructure config %s (profile=%s, types=%v)...\n", baseRunName, profileName, instanceTypes)
	infraOut, err := ibCli.CreateInfrastructureConfiguration(ctx, infraIn)
	if err != nil {
		return nil, fmt.Errorf("imagebuilder CreateInfrastructureConfiguration: %w", err)
	}
	infraARN = aws.ToString(infraOut.InfrastructureConfigurationArn)

	// 5. Create DistributionConfiguration for target region + AMI naming/tags.
	amiTags := map[string]string{
		"Name":               imageName,
		"image-builder-v2":   "true",
		"kubernetes-version": spec.Spec.Kubernetes.Version,
		"os-family":          spec.Spec.OS.Family,
		"os-version":         spec.Spec.OS.Version,
	}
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

	// 6. Trigger one-shot CreateImage build & validate phase!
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

	// 7. Poll GetImage until AVAILABLE (or FAILED/CANCELLED).
	amiID, err := a.waitForEC2ImageBuilder(ctx, ibCli, imageBuildARN)
	if err != nil {
		return nil, err
	}
	a.logf("[aws-ec2-ib] Windows AMI AVAILABLE: %s in %s\n", amiID, region)

	return &PublishResult{
		Type:     output.Type,
		Target:   region,
		Location: amiID,
		Metadata: map[string]string{
			"aws.region":          region,
			"aws.amiId":           amiID,
			"aws.imageBuildArn":   imageBuildARN,
			"aws.instanceProfile": profileName,
			"aws.parentImage":     parentImage,
			"kubernetes.version":  spec.Spec.Kubernetes.Version,
			"os.family":           spec.Spec.OS.Family,
			"os.version":          spec.Spec.OS.Version,
		},
	}, nil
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
