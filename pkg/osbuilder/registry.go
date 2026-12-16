package osbuilder

import (
	"fmt"
	"sort"
)

// Registry holds registered OSBuilder implementations keyed by OS family name.
type Registry struct {
	builders map[string]OSBuilder
}

// NewRegistry creates an empty OSBuilder registry.
func NewRegistry() *Registry {
	return &Registry{builders: make(map[string]OSBuilder)}
}

// Register adds an OSBuilder to the registry.
func (r *Registry) Register(b OSBuilder) {
	r.builders[b.Family()] = b
}

// Get retrieves the OSBuilder for the given OS family.
func (r *Registry) Get(family string) (OSBuilder, error) {
	b, ok := r.builders[family]
	if !ok {
		return nil, fmt.Errorf("no OSBuilder registered for family %q (available: %v)", family, r.Families())
	}
	return b, nil
}

// Families returns sorted names of registered OS families.
func (r *Registry) Families() []string {
	out := make([]string, 0, len(r.builders))
	for k := range r.builders {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
