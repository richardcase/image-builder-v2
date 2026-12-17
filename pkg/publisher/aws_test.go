package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

type mockEBS struct {
	mu              sync.Mutex
	startTags       map[string]string
	blocks          map[int32]string
	completedBlocks int32
}

func (m *mockEBS) StartSnapshot(_ context.Context, in *ebs.StartSnapshotInput, _ ...func(*ebs.Options)) (*ebs.StartSnapshotOutput, error) {
	m.startTags = map[string]string{}
	for _, t := range in.Tags {
		m.startTags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return &ebs.StartSnapshotOutput{SnapshotId: aws.String("snap-0123456789abcdef0")}, nil
}

func (m *mockEBS) PutSnapshotBlock(_ context.Context, in *ebs.PutSnapshotBlockInput, _ ...func(*ebs.Options)) (*ebs.PutSnapshotBlockOutput, error) {
	data, err := io.ReadAll(in.BlockData)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	expected := base64.StdEncoding.EncodeToString(sum[:])
	if expected != aws.ToString(in.Checksum) {
		return nil, io.ErrUnexpectedEOF
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blocks == nil {
		m.blocks = map[int32]string{}
	}
	m.blocks[aws.ToInt32(in.BlockIndex)] = expected
	return &ebs.PutSnapshotBlockOutput{}, nil
}

func (m *mockEBS) CompleteSnapshot(_ context.Context, in *ebs.CompleteSnapshotInput, _ ...func(*ebs.Options)) (*ebs.CompleteSnapshotOutput, error) {
	m.completedBlocks = aws.ToInt32(in.ChangedBlocksCount)
	return &ebs.CompleteSnapshotOutput{}, nil
}

type mockEC2 struct {
	registered *ec2.RegisterImageInput
}

func (m *mockEC2) DescribeSnapshots(_ context.Context, _ *ec2.DescribeSnapshotsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error) {
	return &ec2.DescribeSnapshotsOutput{
		Snapshots: []ec2types.Snapshot{{State: ec2types.SnapshotStateCompleted}},
	}, nil
}

func (m *mockEC2) RegisterImage(_ context.Context, in *ec2.RegisterImageInput, _ ...func(*ec2.Options)) (*ec2.RegisterImageOutput, error) {
	m.registered = in
	return &ec2.RegisterImageOutput{ImageId: aws.String("ami-0fedcba9876543210")}, nil
}

func TestAWSEBSDirectPublisherSparseUpload(t *testing.T) {
	tmp := t.TempDir()
	rawDisk := filepath.Join(tmp, "disk.raw")

	// Create a 2 MiB (4 EBS blocks) raw disk where blocks 0 and 2 have data, and blocks 1 and 3 are all zeros.
	f, err := os.Create(rawDisk)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(4 * ebsBlockSize); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("GPT_HEADER_BLOCK_0"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("ROOTFS_DATA_BLOCK_2"), 2*ebsBlockSize); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	mEBS := &mockEBS{}
	mEC2 := &mockEC2{}
	pub := NewAWSWithFactory(func(_ context.Context, _ string) (EBSClient, EC2Client, error) {
		return mEBS, mEC2, nil
	}, 2)

	spec := &v1alpha1.ImageBuildSpec{
		Metadata: v1alpha1.ObjectMeta{
			Name:   "ubuntu-aws-test",
			Labels: map[string]string{"owner": "platform", "env": "dev"},
		},
		Spec: v1alpha1.BuildSpecConfig{
			OS:         v1alpha1.OSSpec{Family: v1alpha1.OSFamilyUbuntu, Version: "24.04", Arch: v1alpha1.ArchAMD64, BootMode: v1alpha1.BootModeUEFI},
			Kubernetes: v1alpha1.KubernetesSpec{Version: "v1.37.4"},
		},
	}
	spec.Default()

	res, err := pub.Publish(context.Background(), spec, &osbuilder.BuildResult{
		Family:      v1alpha1.OSFamilyUbuntu,
		RawDiskPath: rawDisk,
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Labels: map[string]string{"env": "prod", "cost-center": "k8s"},
		Config: map[string]string{"imageName": "capi-ubuntu-2404-test"},
	})
	if err != nil {
		t.Fatalf("AWS Publish failed: %v", err)
	}

	if res.Location != "ami-0fedcba9876543210" {
		t.Fatalf("unexpected AMI ID %q", res.Location)
	}
	// Verify sparse optimization: only blocks 0 and 2 should be uploaded!
	if mEBS.completedBlocks != 2 || len(mEBS.blocks) != 2 {
		t.Fatalf("expected 2 non-zero blocks uploaded, got completed=%d map=%d", mEBS.completedBlocks, len(mEBS.blocks))
	}
	if _, ok := mEBS.blocks[0]; !ok {
		t.Errorf("expected block 0 to be uploaded")
	}
	if _, ok := mEBS.blocks[2]; !ok {
		t.Errorf("expected block 2 to be uploaded")
	}
	if mEC2.registered == nil || aws.ToString(mEC2.registered.Name) != "capi-ubuntu-2404-test" {
		t.Fatalf("unexpected RegisterImage input: %+v", mEC2.registered)
	}
	if mEC2.registered.BootMode != ec2types.BootModeValuesUefi {
		t.Errorf("expected UEFI boot mode, got %v", mEC2.registered.BootMode)
	}
	if !aws.ToBool(mEC2.registered.EnaSupport) {
		t.Errorf("expected EnaSupport=true")
	}
	if aws.ToString(mEC2.registered.SriovNetSupport) != "simple" {
		t.Errorf("expected SriovNetSupport=simple for Non-Nitro compatibility, got %q", aws.ToString(mEC2.registered.SriovNetSupport))
	}
	if aws.ToString(mEC2.registered.RootDeviceName) != "/dev/sda1" {
		t.Errorf("expected RootDeviceName=/dev/sda1, got %q", aws.ToString(mEC2.registered.RootDeviceName))
	}
	// Verify custom labels propagated to BOTH EBS Snapshot and AMI tags (output label overrides spec label).
	if mEBS.startTags["owner"] != "platform" || mEBS.startTags["env"] != "prod" || mEBS.startTags["cost-center"] != "k8s" {
		t.Errorf("custom labels missing on EBS Snapshot tags: %v", mEBS.startTags)
	}
	amiTagMap := map[string]string{}
	for _, ts := range mEC2.registered.TagSpecifications {
		for _, tg := range ts.Tags {
			amiTagMap[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
	}
	if amiTagMap["owner"] != "platform" || amiTagMap["env"] != "prod" || amiTagMap["cost-center"] != "k8s" {
		t.Errorf("custom labels missing on AMI tags: %v", amiTagMap)
	}
	if res.Labels["cost-center"] != "k8s" || res.Labels["env"] != "prod" {
		t.Errorf("expected PublishResult.Labels populated, got %v", res.Labels)
	}

	// Verify bootMode: hybrid registers BootMode=uefi-preferred (Nitro UEFI + Non-Nitro Xen BIOS).
	spec.Spec.OS.BootMode = v1alpha1.BootModeHybrid
	if _, err := pub.Publish(context.Background(), spec, &osbuilder.BuildResult{
		Family:      v1alpha1.OSFamilyUbuntu,
		RawDiskPath: rawDisk,
	}, v1alpha1.OutputSpec{
		Type:   v1alpha1.OutputTypeAWSAMI,
		Target: "us-east-1",
		Config: map[string]string{"imageName": "capi-ubuntu-2404-hybrid", "appendTimestamp": "true"},
	}); err != nil {
		t.Fatalf("hybrid AWS Publish failed: %v", err)
	}
	if mEC2.registered.BootMode != ec2types.BootModeValuesUefiPreferred {
		t.Errorf("expected BootMode=uefi-preferred for hybrid disk, got %v", mEC2.registered.BootMode)
	}
}
