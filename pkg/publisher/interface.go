package publisher

import (
	"context"
	"fmt"

	"sigs.k8s.io/image-builder-v2/pkg/api/v1alpha1"
	"sigs.k8s.io/image-builder-v2/pkg/osbuilder"
)

// PublishResult summarizes a published artifact (local path, OCI digest, or cloud AMI ID).
type PublishResult struct {
	Type     string            `json:"type"`
	Target   string            `json:"target"`
	Location string            `json:"location"`
	SHA256   string            `json:"sha256,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Publisher exports or uploads a built artifact to a specific target (local, OCI, AWS AMI, etc.).
type Publisher interface {
	Supports(outputType string) bool
	Publish(ctx context.Context, spec *v1alpha1.ImageBuildSpec, artifact *osbuilder.BuildResult, output v1alpha1.OutputSpec) (*PublishResult, error)
}

// Registry maps output types to Publisher implementations.
type Registry struct {
	publishers []Publisher
}

func NewRegistry(pubs ...Publisher) *Registry {
	return &Registry{publishers: pubs}
}

func (r *Registry) ForType(outputType string) (Publisher, error) {
	for _, p := range r.publishers {
		if p.Supports(outputType) {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no publisher registered for output type %q", outputType)
}
