package disk

import (
	"fmt"
	"io"
	"os"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

const (
	SectorSize      uint64 = 512
	AlignmentBytes  uint64 = 1024 * 1024 // 1 MiB alignment
	AlignmentSector uint64 = AlignmentBytes / SectorSize
)

// PartitionLayout describes the computed GPT sector offsets for a bootable UEFI disk.
type PartitionLayout struct {
	TotalBytes uint64
	ESPStart   uint64 // sector
	ESPEnd     uint64 // sector (inclusive)
	RootStart  uint64 // sector
	RootEnd    uint64 // sector (inclusive)
}

// ComputeUEFILayout calculates 1 MiB-aligned GPT sector offsets for ESP + Root partitions.
func ComputeUEFILayout(espBytes, rootBytes uint64) (PartitionLayout, error) {
	if espBytes == 0 || rootBytes == 0 {
		return PartitionLayout{}, fmt.Errorf("partition sizes must be > 0 (esp=%d, root=%d)", espBytes, rootBytes)
	}

	espSectors := alignUpSectors(espBytes)
	rootSectors := alignUpSectors(rootBytes)

	espStart := AlignmentSector // sector 2048 (1 MiB)
	espEnd := espStart + espSectors - 1

	rootStart := alignUpTo(espEnd+1, AlignmentSector)
	rootEnd := rootStart + rootSectors - 1

	// Reserve 1 MiB at end for secondary GPT header + entries.
	totalSectors := rootEnd + 1 + AlignmentSector
	return PartitionLayout{
		TotalBytes: totalSectors * SectorSize,
		ESPStart:   espStart,
		ESPEnd:     espEnd,
		RootStart:  rootStart,
		RootEnd:    rootEnd,
	}, nil
}

// AssembleUEFIDisk creates a GPT raw disk image at outPath with ESP (partition 1) and Root (partition 2)
// populated from espImgPath and rootImgPath without requiring root privileges or loop devices.
func AssembleUEFIDisk(espImgPath, rootImgPath, outPath string) (PartitionLayout, error) {
	espInfo, err := os.Stat(espImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("stat esp image: %w", err)
	}
	rootInfo, err := os.Stat(rootImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("stat root image: %w", err)
	}

	layout, err := ComputeUEFILayout(uint64(espInfo.Size()), uint64(rootInfo.Size()))
	if err != nil {
		return PartitionLayout{}, err
	}

	_ = os.Remove(outPath)
	d, err := diskfs.Create(outPath, int64(layout.TotalBytes), diskfs.SectorSizeDefault)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("create raw disk %s: %w", outPath, err)
	}

	table := &gpt.Table{
		LogicalSectorSize:  int(SectorSize),
		PhysicalSectorSize: int(SectorSize),
		ProtectiveMBR:      true,
		Partitions: []*gpt.Partition{
			{
				Index: 1,
				Start: layout.ESPStart,
				End:   layout.ESPEnd,
				Type:  gpt.EFISystemPartition,
				Name:  "ESP",
			},
			{
				Index: 2,
				Start: layout.RootStart,
				End:   layout.RootEnd,
				Type:  gpt.LinuxFilesystem,
				Name:  "root",
			},
		},
	}

	if err := d.Partition(table); err != nil {
		_ = d.Close()
		return PartitionLayout{}, fmt.Errorf("write GPT partition table: %w", err)
	}
	if err := d.Close(); err != nil {
		return PartitionLayout{}, fmt.Errorf("close partitioned disk: %w", err)
	}

	// Copy ESP and Root filesystem images into their exact partition byte offsets.
	rawFile, err := os.OpenFile(outPath, os.O_RDWR, 0o644)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("reopen raw disk %s: %w", outPath, err)
	}
	defer rawFile.Close()

	if err := copyFileAtOffset(rawFile, espImgPath, int64(layout.ESPStart*SectorSize)); err != nil {
		return PartitionLayout{}, fmt.Errorf("write ESP image: %w", err)
	}
	if err := copyFileAtOffset(rawFile, rootImgPath, int64(layout.RootStart*SectorSize)); err != nil {
		return PartitionLayout{}, fmt.Errorf("write rootfs image: %w", err)
	}

	return layout, nil
}

func copyFileAtOffset(dst *os.File, srcPath string, offset int64) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	if _, err := dst.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return err
}

func alignUpSectors(bytes uint64) uint64 {
	sectors := (bytes + SectorSize - 1) / SectorSize
	return alignUpTo(sectors, AlignmentSector)
}

func alignUpTo(v, align uint64) uint64 {
	rem := v % align
	if rem == 0 {
		return v
	}
	return v + (align - rem)
}
