package local

import (
	"context"
	"os"

	"github.com/dantofa/platform/internal/core/component"
)

// ComponentPublisher publishes component bundles to a local cluster's registry,
// for `component install` on kind. Implements component.Publisher.
type ComponentPublisher struct {
	Client       LocalClusterAPI
	RegistryName string
	RegistryPort int
}

var _ component.Publisher = ComponentPublisher{}

// Publish pushes dir's flux/ tree as the artifact name, stamped with the
// component's own source and revision -- never the current directory's git
// provenance, which would name the leaf project (or fail outside a repository).
// The tree is staged first (component.StageFlux), resolving the devbox profile's
// symlinks into the Nix store.
func (p ComponentPublisher) Publish(ctx context.Context, name, dir, sourceURL, revision string) (component.Artifact, error) {
	stage, err := os.MkdirTemp("", "dctl-component-*")
	if err != nil {
		return component.Artifact{}, err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err := component.StageFlux(dir, stage); err != nil {
		return component.Artifact{}, err
	}
	if _, err := pushArtifact(ctx, p.Client, nil, name, DefaultArtifactTag, stage, sourceURL, revision, p.RegistryPort); err != nil {
		return component.Artifact{}, err
	}
	url, err := InClusterArtifactURL(ctx, p.Client, p.RegistryName, name)
	if err != nil {
		return component.Artifact{}, err
	}
	// Insecure: the in-cluster kind registry is plain HTTP.
	return component.Artifact{URL: url, Tag: DefaultArtifactTag, Insecure: true}, nil
}
