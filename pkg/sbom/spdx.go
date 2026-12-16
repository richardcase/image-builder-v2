package sbom

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
)

// Document represents an SPDX 2.3 JSON software bill of materials.
type Document struct {
	SPDXVersion       string         `json:"spdxVersion"`
	DataLicense       string         `json:"dataLicense"`
	SPDXID            string         `json:"SPDXID"`
	Name              string         `json:"name"`
	DocumentNamespace string         `json:"documentNamespace"`
	CreationInfo      CreationInfo   `json:"creationInfo"`
	Packages          []Package      `json:"packages"`
	Relationships     []Relationship `json:"relationships"`
}

type CreationInfo struct {
	Created  string   `json:"created"`
	Creators []string `json:"creators"`
}

type Checksum struct {
	Algorithm     string `json:"algorithm"`
	ChecksumValue string `json:"checksumValue"`
}

type ExternalRef struct {
	ReferenceCategory string `json:"referenceCategory"`
	ReferenceType     string `json:"referenceType"`
	ReferenceLocator  string `json:"referenceLocator"`
}

type Package struct {
	Name             string        `json:"name"`
	SPDXID           string        `json:"SPDXID"`
	VersionInfo      string        `json:"versionInfo"`
	DownloadLocation string        `json:"downloadLocation"`
	FilesAnalyzed    bool          `json:"filesAnalyzed"`
	Checksums        []Checksum    `json:"checksums,omitempty"`
	ExternalRefs     []ExternalRef `json:"externalRefs,omitempty"`
}

type Relationship struct {
	SPDXElementID      string `json:"spdxElementId"`
	RelationshipType   string `json:"relationshipType"`
	RelatedSPDXElement string `json:"relatedSpdxElement"`
}

// OSPackage captures an installed distro package (from dpkg-query or rpm -qa).
type OSPackage struct {
	Name    string
	Version string
}

// Input provides metadata to construct an SPDX 2.3 SBOM for a built artifact.
type Input struct {
	Spec           *v1alpha1.ImageBuildSpec
	ArtifactPath   string
	ArtifactSHA256 string
	PrepulledImgs  []string
	OSPackages     []OSPackage
}

// GenerateSPDX builds an SPDX 2.3 Document describing the built image artifact and its components.
func GenerateSPDX(in Input) *Document {
	now := time.Now().UTC().Format(time.RFC3339)
	artName := filepath.Base(in.ArtifactPath)
	rootID := "SPDXRef-Artifact"

	doc := &Document{
		SPDXVersion:       "SPDX-2.3",
		DataLicense:       "CC0-1.0",
		SPDXID:            "SPDXRef-DOCUMENT",
		Name:              fmt.Sprintf("%s-%s", in.Spec.Metadata.Name, artName),
		DocumentNamespace: fmt.Sprintf("https://image-builder.sigs.k8s.io/spdx/%s/%s", sanitizeID(in.Spec.Metadata.Name), sanitizeID(artName)),
		CreationInfo: CreationInfo{
			Created: now,
			Creators: []string{
				"Tool: sigs.k8s.io/image-builder-v2",
			},
		},
	}

	rootPkg := Package{
		Name:             artName,
		SPDXID:           rootID,
		VersionInfo:      in.Spec.Spec.Kubernetes.Version,
		DownloadLocation: "NOASSERTION",
		FilesAnalyzed:    false,
	}
	if in.ArtifactSHA256 != "" {
		rootPkg.Checksums = []Checksum{{Algorithm: "SHA256", ChecksumValue: in.ArtifactSHA256}}
	}
	doc.Packages = append(doc.Packages, rootPkg)
	doc.Relationships = append(doc.Relationships, Relationship{
		SPDXElementID:      "SPDXRef-DOCUMENT",
		RelationshipType:   "DESCRIBES",
		RelatedSPDXElement: rootID,
	})

	addComponent := func(id, name, ver, purl, dl string) {
		spdxID := "SPDXRef-" + sanitizeID(id)
		pkg := Package{
			Name:             name,
			SPDXID:           spdxID,
			VersionInfo:      ver,
			DownloadLocation: dl,
			FilesAnalyzed:    false,
		}
		if purl != "" {
			pkg.ExternalRefs = []ExternalRef{{
				ReferenceCategory: "PACKAGE-MANAGER",
				ReferenceType:     "purl",
				ReferenceLocator:  purl,
			}}
		}
		doc.Packages = append(doc.Packages, pkg)
		doc.Relationships = append(doc.Relationships, Relationship{
			SPDXElementID:      rootID,
			RelationshipType:   "CONTAINS",
			RelatedSPDXElement: spdxID,
		})
	}

	arch := in.Spec.Spec.OS.Arch
	k8sVer := in.Spec.Spec.Kubernetes.Version
	rt := in.Spec.Spec.Runtime

	// Base OS entry.
	addComponent(
		"os-"+in.Spec.Spec.OS.Family,
		in.Spec.Spec.OS.Family,
		in.Spec.Spec.OS.Version,
		fmt.Sprintf("pkg:generic/%s@%s?arch=%s", in.Spec.Spec.OS.Family, in.Spec.Spec.OS.Version, arch),
		"NOASSERTION",
	)

	// Kubernetes binaries.
	for _, bin := range []string{"kubelet", "kubeadm", "kubectl"} {
		addComponent(
			bin,
			bin,
			k8sVer,
			fmt.Sprintf("pkg:generic/kubernetes-%s@%s?arch=%s", bin, k8sVer, arch),
			fmt.Sprintf("https://dl.k8s.io/release/%s/bin/linux/%s/%s", k8sVer, arch, bin),
		)
	}

	// CRI & CNI runtime components.
	addComponent("containerd", "containerd", rt.Version,
		fmt.Sprintf("pkg:github/containerd/containerd@v%s?arch=%s", rt.Version, arch),
		fmt.Sprintf("https://github.com/containerd/containerd/releases/download/v%s/containerd-%s-linux-%s.tar.gz", rt.Version, rt.Version, arch))
	addComponent("runc", "runc", rt.RuncVersion,
		fmt.Sprintf("pkg:github/opencontainers/runc@v%s?arch=%s", rt.RuncVersion, arch),
		fmt.Sprintf("https://github.com/opencontainers/runc/releases/download/v%s/runc.%s", rt.RuncVersion, arch))
	addComponent("crictl", "crictl", rt.CrictlVersion,
		fmt.Sprintf("pkg:github/kubernetes-sigs/cri-tools@v%s?arch=%s", rt.CrictlVersion, arch),
		fmt.Sprintf("https://github.com/kubernetes-sigs/cri-tools/releases/download/v%s/crictl-v%s-linux-%s.tar.gz", rt.CrictlVersion, rt.CrictlVersion, arch))
	addComponent("cni-plugins", "cni-plugins", rt.CNIPluginsVersion,
		fmt.Sprintf("pkg:github/containernetworking/plugins@v%s?arch=%s", rt.CNIPluginsVersion, arch),
		fmt.Sprintf("https://github.com/containernetworking/plugins/releases/download/v%s/cni-plugins-linux-%s-v%s.tgz", rt.CNIPluginsVersion, arch, rt.CNIPluginsVersion))

	// Pre-pulled control-plane OCI images (if enabled).
	for i, imgRef := range in.PrepulledImgs {
		namePart, tagPart := splitImageRef(imgRef)
		addComponent(
			fmt.Sprintf("oci-prepull-%d-%s", i, filepath.Base(namePart)),
			namePart,
			tagPart,
			fmt.Sprintf("pkg:oci/%s@%s?arch=%s", filepath.Base(namePart), tagPart, arch),
			imgRef,
		)
	}

	// OS distro package inventory (if captured).
	purlType := "deb"
	if in.Spec.Spec.OS.Family == v1alpha1.OSFamilyBootc {
		purlType = "rpm"
	}
	for i, p := range in.OSPackages {
		addComponent(
			fmt.Sprintf("os-pkg-%d-%s", i, p.Name),
			p.Name,
			p.Version,
			fmt.Sprintf("pkg:%s/%s/%s@%s?arch=%s", purlType, in.Spec.Spec.OS.Family, p.Name, p.Version, arch),
			"NOASSERTION",
		)
	}

	return doc
}

// WriteSPDXFile generates and writes an SPDX 2.3 JSON SBOM file to outPath.
func WriteSPDXFile(in Input, outPath string) error {
	doc := GenerateSPDX(in)
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, b, 0o644)
}

// ParseOSPackageList parses tab/space-separated "name version" lines captured by dpkg-query or rpm -qa.
func ParseOSPackageList(raw string) []OSPackage {
	var out []OSPackage
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 {
			out = append(out, OSPackage{Name: fields[0], Version: fields[1]})
		}
	}
	return out
}

func splitImageRef(ref string) (string, string) {
	idx := strings.LastIndex(ref, ":")
	if idx > strings.LastIndex(ref, "/") {
		return ref[:idx], ref[idx+1:]
	}
	return ref, "latest"
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
