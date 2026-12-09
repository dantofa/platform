package kube

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func fluxInstance(handled, readyStatus, message string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"status": map[string]any{
			"observedGeneration":     int64(2),
			"lastHandledReconcileAt": handled,
			"conditions": []any{map[string]any{
				"type": "Ready", "status": readyStatus, "reason": "Reason", "message": message,
				"observedGeneration": int64(2),
			}},
		},
	}}
	obj.SetAPIVersion("fluxcd.controlplane.io/v1")
	obj.SetKind("FluxInstance")
	obj.SetNamespace("flux-system")
	obj.SetName("flux")
	obj.SetGeneration(2)
	return obj
}

func fluxInstanceClient(objs ...runtime.Object) *Client {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{fluxInstanceGVR: "FluxInstanceList"}, objs...)
	return &Client{dyn: dyn}
}

func TestFluxInstanceReady(t *testing.T) {
	cases := []struct {
		name   string
		objs   []runtime.Object
		want   bool
		reason string
	}{
		{name: "not created yet", want: false, reason: "not created yet"},
		{
			// Ready from an earlier apply: the operator has not seen this one.
			name: "stale ready", objs: []runtime.Object{fluxInstance("earlier", "True", "Reconciliation finished")},
			want: false, reason: "the reconcile request has not been picked up yet",
		},
		{
			name: "handled but failing", objs: []runtime.Object{fluxInstance("now", "False", `no version matches "9.x"`)},
			want: false, reason: `no version matches "9.x"`,
		},
		{name: "handled and ready", objs: []runtime.Object{fluxInstance("now", "True", "Reconciliation finished")}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason, err := fluxInstanceClient(tc.objs...).FluxInstanceReady(context.Background(), "now")
			if err != nil {
				t.Fatalf("FluxInstanceReady: %v", err)
			}
			if ok != tc.want || reason != tc.reason {
				t.Errorf("got (%v, %q), want (%v, %q)", ok, reason, tc.want, tc.reason)
			}
		})
	}
}
