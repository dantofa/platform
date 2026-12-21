package kube

import (
	"context"
	"encoding/json"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

var _ fluxcore.OCISourceReconciler = (*Client)(nil)

var ociRepositoryGVR = schema.GroupVersionResource{
	Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories",
}

// RequestOCISourceReconcile sets the reconcile-request annotation on an
// OCIRepository in flux-system -- a merge patch, so nothing else on the object
// changes hands. A missing source is an error (NotFound). Implements
// fluxcore.OCISourceReconciler.
func (c *Client) RequestOCISourceReconcile(ctx context.Context, name, requestedAt string) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"annotations": map[string]string{fluxcore.ReconcileRequestAnnotation: requestedAt},
		},
	})
	if err != nil {
		return err
	}
	_, err = c.dyn.Resource(ociRepositoryGVR).Namespace(rootNamespace).
		Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// OCISourceReconciled reports whether the OCIRepository has handled the request
// requestedAt and is Ready. Implements fluxcore.OCISourceReconciler.
func (c *Client) OCISourceReconciled(ctx context.Context, name, requestedAt string) (bool, string, error) {
	src, err := c.dyn.Resource(ociRepositoryGVR).Namespace(rootNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, "", err
	}
	ok, msg := handledAndReady(src, requestedAt)
	return ok, msg, nil
}

var _ fluxcore.Engine = (*Client)(nil)

var gitRepositoryGVR = schema.GroupVersionResource{
	Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories",
}

// sourceInterval is how often a source re-checks its URL for a new revision.
const sourceInterval = "1m"

// CreateGitSource registers (create-or-replace) a GitRepository tracking
// spec.Revision as a branch, or pinned to spec.Commit when set. Implements
// fluxcore.Engine.
func (c *Client) CreateGitSource(ctx context.Context, spec fluxcore.SourceSpec) error {
	s := map[string]any{
		"interval": sourceInterval,
		"url":      spec.URL,
		"ref":      gitRef(spec),
	}
	if spec.SecretRef != "" {
		s["secretRef"] = map[string]any{"name": spec.SecretRef}
	}
	return c.replace(ctx, gitRepositoryGVR, "GitRepository", spec.Name, s, spec.Labels, spec.Annotations)
}

// gitRef is a GitRepository's ref: the commit pin when there is one (Flux then
// ignores any branch), else the branch.
func gitRef(spec fluxcore.SourceSpec) map[string]any {
	if spec.Commit != "" {
		return map[string]any{"commit": spec.Commit}
	}
	return map[string]any{"branch": spec.Revision}
}

// CreateOCISource registers (create-or-replace) an OCIRepository at the spec's
// tag, or pinned to spec.Digest when set, verifying the artifact's keyless
// cosign signature when spec.Verify is set. spec.Insecure allows a plain-HTTP registry (the in-cluster kind
// registry); the secretRef must name a kubernetes.io/dockerconfigjson Secret.
// Implements fluxcore.Engine.
func (c *Client) CreateOCISource(ctx context.Context, spec fluxcore.SourceSpec) error {
	s := map[string]any{
		"interval": sourceInterval,
		"url":      spec.URL,
		"ref":      ociRef(spec),
	}
	if v := spec.Verify; v != nil {
		s["verify"] = map[string]any{
			"provider":          "cosign",
			"matchOIDCIdentity": []any{map[string]any{"issuer": v.Issuer, "subject": v.Subject}},
		}
	}
	if spec.Insecure {
		s["insecure"] = true
	}
	if spec.SecretRef != "" {
		s["secretRef"] = map[string]any{"name": spec.SecretRef}
	}
	return c.replace(ctx, ociRepositoryGVR, "OCIRepository", spec.Name, s, spec.Labels, spec.Annotations)
}

// ociRef is an OCIRepository's ref: the digest pin when there is one, else the
// tag.
func ociRef(spec fluxcore.SourceSpec) map[string]any {
	if spec.Digest != "" {
		return map[string]any{"digest": spec.Digest}
	}
	return map[string]any{"tag": spec.Revision}
}

// SourceReady reports whether a source has reconciled its current spec and is
// Ready, with its condition message when not. Implements fluxcore.Engine.
func (c *Client) SourceReady(ctx context.Context, typ fluxcore.SourceType, name string) (bool, string, error) {
	gvr := ociRepositoryGVR
	if typ == fluxcore.SourceGit {
		gvr = gitRepositoryGVR
	}
	src, err := c.dyn.Resource(gvr).Namespace(rootNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return notFoundAsPending(err, "not created yet")
	}
	ok, msg := current(src)
	if ok {
		return true, "", nil
	}
	if _, cond, found := condition(src, "Ready"); found && cond != "" {
		msg = cond
	}
	return false, msg, nil
}

// DeleteGitSource removes a GitRepository. Implements fluxcore.Engine.
func (c *Client) DeleteGitSource(ctx context.Context, name string) error {
	return c.dyn.Resource(gitRepositoryGVR).Namespace(rootNamespace).Delete(ctx, name, metav1.DeleteOptions{})
}

// DeleteOCISource removes an OCIRepository. Implements fluxcore.Engine.
func (c *Client) DeleteOCISource(ctx context.Context, name string) error {
	return c.dyn.Resource(ociRepositoryGVR).Namespace(rootNamespace).Delete(ctx, name, metav1.DeleteOptions{})
}

// DeleteKustomization removes a Kustomization. Implements fluxcore.Engine.
func (c *Client) DeleteKustomization(ctx context.Context, name string) error {
	return c.dyn.Resource(kustomizationGVR).Namespace(rootNamespace).Delete(ctx, name, metav1.DeleteOptions{})
}

// replace creates a flux-system object of gvr/kind with the given spec, or
// replaces an existing one's spec wholesale. A full replace (not a server-side
// apply) is what makes the source flags declarative: a field the caller no
// longer passes -- a secretRef dropped on a later call -- is removed, even one
// another field manager (the flux CLI, before dctl wrote these itself) set.
// Labels and annotations are replaced the same way (nil clears them).
// Finalizers are the exception: they belong to the controllers, and dropping
// Flux's would let a later delete skip its garbage collection (a root deleted
// without one orphans everything it applied instead of pruning it).
func (c *Client) replace(ctx context.Context, gvr schema.GroupVersionResource, kind, name string, spec map[string]any, labels, annotations map[string]string) error {
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	obj.SetAPIVersion(gvr.GroupVersion().String())
	obj.SetKind(kind)
	obj.SetNamespace(rootNamespace)
	obj.SetName(name)
	obj.SetLabels(labels)
	obj.SetAnnotations(annotations)

	ri := c.dyn.Resource(gvr).Namespace(rootNamespace)
	existing, err := ri.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = ri.Create(ctx, obj, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	obj.SetResourceVersion(existing.GetResourceVersion())
	obj.SetFinalizers(existing.GetFinalizers())
	_, err = ri.Update(ctx, obj, metav1.UpdateOptions{})
	return err
}
