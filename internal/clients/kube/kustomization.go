package kube

import (
	"context"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

var _ fluxcore.Applier = (*Client)(nil)

// rootNamespace is where the reconcile roots, Flux sources, and the cluster-vars
// ConfigMap live.
const rootNamespace = "flux-system"

// ApplyReconcileRoot creates or updates a top-level Flux Kustomization CR for a
// reconcile root. It applies the CR directly (rather than via `flux create
// kustomization`) because the roots carry a postBuild.substituteFrom and
// dependsOn `flux create kustomization` can't express. wait is always set so a root is Ready
// only once the objects it applies are — which is what a downstream root's
// dependsOn and the verify gate rely on. Implements fluxcore.Applier.
func (c *Client) ApplyReconcileRoot(ctx context.Context, root fluxcore.ReconcileRoot) error {
	spec := map[string]any{
		"interval": "10m",
		"path":     root.Path,
		"prune":    true,
		"wait":     true,
		"sourceRef": map[string]any{
			"kind":      root.SourceKind,
			"name":      root.SourceName,
			"namespace": rootNamespace,
		},
	}
	if root.Substitute {
		// Bind the portable stacks this root reconciles to this cluster's values
		// (source coordinates, base_domain, ...) from the cluster-vars ConfigMap
		// bootstrap writes. Only the ${...} tokens present in those stacks are
		// substituted; other keys in the ConfigMap are ignored.
		spec["postBuild"] = map[string]any{
			"substituteFrom": []any{
				map[string]any{"kind": "ConfigMap", "name": fluxcore.ClusterVarsName},
			},
		}
	}
	if len(root.DependsOn) > 0 {
		deps := make([]any, 0, len(root.DependsOn))
		for _, name := range root.DependsOn {
			deps = append(deps, map[string]any{"name": name})
		}
		spec["dependsOn"] = deps
	}

	return c.replace(ctx, kustomizationGVR, "Kustomization", root.Name, spec)
}
