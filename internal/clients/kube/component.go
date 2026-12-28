package kube

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dantofa/platform/internal/core/component"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

var _ component.Cluster = (*Client)(nil)

// ClusterVars returns the cluster-vars ConfigMap's data. Implements
// component.Cluster.
func (c *Client) ClusterVars(ctx context.Context) (map[string]string, bool, error) {
	cm, err := c.cs.CoreV1().ConfigMaps(rootNamespace).Get(ctx, fluxcore.ClusterVarsName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return cm.Data, true, nil
}

// Kustomization reads one Kustomization in flux-system. An absent Kustomization
// CRD (Flux not installed) reads as not found. Implements component.Cluster.
func (c *Client) Kustomization(ctx context.Context, name string) (component.RootState, bool, error) {
	obj, err := c.dyn.Resource(kustomizationGVR).Namespace(rootNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return component.RootState{}, false, nil
	}
	if err != nil {
		return component.RootState{}, false, err
	}
	return rootState(obj), true, nil
}

// ComponentRoots lists the Kustomizations in flux-system labelled as a
// component's. Implements component.Cluster.
func (c *Client) ComponentRoots(ctx context.Context) ([]component.RootState, error) {
	list, err := c.dyn.Resource(kustomizationGVR).Namespace(rootNamespace).List(ctx,
		metav1.ListOptions{LabelSelector: component.LabelComponent})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]component.RootState, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, rootState(&list.Items[i]))
	}
	return out, nil
}

// SourceLabels reads a source's labels. Implements component.Cluster.
func (c *Client) SourceLabels(ctx context.Context, typ fluxcore.SourceType, name string) (map[string]string, bool, error) {
	gvr := ociRepositoryGVR
	if typ == fluxcore.SourceGit {
		gvr = gitRepositoryGVR
	}
	obj, err := c.dyn.Resource(gvr).Namespace(rootNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return obj.GetLabels(), true, nil
}

// SourceRevision is the revision of the artifact a source currently serves
// (status.artifact.revision), "" before its first fetch. Implements
// component.Cluster.
func (c *Client) SourceRevision(ctx context.Context, typ fluxcore.SourceType, name string) (string, error) {
	gvr := ociRepositoryGVR
	if typ == fluxcore.SourceGit {
		gvr = gitRepositoryGVR
	}
	obj, err := c.dyn.Resource(gvr).Namespace(rootNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	rev, _, _ := unstructured.NestedString(obj.Object, "status", "artifact", "revision")
	return rev, nil
}

// SuspendKustomization sets spec.suspend -- a merge patch, so nothing else on
// the object changes. Implements component.Cluster.
func (c *Client) SuspendKustomization(ctx context.Context, name string) error {
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"suspend": true}})
	if err != nil {
		return err
	}
	_, err = c.dyn.Resource(kustomizationGVR).Namespace(rootNamespace).
		Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

// rootState reads what components need from a Kustomization: its metadata, its
// inline substitutions, its source and its readiness.
func rootState(obj *unstructured.Unstructured) component.RootState {
	st := component.RootState{
		Name:        obj.GetName(),
		Labels:      obj.GetLabels(),
		Annotations: obj.GetAnnotations(),
		Deleting:    obj.GetDeletionTimestamp() != nil,
	}
	if sub, ok, _ := unstructured.NestedMap(obj.Object, "spec", "postBuild", "substitute"); ok {
		st.Vars = make(map[string]string, len(sub))
		for k, v := range sub {
			st.Vars[k] = fmt.Sprint(v)
		}
	}
	st.SourceKind, _, _ = unstructured.NestedString(obj.Object, "spec", "sourceRef", "kind")
	st.SourceName, _, _ = unstructured.NestedString(obj.Object, "spec", "sourceRef", "name")
	st.LastAppliedRevision, _, _ = unstructured.NestedString(obj.Object, "status", "lastAppliedRevision")
	st.Ready, st.Message = current(obj)
	if st.Ready {
		st.Message = ""
	} else if _, msg, found := condition(obj, "Ready"); found && msg != "" {
		st.Message = msg
	}
	return st
}
