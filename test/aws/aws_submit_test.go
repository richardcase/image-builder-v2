//go:build aws

package awstest

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type cliBuildSummary struct {
	Name      string `json:"name"`
	Duration  string `json:"duration"`
	Published []struct {
		Type     string            `json:"type"`
		Target   string            `json:"target"`
		Location string            `json:"location"`
		Metadata map[string]string `json:"metadata"`
	} `json:"published"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func runBuildSpec(t *testing.T, specRelPath string, timeout time.Duration) cliBuildSummary {
	t.Helper()
	root := repoRoot(t)
	bin := filepath.Join(root, "bin", "image-builder")
	if _, err := os.Stat(bin); err != nil {
		cmd := exec.Command("go", "build", "-o", bin, "./cmd/image-builder")
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build CLI failed: %v\n%s", err, string(out))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	args := []string{"build", "-f", filepath.Join(root, specRelPath)}
	if extraLabels := strings.TrimSpace(os.Getenv("AWS_LABELS")); extraLabels != "" {
		for _, pair := range strings.Split(extraLabels, ",") {
			if pair = strings.TrimSpace(pair); pair != "" {
				args = append(args, "--label", pair)
			}
		}
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("image-builder %v failed: %v", args, err)
	}

	var summary cliBuildSummary
	if err := json.Unmarshal(out, &summary); err != nil {
		t.Fatalf("parse CLI build JSON output: %v\nraw:\n%s", err, string(out))
	}
	if len(summary.Published) == 0 || !strings.HasPrefix(summary.Published[0].Location, "ami-") {
		t.Fatalf("expected published AMI ID, got %+v", summary.Published)
	}
	return summary
}

func TestLiveAWSUbuntuAMI(t *testing.T) {
	summary := runBuildSpec(t, "examples/ubuntu-2404-aws.yaml", 15*time.Minute)
	pub := summary.Published[0]
	amiID := pub.Location
	region := pub.Target
	t.Logf("Published Ubuntu 24.04 hybrid AMI %s in %s (duration=%s, metadata=%v)", amiID, region, summary.Duration, pub.Metadata)

	ctx := context.Background()
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatalf("load AWS config: %v", err)
	}
	ec2Cli := ec2.NewFromConfig(cfg)

	if os.Getenv("AWS_CLEANUP_AMI") == "1" {
		defer cleanupAMI(t, ec2Cli, amiID, pub.Metadata["aws.snapshotId"])
	}

	desc, err := ec2Cli.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: []string{amiID}})
	if err != nil || len(desc.Images) == 0 {
		t.Fatalf("DescribeImages %s failed: %v", amiID, err)
	}
	img := desc.Images[0]
	if img.State != ec2types.ImageStateAvailable {
		t.Errorf("expected AMI state available, got %s", img.State)
	}
	if img.BootMode != ec2types.BootModeValuesUefiPreferred {
		t.Errorf("expected BootMode uefi-preferred (Nitro UEFI + Non-Nitro BIOS), got %s", img.BootMode)
	}
	if !aws.ToBool(img.EnaSupport) {
		t.Errorf("expected EnaSupport=true")
	}
	if aws.ToString(img.SriovNetSupport) != "simple" {
		t.Errorf("expected SriovNetSupport=simple, got %q", aws.ToString(img.SriovNetSupport))
	}
	assertAMILabels(t, img.Tags)

	if os.Getenv("AWS_BOOT_TEST") == "1" {
		instType := os.Getenv("AWS_INSTANCE_TYPE")
		if instType == "" {
			instType = "t3.small"
		}
		smokeBootInstance(t, ec2Cli, amiID, ec2types.InstanceType(instType))
	}
}

func TestLiveAWSWindowsAMI(t *testing.T) {
	summary := runBuildSpec(t, "examples/windows-2022-aws-live.yaml", 60*time.Minute)
	pub := summary.Published[0]
	amiID := pub.Location
	region := pub.Target
	t.Logf("Published Windows Server 2022 AMI %s in %s (duration=%s, metadata=%v)", amiID, region, summary.Duration, pub.Metadata)

	ctx := context.Background()
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatalf("load AWS config: %v", err)
	}
	ec2Cli := ec2.NewFromConfig(cfg)

	if os.Getenv("AWS_CLEANUP_AMI") == "1" {
		defer cleanupAMI(t, ec2Cli, amiID, "")
	}

	desc, err := ec2Cli.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: []string{amiID}})
	if err != nil || len(desc.Images) == 0 {
		t.Fatalf("DescribeImages %s failed: %v", amiID, err)
	}
	img := desc.Images[0]
	if img.State != ec2types.ImageStateAvailable {
		t.Errorf("expected AMI state available, got %s", img.State)
	}
	if !strings.Contains(strings.ToLower(aws.ToString(img.PlatformDetails)), "windows") {
		t.Errorf("expected Windows PlatformDetails, got %q", aws.ToString(img.PlatformDetails))
	}
	assertAMILabels(t, img.Tags)
}

func assertAMILabels(t *testing.T, tags []ec2types.Tag) {
	t.Helper()
	got := map[string]string{}
	for _, tg := range tags {
		got[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
	}
	if got["built-by"] != "image-builder-v2" {
		t.Errorf("expected spec metadata label built-by=image-builder-v2 on AMI, got tags=%v", got)
	}
	if extra := strings.TrimSpace(os.Getenv("AWS_LABELS")); extra != "" {
		for _, pair := range strings.Split(extra, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if ok && got[strings.TrimSpace(k)] != v {
				t.Errorf("expected CLI label %s=%q on AMI, got %q (all tags=%v)", k, v, got[strings.TrimSpace(k)], got)
			}
		}
	}
}

func smokeBootInstance(t *testing.T, ec2Cli *ec2.Client, amiID string, instType ec2types.InstanceType) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	t.Logf("Launching smoke-boot EC2 instance (%s) from %s...", instType, amiID)
	runIn := &ec2.RunInstancesInput{
		ImageId:      aws.String(amiID),
		InstanceType: instType,
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeInstance,
				Tags:         []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("image-builder-v2-smoke-test")}},
			},
		},
	}
	if sub := os.Getenv("AWS_SUBNET_ID"); sub != "" {
		runIn.SubnetId = aws.String(sub)
	}
	runOut, err := ec2Cli.RunInstances(ctx, runIn)
	if err != nil || len(runOut.Instances) == 0 {
		t.Fatalf("RunInstances (%s) failed: %v", instType, err)
	}
	instID := aws.ToString(runOut.Instances[0].InstanceId)
	defer func() {
		t.Logf("Terminating smoke-boot EC2 instance %s...", instID)
		_, _ = ec2Cli.TerminateInstances(context.Background(), &ec2.TerminateInstancesInput{InstanceIds: []string{instID}})
	}()

	waiter := ec2.NewInstanceStatusOkWaiter(ec2Cli)
	if err := waiter.Wait(ctx, &ec2.DescribeInstanceStatusInput{InstanceIds: []string{instID}}, 8*time.Minute); err != nil {
		t.Fatalf("instance %s (%s) did not pass EC2 status checks: %v", instID, instType, err)
	}
	t.Logf("EC2 smoke-boot instance %s (%s) passed 2/2 status checks!", instID, instType)
}

func cleanupAMI(t *testing.T, ec2Cli *ec2.Client, amiID, snapshotID string) {
	t.Helper()
	ctx := context.Background()
	t.Logf("Cleaning up AMI %s (snapshot=%s)...", amiID, snapshotID)
	_, _ = ec2Cli.DeregisterImage(ctx, &ec2.DeregisterImageInput{ImageId: aws.String(amiID)})
	if snapshotID != "" {
		_, _ = ec2Cli.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapshotID)})
	}
}
