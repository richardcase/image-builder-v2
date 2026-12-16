package disk

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BuildGCPTarGz packages a raw disk image as a GCP Compute Engine compatible GNU tar.gz archive
// containing a single root entry named "disk.raw".
func BuildGCPTarGz(rawPath, outTarGzPath string) error {
	info, err := os.Stat(rawPath)
	if err != nil {
		return fmt.Errorf("stat raw disk %s: %w", rawPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(outTarGzPath), 0o755); err != nil {
		return err
	}

	outFile, err := os.Create(outTarGzPath)
	if err != nil {
		return fmt.Errorf("create gcp tar.gz %s: %w", outTarGzPath, err)
	}
	defer outFile.Close()

	gw, err := gzip.NewWriterLevel(outFile, gzip.BestSpeed)
	if err != nil {
		return err
	}
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	hdr := &tar.Header{
		Name:   "disk.raw",
		Mode:   0o644,
		Size:   info.Size(),
		Format: tar.FormatGNU,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}

	src, err := os.Open(rawPath)
	if err != nil {
		return err
	}
	defer src.Close()

	if _, err := io.Copy(tw, src); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

// BuildOVA converts rawPath into a streamOptimized VMDK and packages an OVF descriptor,
// SHA256 manifest (.mf), and VMDK into a standard vSphere-compatible .ova tar archive.
func BuildOVA(ctx context.Context, rawPath, outOVAPath, vmName string) error {
	rawInfo, err := os.Stat(rawPath)
	if err != nil {
		return fmt.Errorf("stat raw disk %s: %w", rawPath, err)
	}
	if vmName == "" {
		vmName = strings.TrimSuffix(filepath.Base(outOVAPath), filepath.Ext(outOVAPath))
	}

	tmpDir, err := os.MkdirTemp("", "ib-ova-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	vmdkName := vmName + "-disk1.vmdk"
	vmdkPath := filepath.Join(tmpDir, vmdkName)
	cmd := exec.CommandContext(ctx, "qemu-img", "convert", "-f", "raw", "-O", "vmdk", "-o", "subformat=streamOptimized", rawPath, vmdkPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("convert raw to streamOptimized vmdk: %w\n%s", err, string(out))
	}

	vmdkInfo, err := os.Stat(vmdkPath)
	if err != nil {
		return err
	}

	ovfName := vmName + ".ovf"
	ovfPath := filepath.Join(tmpDir, ovfName)
	ovfXML := RenderOVFDescriptor(vmName, vmdkName, rawInfo.Size(), vmdkInfo.Size())
	if err := os.WriteFile(ovfPath, []byte(ovfXML), 0o644); err != nil {
		return err
	}

	ovfSum, err := sha256File(ovfPath)
	if err != nil {
		return err
	}
	vmdkSum, err := sha256File(vmdkPath)
	if err != nil {
		return err
	}

	mfName := vmName + ".mf"
	mfPath := filepath.Join(tmpDir, mfName)
	mfContent := fmt.Sprintf("SHA256(%s)= %s\nSHA256(%s)= %s\n", ovfName, ovfSum, vmdkName, vmdkSum)
	if err := os.WriteFile(mfPath, []byte(mfContent), 0o644); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(outOVAPath), 0o755); err != nil {
		return err
	}

	// Per OVF spec, .ovf MUST be the first entry in the .ova tar archive, followed by .mf and .vmdk.
	return writeOVATar(outOVAPath, []ovaEntry{
		{name: ovfName, path: ovfPath},
		{name: mfName, path: mfPath},
		{name: vmdkName, path: vmdkPath},
	})
}

type ovaEntry struct {
	name string
	path string
}

func writeOVATar(outPath string, entries []ovaEntry) error {
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()

	tw := tar.NewWriter(f)
	defer tw.Close()

	for _, e := range entries {
		info, err := os.Stat(e.path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:   e.name,
			Mode:   0o644,
			Size:   info.Size(),
			Format: tar.FormatUSTAR,
		}); err != nil {
			return err
		}
		src, err := os.Open(e.path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		_ = src.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	return tw.Close()
}

// RenderOVFDescriptor produces a vSphere/CAPI-compatible OVF 1.0 XML descriptor (UEFI, vmx-19, pvscsi, vmxnet3).
func RenderOVFDescriptor(vmName, vmdkName string, capacityBytes, populatedBytes int64) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Envelope xmlns="http://schemas.dmtf.org/ovf/envelope/1"
          xmlns:cim="http://schemas.dmtf.org/wbem/wscim/1/common"
          xmlns:ovf="http://schemas.dmtf.org/ovf/envelope/1"
          xmlns:rasd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_ResourceAllocationSettingData"
          xmlns:vmw="http://www.vmware.com/schema/ovf"
          xmlns:vssd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_VirtualSystemSettingData">
  <References>
    <File ovf:href="%s" ovf:id="file1" ovf:size="%d"/>
  </References>
  <DiskSection>
    <Info>Virtual disk information</Info>
    <Disk ovf:capacity="%d" ovf:capacityAllocationUnits="byte" ovf:diskId="vmdisk1" ovf:fileRef="file1" ovf:format="http://www.vmware.com/interfaces/specifications/vmdk.html#streamOptimized" ovf:populatedSize="%d"/>
  </DiskSection>
  <NetworkSection>
    <Info>The list of logical networks</Info>
    <Network ovf:name="VM Network">
      <Description>The VM Network</Description>
    </Network>
  </NetworkSection>
  <VirtualSystem ovf:id="%s">
    <Info>Kubernetes Cluster API Node Image (image-builder v2)</Info>
    <Name>%s</Name>
    <OperatingSystemSection ovf:id="94" vmw:osType="ubuntu64Guest">
      <Info>Linux 64-bit</Info>
    </OperatingSystemSection>
    <VirtualHardwareSection>
      <Info>Virtual hardware requirements</Info>
      <System>
        <vssd:ElementName>Virtual Hardware Family</vssd:ElementName>
        <vssd:InstanceID>0</vssd:InstanceID>
        <vssd:VirtualSystemIdentifier>%s</vssd:VirtualSystemIdentifier>
        <vssd:VirtualSystemType>vmx-19</vssd:VirtualSystemType>
      </System>
      <Item>
        <rasd:ElementName>2 virtual CPU(s)</rasd:ElementName>
        <rasd:InstanceID>1</rasd:InstanceID>
        <rasd:ResourceType>3</rasd:ResourceType>
        <rasd:VirtualQuantity>2</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:AllocationUnits>byte * 2^20</rasd:AllocationUnits>
        <rasd:ElementName>2048MB of memory</rasd:ElementName>
        <rasd:InstanceID>2</rasd:InstanceID>
        <rasd:ResourceType>4</rasd:ResourceType>
        <rasd:VirtualQuantity>2048</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:Address>0</rasd:Address>
        <rasd:ElementName>SCSI Controller 0</rasd:ElementName>
        <rasd:InstanceID>3</rasd:InstanceID>
        <rasd:ResourceSubType>VirtualSCSI</rasd:ResourceSubType>
        <rasd:ResourceType>6</rasd:ResourceType>
      </Item>
      <Item>
        <rasd:AddressOnParent>0</rasd:AddressOnParent>
        <rasd:ElementName>Hard Disk 1</rasd:ElementName>
        <rasd:HostResource>ovf:/disk/vmdisk1</rasd:HostResource>
        <rasd:InstanceID>4</rasd:InstanceID>
        <rasd:Parent>3</rasd:Parent>
        <rasd:ResourceType>17</rasd:ResourceType>
      </Item>
      <Item>
        <rasd:Connection>VM Network</rasd:Connection>
        <rasd:ElementName>Network adapter 1</rasd:ElementName>
        <rasd:InstanceID>5</rasd:InstanceID>
        <rasd:ResourceSubType>VmxNet3</rasd:ResourceSubType>
        <rasd:ResourceType>10</rasd:ResourceType>
      </Item>
      <vmw:Config ovf:required="false" vmw:key="firmware" vmw:value="efi"/>
    </VirtualHardwareSection>
  </VirtualSystem>
</Envelope>
`, vmdkName, populatedBytes, capacityBytes, populatedBytes, vmName, vmName, vmName)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
