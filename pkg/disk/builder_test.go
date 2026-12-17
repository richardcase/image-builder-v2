package disk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

func TestComputeUEFILayoutAndAssembleDisk(t *testing.T) {
	tmp := t.TempDir()

	espPath := filepath.Join(tmp, "esp.img")
	rootPath := filepath.Join(tmp, "root.ext4")
	outRaw := filepath.Join(tmp, "disk.raw")

	espPayload := bytes.Repeat([]byte("E"), 2*1024*1024)  // 2 MiB
	rootPayload := bytes.Repeat([]byte("R"), 4*1024*1024) // 4 MiB

	if err := os.WriteFile(espPath, espPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootPath, rootPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	layout, err := AssembleUEFIDisk(espPath, rootPath, outRaw)
	if err != nil {
		t.Fatalf("AssembleUEFIDisk failed: %v", err)
	}

	if layout.ESPStart != 2048 {
		t.Fatalf("expected ESP start sector 2048, got %d", layout.ESPStart)
	}
	if layout.RootStart%AlignmentSector != 0 {
		t.Fatalf("expected RootStart %d to be 1 MiB aligned", layout.RootStart)
	}

	// Re-open with go-diskfs and validate GPT partition table!
	d, err := diskfs.Open(outRaw, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatalf("open assembled disk: %v", err)
	}
	defer d.Close()

	pt, err := d.GetPartitionTable()
	if err != nil {
		t.Fatalf("read GPT partition table: %v", err)
	}
	gptTable, ok := pt.(*gpt.Table)
	if !ok {
		t.Fatalf("expected *gpt.Table, got %T", pt)
	}
	if len(gptTable.Partitions) != 2 {
		t.Fatalf("expected 2 GPT partitions, got %d", len(gptTable.Partitions))
	}
	if gptTable.Partitions[0].Name != "ESP" || gptTable.Partitions[1].Name != "root" {
		t.Fatalf("unexpected partition names: %q, %q", gptTable.Partitions[0].Name, gptTable.Partitions[1].Name)
	}

	// Verify partition contents written at exact offsets.
	f, err := os.Open(outRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Verify Protective MBR is written at LBA 0 (required by UEFI firmware!).
	mbr := make([]byte, 512)
	if _, err := f.ReadAt(mbr, 0); err != nil {
		t.Fatal(err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA {
		t.Fatalf("expected MBR boot signature 0x55AA at LBA 0, got 0x%02x%02x", mbr[510], mbr[511])
	}
	if mbr[450] != 0xEE {
		t.Fatalf("expected GPT Protective MBR partition type 0xEE at offset 450, got 0x%02x", mbr[450])
	}

	buf := make([]byte, 16)
	if _, err := f.ReadAt(buf, int64(layout.ESPStart*SectorSize)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, bytes.Repeat([]byte("E"), 16)) {
		t.Fatalf("ESP payload mismatch at sector %d", layout.ESPStart)
	}

	if _, err := f.ReadAt(buf, int64(layout.RootStart*SectorSize)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, bytes.Repeat([]byte("R"), 16)) {
		t.Fatalf("root payload mismatch at sector %d", layout.RootStart)
	}
}

func TestBuildGCPTarGzAndOVA(t *testing.T) {
	tmp := t.TempDir()
	raw := filepath.Join(tmp, "disk.raw")
	if err := os.WriteFile(raw, bytes.Repeat([]byte{0x42}, 1024*1024), 0o644); err != nil {
		t.Fatal(err)
	}

	// Test GCP tar.gz
	gcpOut := filepath.Join(tmp, "image.tar.gz")
	if err := BuildGCPTarGz(raw, gcpOut); err != nil {
		t.Fatalf("BuildGCPTarGz failed: %v", err)
	}
	f, err := os.Open(gcpOut)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Name != "disk.raw" || hdr.Size != 1024*1024 {
		t.Fatalf("unexpected GCP tar entry: name=%q size=%d", hdr.Name, hdr.Size)
	}

	// Test OVA (uses qemu-img convert)
	ovaOut := filepath.Join(tmp, "capi-node.ova")
	if err := BuildOVA(context.Background(), raw, ovaOut, "capi-node"); err != nil {
		t.Fatalf("BuildOVA failed: %v", err)
	}
	of, err := os.Open(ovaOut)
	if err != nil {
		t.Fatal(err)
	}
	defer of.Close()
	otr := tar.NewReader(of)
	var names []string
	for {
		h, err := otr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if len(names) != 3 || !strings.HasSuffix(names[0], ".ovf") || !strings.HasSuffix(names[1], ".mf") || !strings.HasSuffix(names[2], ".vmdk") {
		t.Fatalf("unexpected OVA archive order/entries: %v", names)
	}
}

func TestComputeHybridLayoutAndAssembleDisk(t *testing.T) {
	tmp := t.TempDir()

	bootPath := filepath.Join(tmp, "bios-boot.img")
	corePath := filepath.Join(tmp, "bios-core.img")
	espPath := filepath.Join(tmp, "esp.img")
	rootPath := filepath.Join(tmp, "root.ext4")
	outRaw := filepath.Join(tmp, "hybrid.raw")

	bootPayload := bytes.Repeat([]byte{0x90}, 512)
	corePayload := bytes.Repeat([]byte{0xCC}, 32*1024) // 64 sectors
	espPayload := bytes.Repeat([]byte("E"), 2*1024*1024)
	rootPayload := bytes.Repeat([]byte("R"), 4*1024*1024)

	for p, b := range map[string][]byte{
		bootPath: bootPayload,
		corePath: corePayload,
		espPath:  espPayload,
		rootPath: rootPayload,
	} {
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	layout, err := AssembleHybridDisk(bootPath, corePath, espPath, rootPath, outRaw)
	if err != nil {
		t.Fatalf("AssembleHybridDisk failed: %v", err)
	}
	if layout.BIOSStart != 2048 || layout.ESPStart != 4096 {
		t.Fatalf("unexpected hybrid layout sectors: BIOSStart=%d ESPStart=%d", layout.BIOSStart, layout.ESPStart)
	}

	d, err := diskfs.Open(outRaw, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	pt, err := d.GetPartitionTable()
	if err != nil {
		t.Fatal(err)
	}
	gptTable := pt.(*gpt.Table)
	if len(gptTable.Partitions) != 3 {
		t.Fatalf("expected 3 GPT partitions (BIOS, ESP, root), got %d", len(gptTable.Partitions))
	}
	if gptTable.Partitions[0].Name != "BIOS" || gptTable.Partitions[1].Name != "ESP" || gptTable.Partitions[2].Name != "root" {
		t.Fatalf("unexpected partition names: %q, %q, %q", gptTable.Partitions[0].Name, gptTable.Partitions[1].Name, gptTable.Partitions[2].Name)
	}
	if gptTable.Partitions[0].Type != gpt.BIOSBoot {
		t.Fatalf("expected BIOSBoot partition type, got %v", gptTable.Partitions[0].Type)
	}

	f, err := os.Open(outRaw)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	// Verify Protective MBR is intact AND GRUB boot.img kernel LBA at 0x5c points to BIOSStart (2048).
	mbr := make([]byte, 512)
	if _, err := f.ReadAt(mbr, 0); err != nil {
		t.Fatal(err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA || mbr[450] != 0xEE {
		t.Fatalf("protective MBR damaged: sig=0x%02x%02x type=0x%02x", mbr[510], mbr[511], mbr[450])
	}
	if gotLBA := binary.LittleEndian.Uint64(mbr[grubBootKernelSectorOffset : grubBootKernelSectorOffset+8]); gotLBA != layout.BIOSStart {
		t.Fatalf("expected GRUB boot.img core LBA %d at 0x5c, got %d", layout.BIOSStart, gotLBA)
	}

	// Verify core.img diskboot blocklist at BIOSStart*512 + 0x1f4 points to BIOSStart+1 with 63 sectors and segment 0x0820.
	coreSec0 := make([]byte, 512)
	if _, err := f.ReadAt(coreSec0, int64(layout.BIOSStart*SectorSize)); err != nil {
		t.Fatal(err)
	}
	gotStart := binary.LittleEndian.Uint64(coreSec0[grubDiskbootBlocklistOff : grubDiskbootBlocklistOff+8])
	gotLen := binary.LittleEndian.Uint16(coreSec0[grubDiskbootBlocklistOff+8 : grubDiskbootBlocklistOff+10])
	gotSeg := binary.LittleEndian.Uint16(coreSec0[grubDiskbootBlocklistOff+10 : grubDiskbootBlocklistOff+12])
	if gotStart != layout.BIOSStart+1 || gotLen != 63 || gotSeg != grubCoreLoadSegment {
		t.Fatalf("unexpected core.img blocklist: start=%d len=%d seg=0x%04x", gotStart, gotLen, gotSeg)
	}
}
