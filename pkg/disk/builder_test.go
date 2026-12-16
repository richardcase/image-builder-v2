package disk

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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
