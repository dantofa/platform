package kube

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dantofa/platform/internal/core/component"
	fluxcore "github.com/dantofa/platform/internal/core/flux"
)

func componentClient(objs ...runtime.Object) *Client {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			kustomizationGVR: "KustomizationList", gitRepositoryGVR: "GitRepositoryList",
			ociRepositoryGVR: "OCIRepositoryList",
		}, objs...)
	return &Client{dyn: dyn, cs: fake.NewSimpleClientset()}
}

func getKustomization(t *testing.T, c *Client, name string) *unstructured.Unstructured {
	t.Helper()
	obj, err := c.dyn.Resource(kustomizationGVR).Namespace("flux-system").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// A component root carries the options the platform's own roots never set, and
// reads back through Kustomization/ComponentRoots as what install wrote.
func TestComponentRootRoundTrip(t *testing.T) {
	ctx := context.Background()
	c := componentClient()
	root := fluxcore.ReconcileRoot{
		Name: "auth", Path: "./flux/auth", SourceKind: "OCIRepository", SourceName: "auth",
		DependsOn: []string{"kro"}, Substitute: true,
		Vars:     map[string]string{"auth_org": "Dantofa Org"},
		Interval: 10 * time.Minute, RetryInterval: time.Minute, Timeout: 20 * time.Minute,
		Labels:      map[string]string{component.LabelComponent: "auth"},
		Annotations: map[string]string{component.AnnotationRevision: "abc"},
	}
	if err := c.ApplyReconcileRoot(ctx, root); err != nil {
		t.Fatal(err)
	}
	obj := getKustomization(t, c, "auth")
	spec := obj.Object["spec"].(map[string]any)
	if spec["interval"] != "10m" || spec["retryInterval"] != "1m" || spec["timeout"] != "20m" || spec["prune"] != true {
		t.Errorf("spec %v", spec)
	}
	pb := spec["postBuild"].(map[string]any)
	if pb["substitute"].(map[string]any)["auth_org"] != "Dantofa Org" || pb["substituteFrom"] == nil {
		t.Errorf("postBuild %v", pb)
	}

	st, found, err := c.Kustomization(ctx, "auth")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if st.Vars["auth_org"] != "Dantofa Org" || st.SourceKind != "OCIRepository" ||
		st.Labels[component.LabelComponent] != "auth" || st.Annotations[component.AnnotationRevision] != "abc" {
		t.Errorf("state %+v", st)
	}
	roots, err := c.ComponentRoots(ctx)
	if err != nil || len(roots) != 1 || roots[0].Name != "auth" {
		t.Fatalf("roots %+v err %v", roots, err)
	}
	if _, found, err := c.Kustomization(ctx, "nope"); found || err != nil {
		t.Errorf("a missing root must read as not found, got %v %v", found, err)
	}

	if err := c.SuspendKustomization(ctx, "auth"); err != nil {
		t.Fatal(err)
	}
	if suspended, _, _ := unstructured.NestedBool(getKustomization(t, c, "auth").Object, "spec", "suspend"); !suspended {
		t.Error("suspend did not set spec.suspend")
	}
}

// The platform's own roots keep the exact spec they always had: interval "10m",
// prune, no retryInterval/timeout, no inline substitute.
func TestPlatformRootSpecUnchanged(t *testing.T) {
	spec := reconcileRootSpec(fluxcore.ReconcileRoot{Name: "cluster", Path: "./flux/cluster", Substitute: true})
	if spec["interval"] != "10m" || spec["prune"] != true {
		t.Errorf("spec %v", spec)
	}
	for _, k := range []string{"retryInterval", "timeout"} {
		if _, ok := spec[k]; ok {
			t.Errorf("%s must be left to Flux's default", k)
		}
	}
	if _, ok := spec["postBuild"].(map[string]any)["substitute"]; ok {
		t.Error("no inline substitute without Vars")
	}
	if spec := reconcileRootSpec(fluxcore.ReconcileRoot{NoPrune: true}); spec["prune"] != false {
		t.Error("NoPrune must write prune: false")
	}
}

func TestFluxDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Minute: "10m", time.Hour: "1h", 90 * time.Second: "1m30s", 30 * time.Second: "30s",
		90 * time.Minute: "1h30m",
	} {
		if got := fluxDuration(d); got != want {
			t.Errorf("fluxDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestGitSourceCommitPin(t *testing.T) {
	ctx := context.Background()
	c := componentClient()
	sha := "0123456789abcdef0123456789abcdef01234567"
	spec := fluxcore.SourceSpec{
		Type: fluxcore.SourceGit, Name: "auth", URL: "https://github.com/dantofa/auth", Commit: sha,
		Labels: map[string]string{component.LabelComponent: "auth"},
	}
	if err := c.CreateGitSource(ctx, spec); err != nil {
		t.Fatal(err)
	}
	obj, err := c.dyn.Resource(gitRepositoryGVR).Namespace("flux-system").Get(ctx, "auth", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ref, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "ref")
	if ref["commit"] != sha || ref["branch"] != "" {
		t.Errorf("ref %v, want only the commit", ref)
	}
	labels, found, err := c.SourceLabels(ctx, fluxcore.SourceGit, "auth")
	if err != nil || !found || labels[component.LabelComponent] != "auth" {
		t.Errorf("labels %v found %v err %v", labels, found, err)
	}
	if _, found, _ := c.SourceLabels(ctx, fluxcore.SourceOCI, "auth"); found {
		t.Error("no OCIRepository was created")
	}
}

func TestClusterVars(t *testing.T) {
	c := componentClient()
	if _, found, err := c.ClusterVars(context.Background()); found || err != nil {
		t.Fatalf("no ConfigMap must read as not found, got %v %v", found, err)
	}
	c.cs = fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: fluxcore.ClusterVarsName, Namespace: "flux-system"},
		Data:       map[string]string{fluxcore.VarClusterType: "local"},
	})
	vars, found, err := c.ClusterVars(context.Background())
	if err != nil || !found || vars[fluxcore.VarClusterType] != "local" {
		t.Fatalf("vars %v found %v err %v", vars, found, err)
	}
}
