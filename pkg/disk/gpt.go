package disk

import (
	"encoding/binary"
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

	// GRUB2 i386-pc binary header offsets (from upstream grub/include/grub/i386/pc/boot.h).
	grubBootKernelSectorOffset = 0x5c  // uint64 LE in boot.img: starting LBA of core.img
	grubMBRCodeLength          = 440   // bytes 0..439 of LBA 0 (preserves Protective MBR table at 446..511)
	grubDiskbootBlocklistOff   = 0x1f4 // 500..511 in core.img sector 0: {uint64 start, uint16 len, uint16 segment}
	grubCoreLoadSegment        = 0x0820
)

// PartitionLayout describes the computed GPT sector offsets for a bootable UEFI or hybrid UEFI+BIOS disk.
type PartitionLayout struct {
	TotalBytes uint64
	BIOSStart  uint64 // sector (non-zero for hybrid UEFI+BIOS disks)
	BIOSEnd    uint64 // sector (inclusive)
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

// ComputeHybridLayout calculates 1 MiB-aligned GPT sector offsets for BIOS Boot (EF02) + ESP + Root partitions,
// enabling a single disk image to boot on both UEFI (AWS Nitro) and Legacy BIOS (AWS Non-Nitro Xen HVM).
func ComputeHybridLayout(espBytes, rootBytes uint64) (PartitionLayout, error) {
	if espBytes == 0 || rootBytes == 0 {
		return PartitionLayout{}, fmt.Errorf("partition sizes must be > 0 (esp=%d, root=%d)", espBytes, rootBytes)
	}

	biosStart := AlignmentSector                 // sector 2048 (1 MiB)
	biosEnd := biosStart + AlignmentSector - 1   // 1 MiB BIOS Boot Partition (sectors 2048..4095)
	espSectors := alignUpSectors(espBytes)
	rootSectors := alignUpSectors(rootBytes)

	espStart := alignUpTo(biosEnd+1, AlignmentSector)
	espEnd := espStart + espSectors - 1

	rootStart := alignUpTo(espEnd+1, AlignmentSector)
	rootEnd := rootStart + rootSectors - 1

	totalSectors := rootEnd + 1 + AlignmentSector
	return PartitionLayout{
		TotalBytes: totalSectors * SectorSize,
		BIOSStart:  biosStart,
		BIOSEnd:    biosEnd,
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

// AssembleHybridDisk creates a GPT raw disk image supporting BOTH UEFI (AWS Nitro) and Legacy BIOS
// (AWS Non-Nitro Xen HVM) completely rootlessly (zero losetup, zero sudo):
//   - Partition 1: 1 MiB BIOS Boot Partition (EF02) containing GRUB i386-pc core.img
//   - Partition 2: FAT32 EFI System Partition containing GRUB x86_64-efi BOOTX64.EFI
//   - Partition 3: ext4 root filesystem (LABEL=root)
//   - LBA 0 bytes 0..439: GRUB boot.img patched with core.img LBA (preserving Protective MBR at 446..511)
func AssembleHybridDisk(biosBootImgPath, biosCoreImgPath, espImgPath, rootImgPath, outPath string) (PartitionLayout, error) {
	espInfo, err := os.Stat(espImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("stat esp image: %w", err)
	}
	rootInfo, err := os.Stat(rootImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("stat root image: %w", err)
	}
	bootImg, err := os.ReadFile(biosBootImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("read grub boot.img: %w", err)
	}
	if len(bootImg) < grubMBRCodeLength {
		return PartitionLayout{}, fmt.Errorf("grub boot.img too small (%d bytes)", len(bootImg))
	}
	coreImg, err := os.ReadFile(biosCoreImgPath)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("read grub core.img: %w", err)
	}
	if len(coreImg) <= int(SectorSize) {
		return PartitionLayout{}, fmt.Errorf("grub core.img too small (%d bytes)", len(coreImg))
	}

	layout, err := ComputeHybridLayout(uint64(espInfo.Size()), uint64(rootInfo.Size()))
	if err != nil {
		return PartitionLayout{}, err
	}
	biosPartBytes := (layout.BIOSEnd - layout.BIOSStart + 1) * SectorSize
	if uint64(len(coreImg)) > biosPartBytes {
		return PartitionLayout{}, fmt.Errorf("grub core.img (%d bytes) exceeds BIOS boot partition (%d bytes)", len(coreImg), biosPartBytes)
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
				Start: layout.BIOSStart,
				End:   layout.BIOSEnd,
				Type:  gpt.BIOSBoot,
				Name:  "BIOS",
			},
			{
				Index: 2,
				Start: layout.ESPStart,
				End:   layout.ESPEnd,
				Type:  gpt.EFISystemPartition,
				Name:  "ESP",
			},
			{
				Index: 3,
				Start: layout.RootStart,
				End:   layout.RootEnd,
				Type:  gpt.LinuxFilesystem,
				Name:  "root",
			},
		},
	}

	if err := d.Partition(table); err != nil {
		_ = d.Close()
		return PartitionLayout{}, fmt.Errorf("write hybrid GPT partition table: %w", err)
	}
	if err := d.Close(); err != nil {
		return PartitionLayout{}, fmt.Errorf("close partitioned disk: %w", err)
	}

	rawFile, err := os.OpenFile(outPath, os.O_RDWR, 0o644)
	if err != nil {
		return PartitionLayout{}, fmt.Errorf("reopen raw disk %s: %w", outPath, err)
	}
	defer rawFile.Close()

	// Patch GRUB boot.img with core.img starting LBA and write bytes 0..439 into MBR (preserving Protective MBR).
	patchedBoot := append([]byte(nil), bootImg[:grubMBRCodeLength]...)
	binary.LittleEndian.PutUint64(patchedBoot[grubBootKernelSectorOffset:grubBootKernelSectorOffset+8], layout.BIOSStart)
	if _, err := rawFile.WriteAt(patchedBoot, 0); err != nil {
		return PartitionLayout{}, fmt.Errorf("write GRUB MBR boot code: %w", err)
	}

	// Patch core.img's diskboot.img sector-0 blocklist so it loads the rest of core.img from BIOSStart+1.
	patchedCore := append([]byte(nil), coreImg...)
	coreSectors := uint64(len(patchedCore)+int(SectorSize)-1) / SectorSize
	binary.LittleEndian.PutUint64(patchedCore[grubDiskbootBlocklistOff:grubDiskbootBlocklistOff+8], layout.BIOSStart+1)
	binary.LittleEndian.PutUint16(patchedCore[grubDiskbootBlocklistOff+8:grubDiskbootBlocklistOff+10], uint16(coreSectors-1))
	binary.LittleEndian.PutUint16(patchedCore[grubDiskbootBlocklistOff+10:grubDiskbootBlocklistOff+12], grubCoreLoadSegment)
	if _, err := rawFile.WriteAt(patchedCore, int64(layout.BIOSStart*SectorSize)); err != nil {
		return PartitionLayout{}, fmt.Errorf("write GRUB BIOS core.img: %w", err)
	}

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
