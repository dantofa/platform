package kube

import (
	"context"
	"strings"
	"time"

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
	return c.replace(ctx, kustomizationGVR, "Kustomization", root.Name, reconcileRootSpec(root), root.Labels, root.Annotations)
}

// reconcileRootSpec renders a root's Kustomization spec.
func reconcileRootSpec(root fluxcore.ReconcileRoot) map[string]any {
	interval := root.Interval
	if interval == 0 {
		interval = fluxcore.DefaultRootInterval
	}
	spec := map[string]any{
		"interval": fluxDuration(interval),
		"path":     root.Path,
		"prune":    !root.NoPrune,
		"wait":     true,
		"sourceRef": map[string]any{
			"kind":      root.SourceKind,
			"name":      root.SourceName,
			"namespace": rootNamespace,
		},
	}
	if root.RetryInterval > 0 {
		spec["retryInterval"] = fluxDuration(root.RetryInterval)
	}
	if root.Timeout > 0 {
		spec["timeout"] = fluxDuration(root.Timeout)
	}
	postBuild := map[string]any{}
	if root.Substitute {
		// Bind the portable stacks this root reconciles to this cluster's values
		// (source coordinates, base_domain, ...) from the cluster-vars ConfigMap
		// bootstrap writes. Only the ${...} tokens present in those stacks are
		// substituted; other keys in the ConfigMap are ignored.
		postBuild["substituteFrom"] = []any{
			map[string]any{"kind": "ConfigMap", "name": fluxcore.ClusterVarsName},
		}
	}
	if len(root.Vars) > 0 {
		// Inline values win over substituteFrom (Flux's precedence). Strings, so
		// the API stores them quoted whatever they look like.
		vars := make(map[string]any, len(root.Vars))
		for k, v := range root.Vars {
			vars[k] = v
		}
		postBuild["substitute"] = vars
	}
	if len(postBuild) > 0 {
		spec["postBuild"] = postBuild
	}
	if len(root.DependsOn) > 0 {
		deps := make([]any, 0, len(root.DependsOn))
		for _, name := range root.DependsOn {
			deps = append(deps, map[string]any{"name": name})
		}
		spec["dependsOn"] = deps
	}
	return spec
}

// fluxDuration renders d the way Flux manifests write it: 10m, 1h, 1m30s rather
// than Go's 10m0s and 1h0m0s, so the platform's existing roots keep the exact
// interval string they were created with.
func fluxDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
