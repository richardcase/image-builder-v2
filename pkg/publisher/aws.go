package publisher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	ebstypes "github.com/aws/aws-sdk-go-v2/service/ebs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

const (
	ebsBlockSize       = 512 * 1024 // EBS Direct API fixed block size: 512 KiB
	gibBytes     int64 = 1024 * 1024 * 1024
)

// EBSClient is the minimal subset of AWS EBS Direct APIs needed for zero-VM snapshot uploads.
type EBSClient interface {
	StartSnapshot(ctx context.Context, params *ebs.StartSnapshotInput, optFns ...func(*ebs.Options)) (*ebs.StartSnapshotOutput, error)
	PutSnapshotBlock(ctx context.Context, params *ebs.PutSnapshotBlockInput, optFns ...func(*ebs.Options)) (*ebs.PutSnapshotBlockOutput, error)
	CompleteSnapshot(ctx context.Context, params *ebs.CompleteSnapshotInput, optFns ...func(*ebs.Options)) (*ebs.CompleteSnapshotOutput, error)
}

// EC2Client is the minimal subset of AWS EC2 APIs needed for registering an AMI from a snapshot.
type EC2Client interface {
	DescribeSnapshots(ctx context.Context, params *ec2.DescribeSnapshotsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error)
	RegisterImage(ctx context.Context, params *ec2.RegisterImageInput, optFns ...func(*ec2.Options)) (*ec2.RegisterImageOutput, error)
}

// AWSClientFactory creates region-scoped EBS and EC2 clients (overridable in tests).
type AWSClientFactory func(ctx context.Context, region string) (EBSClient, EC2Client, error)

// AWS publishes raw disk images directly to AWS AMIs via EBS Direct APIs (Linux, zero builder VM)
// and submits Windows Server recipes via AWS EC2 Image Builder (zero Packer).
type AWS struct {
	clientFactory   AWSClientFactory
	ibClientFactory ImageBuilderClientFactory
	logWriter       io.Writer
	concurrency     int
	pollInterval    time.Duration
	ibPollInterval  time.Duration
	iamSettleWait   time.Duration
}

// NewAWS creates an AWS AMI publisher backed by default AWS SDK v2 credentials.
func NewAWS() *AWS {
	return &AWS{
		clientFactory:   defaultAWSClients,
		ibClientFactory: defaultImageBuilderClients,
		logWriter:       os.Stderr,
		concurrency:     8,
		pollInterval:    3 * time.Second,
		ibPollInterval:  30 * time.Second,
		iamSettleWait:   10 * time.Second,
	}
}

// WithLogWriter sets the progress log writer for live AWS operations.
func (a *AWS) WithLogWriter(w io.Writer) *AWS {
	a.logWriter = w
	return a
}

// NewAWSWithFactory creates an AWS AMI publisher with a custom client factory (for unit testing).
func NewAWSWithFactory(factory AWSClientFactory, concurrency int) *AWS {
	if concurrency <= 0 {
		concurrency = 4
	}
	return &AWS{
		clientFactory:   factory,
		ibClientFactory: defaultImageBuilderClients,
		logWriter:       io.Discard,
		concurrency:     concurrency,
		pollInterval:    10 * time.Millisecond,
		ibPollInterval:  10 * time.Millisecond,
		iamSettleWait:   0,
	}
}

// NewAWSWithImageBuilderFactory creates an AWS publisher with a custom EC2 Image Builder + IAM factory (for unit testing).
func NewAWSWithImageBuilderFactory(factory ImageBuilderClientFactory) *AWS {
	return &AWS{
		clientFactory:   defaultAWSClients,
		ibClientFactory: factory,
		logWriter:       io.Discard,
		concurrency:     4,
		pollInterval:    10 * time.Millisecond,
		ibPollInterval:  10 * time.Millisecond,
		iamSettleWait:   0,
	}
}

func (a *AWS) logf(format string, args ...any) {
	if a.logWriter != nil {
		fmt.Fprintf(a.logWriter, format, args...)
	}
}

func defaultAWSClients(ctx context.Context, region string) (EBSClient, EC2Client, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, nil, fmt.Errorf("load AWS config for region %q: %w", region, err)
	}
	return ebs.NewFromConfig(cfg), ec2.NewFromConfig(cfg), nil
}

func (a *AWS) Supports(outputType string) bool {
	return outputType == v1alpha1.OutputTypeAWSAMI
}

func (a *AWS) Publish(ctx context.Context, spec *v1alpha1.ImageBuildSpec, artifact *osbuilder.BuildResult, output v1alpha1.OutputSpec) (*PublishResult, error) {
	if artifact.PrimaryKind == osbuilder.ArtifactRecipeDir && spec.Spec.OS.Family == v1alpha1.OSFamilyWindows {
		return a.publishWindowsEC2ImageBuilder(ctx, spec, artifact, output)
	}
	if artifact.RawDiskPath == "" {
		return nil, fmt.Errorf("aws-ami publisher requires a raw disk image or windows recipe dir (builder %q did not produce one)", artifact.Family)
	}

	region := output.Target
	if envRegion := os.Getenv("AWS_REGION"); envRegion != "" {
		region = envRegion
	}
	ebsCli, ec2Cli, err := a.clientFactory(ctx, region)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(artifact.RawDiskPath)
	if err != nil {
		return nil, fmt.Errorf("open raw disk %s: %w", artifact.RawDiskPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	volumeGiB := (info.Size() + gibBytes - 1) / gibBytes
	if volumeGiB < 1 {
		volumeGiB = 1
	}

	imageName := output.Config["imageName"]
	if imageName == "" {
		imageName = fmt.Sprintf("capi-%s-%s-%s-%s", spec.Spec.OS.Family, spec.Spec.OS.Version, spec.Spec.Kubernetes.Version, spec.Spec.OS.Arch)
	}
	if output.Config["appendTimestamp"] == "true" {
		imageName = fmt.Sprintf("%s-%s", imageName, time.Now().UTC().Format("20060102-150405"))
	}
	desc := fmt.Sprintf("Kubernetes %s (%s %s %s %s) built by image-builder v2", spec.Spec.Kubernetes.Version, spec.Spec.OS.Family, spec.Spec.OS.Version, spec.Spec.OS.Arch, spec.Spec.OS.BootMode)

	// Compute merged tags (defaults < metadata.labels < outputs[].labels < CLI --label).
	labels := spec.EffectiveLabels(output, map[string]string{
		"Name":               imageName,
		"image-builder-v2":   "true",
		"kubernetes-version": spec.Spec.Kubernetes.Version,
		"os-family":          spec.Spec.OS.Family,
		"os-version":         spec.Spec.OS.Version,
		"boot-mode":          spec.Spec.OS.BootMode,
	})

	// 1. Start EBS Direct Snapshot.
	a.logf("[aws-ebs] starting %d GiB snapshot in %s for %s...\n", volumeGiB, region, imageName)
	startOut, err := ebsCli.StartSnapshot(ctx, &ebs.StartSnapshotInput{
		VolumeSize:  aws.Int64(volumeGiB),
		Description: aws.String(desc),
		Tags:        toEBSTags(labels),
	})
	if err != nil {
		return nil, fmt.Errorf("ebs StartSnapshot: %w", err)
	}
	snapshotID := aws.ToString(startOut.SnapshotId)
	a.logf("[aws-ebs] snapshot %s created; streaming non-zero 512 KiB blocks...\n", snapshotID)

	// 2. Stream non-zero 512 KiB blocks concurrently via PutSnapshotBlock.
	changedBlocks, err := a.uploadBlocks(ctx, ebsCli, f, info.Size(), snapshotID)
	if err != nil {
		return nil, err
	}
	a.logf("[aws-ebs] uploaded %d non-zero blocks (%.1f MiB); finalizing snapshot %s...\n", changedBlocks, float64(changedBlocks)*0.5, snapshotID)

	// 3. Finalize snapshot.
	if _, err := ebsCli.CompleteSnapshot(ctx, &ebs.CompleteSnapshotInput{
		SnapshotId:         aws.String(snapshotID),
		ChangedBlocksCount: aws.Int32(changedBlocks),
	}); err != nil {
		return nil, fmt.Errorf("ebs CompleteSnapshot %s: %w", snapshotID, err)
	}

	// 4. Wait until snapshot reaches "completed" state.
	a.logf("[aws-ebs] waiting for snapshot %s to reach completed state...\n", snapshotID)
	if err := a.waitForSnapshot(ctx, ec2Cli, snapshotID); err != nil {
		return nil, err
	}

	// 5. Register HVM + ENA + SR-IOV + UEFI/UEFI-Preferred AMI directly from the snapshot.
	// BootMode "uefi-preferred" (when spec.os.bootMode == "hybrid") boots UEFI on AWS Nitro
	// and Legacy BIOS on AWS Non-Nitro Xen HVM instances (t2, m4, c4, r4, etc.).
	arch := ec2types.ArchitectureValuesX8664
	if spec.Spec.OS.Arch == v1alpha1.ArchARM64 {
		arch = ec2types.ArchitectureValuesArm64
	}
	bootMode := ec2types.BootModeValuesUefiPreferred
	if spec.Spec.OS.BootMode == v1alpha1.BootModeUEFI {
		bootMode = ec2types.BootModeValuesUefi
	}

	regIn := &ec2.RegisterImageInput{
		Name:               aws.String(imageName),
		Description:        aws.String(desc),
		Architecture:       arch,
		RootDeviceName:     aws.String("/dev/sda1"),
		VirtualizationType: aws.String("hvm"),
		EnaSupport:         aws.Bool(true),
		SriovNetSupport:    aws.String("simple"),
		BootMode:           bootMode,
		BlockDeviceMappings: []ec2types.BlockDeviceMapping{
			{
				DeviceName: aws.String("/dev/sda1"),
				Ebs: &ec2types.EbsBlockDevice{
					SnapshotId:          aws.String(snapshotID),
					VolumeSize:          aws.Int32(int32(volumeGiB)),
					VolumeType:          ec2types.VolumeTypeGp3,
					DeleteOnTermination: aws.Bool(true),
				},
			},
		},
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeImage,
				Tags:         toEC2Tags(labels),
			},
		},
	}
	regOut, err := ec2Cli.RegisterImage(ctx, regIn)
	if err != nil {
		return nil, fmt.Errorf("ec2 RegisterImage: %w", err)
	}

	amiID := aws.ToString(regOut.ImageId)
	a.logf("[aws-ebs] registered AMI %s in %s (bootMode=%s, ena=true, sriov=simple, tags=%d)\n", amiID, region, bootMode, len(labels))
	return &PublishResult{
		Type:     output.Type,
		Target:   region,
		Location: amiID,
		Labels:   labels,
		Metadata: map[string]string{
			"aws.region":         region,
			"aws.amiId":          amiID,
			"aws.amiName":        imageName,
			"aws.bootMode":       string(bootMode),
			"aws.snapshotId":     snapshotID,
			"aws.changedBlocks":  fmt.Sprintf("%d", changedBlocks),
			"aws.volumeSizeGiB":  fmt.Sprintf("%d", volumeGiB),
			"kubernetes.version": spec.Spec.Kubernetes.Version,
		},
	}, nil
}

type blockJob struct {
	index int32
	data  []byte
}

func (a *AWS) uploadBlocks(ctx context.Context, ebsCli EBSClient, f *os.File, size int64, snapshotID string) (int32, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan blockJob, a.concurrency*2)
	var changed int32
	var firstErr error
	var errOnce sync.Once
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	for i := 0; i < a.concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				sum := sha256.Sum256(job.data)
				b64 := base64.StdEncoding.EncodeToString(sum[:])
				_, err := ebsCli.PutSnapshotBlock(ctx, &ebs.PutSnapshotBlockInput{
					SnapshotId:        aws.String(snapshotID),
					BlockIndex:        aws.Int32(job.index),
					BlockData:         bytes.NewReader(job.data),
					DataLength:        aws.Int32(int32(len(job.data))),
					Checksum:          aws.String(b64),
					ChecksumAlgorithm: ebstypes.ChecksumAlgorithmChecksumAlgorithmSha256,
				})
				if err != nil {
					recordErr(fmt.Errorf("PutSnapshotBlock index %d: %w", job.index, err))
					return
				}
				n := atomic.AddInt32(&changed, 1)
				if n%250 == 0 {
					a.logf("[aws-ebs] uploaded %d non-zero blocks (%.1f MiB)...\n", n, float64(n)*0.5)
				}
			}
		}()
	}

	totalBlocks := (size + ebsBlockSize - 1) / ebsBlockSize
	for idx := int64(0); idx < totalBlocks; idx++ {
		if ctx.Err() != nil {
			break
		}
		buf := make([]byte, ebsBlockSize)
		n, err := f.ReadAt(buf, idx*ebsBlockSize)
		if err != nil && err != io.EOF {
			recordErr(fmt.Errorf("read disk block %d: %w", idx, err))
			break
		}
		if n == 0 {
			break
		}
		// Sparse optimization: skip all-zero 512 KiB blocks (EBS treats unwritten blocks as zero).
		if isAllZero(buf) {
			continue
		}
		select {
		case jobs <- blockJob{index: int32(idx), data: buf}:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()

	if firstErr != nil {
		return 0, firstErr
	}
	return atomic.LoadInt32(&changed), nil
}

func (a *AWS) waitForSnapshot(ctx context.Context, ec2Cli EC2Client, snapshotID string) error {
	for {
		out, err := ec2Cli.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
			SnapshotIds: []string{snapshotID},
		})
		if err != nil {
			return fmt.Errorf("describe snapshot %s: %w", snapshotID, err)
		}
		if len(out.Snapshots) > 0 {
			switch out.Snapshots[0].State {
			case ec2types.SnapshotStateCompleted:
				return nil
			case ec2types.SnapshotStateError:
				return fmt.Errorf("snapshot %s entered error state: %s", snapshotID, aws.ToString(out.Snapshots[0].StateMessage))
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(a.pollInterval):
		}
	}
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func toEBSTags(labels map[string]string) []ebstypes.Tag {
	keys := sortedKeys(labels)
	tags := make([]ebstypes.Tag, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, ebstypes.Tag{Key: aws.String(k), Value: aws.String(labels[k])})
	}
	return tags
}

func toEC2Tags(labels map[string]string) []ec2types.Tag {
	keys := sortedKeys(labels)
	tags := make([]ec2types.Tag, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, ec2types.Tag{Key: aws.String(k), Value: aws.String(labels[k])})
	}
	return tags
}
