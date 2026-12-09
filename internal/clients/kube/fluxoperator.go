package kube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"

	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

var _ fluxcore.OperatorInstaller = (*Client)(nil)

// fieldManager owns the fields dctl server-side applies. Force is always set:
// dctl is the authority for these objects, including a flux-system first
// written by `flux install` on a cluster bootstrapped before the operator.
const fieldManager = "dctl"

var (
	fluxInstanceGVR = schema.GroupVersionResource{
		Group: "fluxcd.controlplane.io", Version: "v1", Resource: "fluxinstances",
	}
	crdGVR = schema.GroupVersionResource{
		Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions",
	}
	deploymentGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)

const (
	fluxInstanceCRD    = "fluxinstances.fluxcd.controlplane.io"
	operatorDeployment = "flux-operator"
)

var manifestHTTP = &http.Client{Timeout: time.Minute}

// InstallOperator downloads the operator's install manifest and server-side
// applies every object in it, in file order (the namespace and CRDs come
// first). Implements fluxcore.OperatorInstaller.
func (c *Client) InstallOperator(ctx context.Context, url string) error {
	data, err := fetch(ctx, url)
	if err != nil {
		return err
	}
	return c.applyManifests(ctx, data)
}

func fetch(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := manifestHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// applyManifests server-side applies a multi-document YAML stream, mapping
// each kind to its resource through discovery.
func (c *Client) applyManifests(ctx context.Context, data []byte) error {
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(c.cs.Discovery()))
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := dec.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(obj.Object) == 0 {
			continue // an empty document between separators
		}
		gvk := obj.GroupVersionKind()
		m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return fmt.Errorf("%s %s: %w", gvk.Kind, obj.GetName(), err)
		}
		var ri dynamic.ResourceInterface = c.dyn.Resource(m.Resource)
		if ns := obj.GetNamespace(); ns != "" {
			ri = c.dyn.Resource(m.Resource).Namespace(ns)
		}
		if _, err := ri.Apply(ctx, obj.GetName(), obj, applyOpts); err != nil {
			return fmt.Errorf("apply %s %s: %w", gvk.Kind, obj.GetName(), err)
		}
	}
}

var applyOpts = metav1.ApplyOptions{FieldManager: fieldManager, Force: true}

// OperatorReady reports whether the FluxInstance CRD is established and the
// operator Deployment has fully rolled out. Implements
// fluxcore.OperatorInstaller.
func (c *Client) OperatorReady(ctx context.Context) (bool, string, error) {
	crd, err := c.dyn.Resource(crdGVR).Get(ctx, fluxInstanceCRD, metav1.GetOptions{})
	if err != nil {
		return notFoundAsPending(err, "CRD "+fluxInstanceCRD+" not created yet")
	}
	if ok, msg := current(crd); !ok {
		return false, "CRD " + fluxInstanceCRD + ": " + msg, nil
	}
	dep, err := c.dyn.Resource(deploymentGVR).Namespace(fluxcore.FluxNamespace).
		Get(ctx, operatorDeployment, metav1.GetOptions{})
	if err != nil {
		return notFoundAsPending(err, "Deployment "+operatorDeployment+" not created yet")
	}
	if ok, msg := current(dep); !ok {
		return false, "Deployment " + operatorDeployment + ": " + msg, nil
	}
	return true, "", nil
}

// ApplyFluxInstance server-side applies the FluxInstance. Implements
// fluxcore.OperatorInstaller.
func (c *Client) ApplyFluxInstance(ctx context.Context, inst fluxcore.FluxInstance) error {
	components := make([]any, 0, len(inst.Components))
	for _, comp := range inst.Components {
		components = append(components, comp)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"distribution": map[string]any{"version": inst.Version, "registry": inst.Registry},
			"components":   components,
			"cluster":      map[string]any{"networkPolicy": inst.NetworkPolicy},
		},
	}}
	obj.SetAPIVersion("fluxcd.controlplane.io/v1")
	obj.SetKind("FluxInstance")
	obj.SetNamespace(fluxcore.FluxNamespace)
	obj.SetName(fluxcore.FluxInstanceName)
	obj.SetAnnotations(map[string]string{fluxcore.ReconcileRequestAnnotation: inst.RequestedAt})
	_, err := c.dyn.Resource(fluxInstanceGVR).Namespace(fluxcore.FluxNamespace).
		Apply(ctx, fluxcore.FluxInstanceName, obj, applyOpts)
	return err
}

// FluxInstanceReady reports whether the operator has handled the reconcile
// requested at requestedAt and the instance is Ready. Implements
// fluxcore.OperatorInstaller.
func (c *Client) FluxInstanceReady(ctx context.Context, requestedAt string) (bool, string, error) {
	inst, err := c.dyn.Resource(fluxInstanceGVR).Namespace(fluxcore.FluxNamespace).
		Get(ctx, fluxcore.FluxInstanceName, metav1.GetOptions{})
	if err != nil {
		return notFoundAsPending(err, "not created yet")
	}
	ok, msg := handledAndReady(inst, requestedAt)
	return ok, msg, nil
}

// handledAndReady reports whether a Flux object (or the operator's
// FluxInstance) has acted on the reconcile request requestedAt and is Ready,
// with the reason when not -- its Ready condition's own message when it has one.
func handledAndReady(obj *unstructured.Unstructured, requestedAt string) (bool, string) {
	if handled, _, _ := unstructured.NestedString(obj.Object, "status", "lastHandledReconcileAt"); handled != requestedAt {
		return false, "the reconcile request has not been picked up yet"
	}
	ok, msg := current(obj)
	if ok {
		return true, ""
	}
	if _, cond, found := condition(obj, "Ready"); found && cond != "" {
		msg = cond
	}
	return false, msg
}

// current reports whether kstatus considers obj fully reconciled, with its
// message when not.
func current(obj *unstructured.Unstructured) (bool, string) {
	res, err := status.Compute(obj)
	if err != nil {
		return false, err.Error()
	}
	return res.Status == status.CurrentStatus, res.Message
}

// notFoundAsPending turns a NotFound read into "not ready yet": the object is
// still on its way, not misconfigured.
func notFoundAsPending(err error, pending string) (bool, string, error) {
	if apierrors.IsNotFound(err) {
		return false, pending, nil
	}
	return false, "", err
}
